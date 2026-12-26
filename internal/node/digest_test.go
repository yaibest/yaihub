// SPDX-License-Identifier: Apache-2.0

package node

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// 仓库连不上时，本地有镜像就用它的摘要，不让部署干等；仓库连得上时以仓库为准。
func TestDigestFallsBackToLocal(t *testing.T) {
	t.Parallel()
	remote, local := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	for name, x := range map[string]struct {
		hang, down, have bool
		want             string
	}{
		"仓库正常":      {have: true, want: remote},
		"仓库没有回应":    {hang: true, have: true, want: local},
		"仓库报错":      {down: true, have: true, want: local},
		"两边都没有":     {down: true},
		"本地没有，仓库正常": {want: remote},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stop := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "/distribution/"):
					if x.hang {
						select {
						case <-stop:
						case <-r.Context().Done():
						}
						return
					}
					if x.down {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = w.Write([]byte(`{"message":"connection refused"}`))
						return
					}
					_, _ = w.Write([]byte(`{"Descriptor":{"digest":"` + remote + `"}}`))
				case strings.Contains(r.URL.Path, "/images/") && x.have:
					_, _ = w.Write([]byte(`{"Id":"x","RepoDigests":["other/llm@` + remote + `","vllm/vllm-openai@` + local + `"]}`))
				default:
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"No such image"}`))
				}
			}))
			defer srv.Close()
			defer close(stop)
			c, err := client.New(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithAPIVersion("1.44"))
			if err != nil {
				t.Fatal(err)
			}
			begin := time.Now()
			got, err := (&docker{c}).digest(t.Context(), "vllm/vllm-openai:v0.35.0", nil)
			if got != x.want || (err == nil) != (x.want != "") {
				t.Errorf("得到 %q %v，应为 %q", got, err, x.want)
			}
			if d := time.Since(begin); d > digestWait+2*time.Second {
				t.Errorf("等了 %s", d)
			}
		})
	}
}

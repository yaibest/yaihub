// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
)

func waitingSample(replica string, at time.Time, waiting float64) *pb.MetricsReport {
	return &pb.MetricsReport{Samples: []*pb.MetricsSample{{UnixMs: at.UnixMilli(), Members: []*pb.MemberSample{{ReplicaId: replica, Values: map[string]float64{"waiting": waiting}}}}}}
}

// fakeHub 是只有一个模型 org/demo 的 Hugging Face。
func fakeHub(t testing.TB) string {
	sha := strings.Repeat("a", 40)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/models/org/demo"):
			_, _ = fmt.Fprintf(w, `{"sha":%q,"pipeline_tag":"text-generation","config":{"architectures":["LlamaForCausalLM"]},"siblings":[{"rfilename":"model.safetensors","size":1000}]}`, sha)
		case strings.HasSuffix(r.URL.Path, "/config.json"):
			_, _ = fmt.Fprint(w, `{"architectures":["LlamaForCausalLM"],"num_attention_heads":32}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s.URL
}

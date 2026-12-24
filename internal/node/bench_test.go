// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yaibest/yaihub/internal/bench"
)

func TestBenchFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "in")
	if err := benchFiles(dir, map[string][]byte{"key": []byte("k"), "texts/zh/meta.lst": []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "texts/zh/meta.lst")); err != nil || string(b) != "x" {
		t.Fatalf("%s %v", b, err)
	}
	for _, bad := range []string{"../x", "/etc/x", "a/../../x"} {
		if err := benchFiles(dir, map[string][]byte{bad: []byte("x")}); err == nil {
			t.Errorf("写到了目录外面：%s", bad)
		}
	}
}

func TestBenchResult(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(root, "out")
	write(t, filepath.Join(root, "secret"), "机密")
	write(t, filepath.Join(out, "ok.json"), "{}")
	if b, err := benchResult(out, "ok.json"); err != nil || string(b) != "{}" {
		t.Fatalf("%s %v", b, err)
	}
	// 容器可以在输出目录里放符号链接，不能跟着读到外面的文件。
	if err := os.Symlink("../secret", filepath.Join(out, "link.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(out, "dir.json"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"link.json", "dir.json", "none.json"} {
		if b, err := benchResult(out, bad); err == nil {
			t.Errorf("%s 读出了 %q", bad, b)
		}
	}
}

func TestBenchRebase(t *testing.T) {
	r := &bench.Result{Records: []bench.Record{{Start: 10, Latency: 1}, {Start: 12, Latency: 3}, {Error: "x"}}}
	rebase(r, 2e9)
	if r.Records[0].Start != 2e9-5 || r.Records[1].Start != 2e9-3 || r.Records[2].Start != 0 {
		t.Errorf("得到 %+v", r.Records)
	}
	r = &bench.Result{Records: []bench.Record{{Start: 1.7e9, Latency: 1}}}
	if rebase(r, 2e9); r.Records[0].Start != 1.7e9 {
		t.Error("已经是 Unix 时间的不应改动")
	}
}

func TestBenchRejects(t *testing.T) {
	a := testAgent(t)
	for _, id := range []string{"", "../x", "A b", strings.Repeat("a", 40)} {
		if _, err := a.benchmark(context.Background(), bench.Args{ID: id}, nil); err == nil {
			t.Errorf("接受了标识 %q", id)
		}
	}
	a.bench.stop = map[string]context.CancelCauseFunc{"x1": func(error) {}}
	if _, err := a.benchmark(context.Background(), bench.Args{ID: "x1"}, nil); err == nil || !strings.Contains(err.Error(), "上一档") {
		t.Errorf("同一次压测可以重叠：%v", err)
	}
	stopped := false
	a.bench.stop["x1"] = func(error) { stopped = true }
	a.stopBench("other")
	if stopped {
		t.Error("停错了压测")
	}
	if a.stopBench("x1"); !stopped {
		t.Error("没有停下")
	}
}

func TestBenchReachable(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer gw.Close()
	other := httptest.NewServer(http.NotFoundHandler()) // 端口上是别的服务
	defer other.Close()
	if got, err := reachable(t.Context(), []string{"http://127.0.0.1:1", other.URL, gw.URL}); err != nil || got != gw.URL {
		t.Errorf("得到 %q %v", got, err)
	}
	if _, err := reachable(t.Context(), []string{"http://127.0.0.1:1", other.URL}); err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "访问不到网关") {
		t.Errorf("都不通时：%v", err)
	}
}

// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/gateway"
	"github.com/yaibest/yaihub/test/simnode"
)

// lines 收着网关写到标准输出的内容。
type lines struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *lines) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.b.String()
	l.b.Reset()
	return s
}

// 在系统设置里打开和关掉访问日志、追踪，网关不用重启；写错的存不进去；地址通不通可以当场试。
func TestAccessLogAndTracing(t *testing.T) { // 2-K7
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	out := &lines{}
	c.extra = func(g *gateway.Config) { g.AccessLog = out }
	c.startGateway()
	a := c.admin
	c.node(simnode.Config{Name: "gpu-01", Devices: 2, Engines: true})
	c.deploy("dep", 1)
	a.ok("POST", "/services", api.ServiceInput{Name: "svc", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "dep", Weight: 100}}}}, nil)
	key := c.key(api.ApiKeyInput{Name: "报表"})
	c.waitState("dep", api.DepRunning)
	eventually(t, 5*time.Second, "网关可以调用", func() bool { code, _ := c.chat(key, "svc"); return code == 200 })
	if s := out.take(); s != "" {
		t.Fatal("默认就写了访问日志", s)
	}

	var mu sync.Mutex
	var bodies []string
	var auth string
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if auth = r.Header.Get("Authorization"); auth != "Bearer otel-token" || r.URL.Path != "/v1/traces" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		bodies = append(bodies, string(b))
		_, _ = io.WriteString(w, `{"partialSuccess":{}}`)
	}))
	t.Cleanup(collector.Close)
	got := func() string { mu.Lock(); defer mu.Unlock(); return strings.Join(bodies, "\n") }

	set := func(f func(*api.GlobalSettings)) (int, string) {
		t.Helper()
		var g api.GlobalSettings
		a.ok("GET", "/settings", nil, &g)
		f(&g)
		code, b := a.do("PUT", "/settings", g)
		return code, string(b)
	}
	for want, x := range map[string]api.TracingSettings{
		"0 到 100 之间":  {Address: collector.URL, Percent: 101},
		"4317 是 gRPC": {Address: "otel:4317"},
		"不用写":         {Address: collector.URL + "/v1/traces"},
		"no-such":     {Address: collector.URL, HeaderSecret: "no-such"},
	} {
		if code, body := set(func(g *api.GlobalSettings) { g.Tracing = x }); code != 400 && code != 404 || !strings.Contains(body, want) {
			t.Errorf("%s：%d %s", want, code, body)
		}
	}
	if code, body := a.do("POST", "/settings/test", api.SettingTest{Target: api.SettingTestTargetTracing}); code != 400 || !strings.Contains(string(body), "没有打开追踪") {
		t.Error(code, string(body))
	}
	a.ok("PUT", "/secrets/otel", api.SecretInput{Type: api.SecretOpaque, Value: "wrong"}, nil)
	if code, body := set(func(g *api.GlobalSettings) {
		g.AccessLog, g.Tracing = true, api.TracingSettings{Address: collector.URL + "/", HeaderSecret: "otel", Percent: 100}
	}); code != 200 {
		t.Fatal(code, body)
	}
	var rs []api.CheckResult
	if a.ok("POST", "/settings/test", api.SettingTest{Target: api.SettingTestTargetTracing}, &rs); len(rs) != 1 || rs[0].Ok || !strings.Contains(rs[0].Message, "401") {
		t.Errorf("%+v", rs)
	}
	a.ok("PUT", "/secrets/otel", api.SecretInput{Type: api.SecretOpaque, Value: "Bearer otel-token\n"}, nil)
	if a.ok("POST", "/settings/test", api.SettingTest{Target: api.SettingTestTargetTracing}, &rs); !rs[0].Ok || !strings.Contains(rs[0].Message, "网关") {
		t.Errorf("%+v", rs)
	}

	var line struct {
		Log string `json:"log"`
		api.RequestLog
	}
	eventually(t, 10*time.Second, "两样都有", func() bool {
		if code, body := c.chat(key, "svc"); code != 200 {
			t.Fatal(code, body)
		}
		if s, _, ok := strings.Cut(out.take(), "\n"); ok && json.Unmarshal([]byte(s), &line) != nil {
			t.Fatal(s)
		}
		return line.Id != "" && strings.Contains(got(), `"forward"`)
	})
	if line.Log != "access" || line.KeyName != "报表" || line.Project != "default" || line.Service != "svc" || line.Deployment != "dep" || line.Gateway != "gw-1" || line.Status != 200 || line.OutputTokens == 0 {
		t.Errorf("%+v", line)
	}
	if s := got(); !strings.Contains(s, `"yaihub.key.name"`) || !strings.Contains(s, `{"key":"service.instance.id","value":{"stringValue":"gw-1"}}`) {
		t.Error(s)
	}

	if code, _ := a.do("DELETE", "/secrets/otel", nil); code != 409 {
		t.Error("正在用的凭据删掉了", code)
	}
	if code, body := set(func(g *api.GlobalSettings) { g.AccessLog, g.Tracing = false, api.TracingSettings{} }); code != 200 {
		t.Fatal(code, body)
	}
	eventually(t, 10*time.Second, "都关掉", func() bool {
		time.Sleep(200 * time.Millisecond)
		out.take()
		n := len(got())
		c.chat(key, "svc")
		time.Sleep(300 * time.Millisecond)
		return out.take() == "" && len(got()) == n
	})
}

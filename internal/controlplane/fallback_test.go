// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/simnode"
)

// 分流的部署坏了，请求转给备用目标；控制面说得出由谁处理、从什么时候开始、用了多久，换主也不重复记。
func TestFallbackState(t *testing.T) { // 2-L6
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	c.startGateway()
	a := c.admin
	n := c.node(simnode.Config{Name: "gpu-01", Devices: 8, Engines: true})
	for _, name := range []string{"main", "spare", "other"} {
		c.deploy(name, 1)
	}
	for _, name := range []string{"main", "spare", "other"} {
		c.waitState(name, api.DepRunning)
	}
	type targets = []api.ServiceTarget
	type fallback = []api.ServiceFallback
	main := targets{{Deployment: "main", Weight: 100}}
	put := func(sp api.ServiceSpec) (int, string) {
		t.Helper()
		var s api.Service
		a.ok("GET", "/services/svc", nil, &s)
		code, b := a.do("PUT", "/services/svc", api.ServiceInput{Name: "svc", Version: s.Version, Spec: sp})
		return code, string(b)
	}
	a.ok("POST", "/services", api.ServiceInput{Name: "svc", Spec: api.ServiceSpec{Targets: main}}, nil)

	t.Run("写错", func(t *testing.T) {
		for want, f := range map[string]fallback{
			"已经在分流里":     {{Deployment: "main"}},
			"重复出现":       {{Deployment: "spare"}, {Deployment: "spare"}},
			"没有适配器 lora": {{Deployment: "spare", Adapter: "lora"}},
			"最多 5 个":     slices.Repeat(fallback{{Deployment: "spare"}}, 6),
			"missing":    {{Deployment: "missing"}},
		} {
			if code, b := put(api.ServiceSpec{Targets: main, Fallback: f}); code < 400 || code >= 500 || !strings.Contains(b, want) {
				t.Errorf("%v：%d %s，应说明 %s", f, code, b, want)
			}
		}
		// 权重是 0 的目标不接流量，可以同时当备用。
		if code, b := put(api.ServiceSpec{Targets: append(targets{{Deployment: "other"}}, main...), Fallback: fallback{{Deployment: "other"}}}); code != http.StatusOK {
			t.Error(code, b)
		}
	})
	t.Run("用 YAML 写", func(t *testing.T) {
		doc := "kind: Service\nname: svc\ntargets: [{deployment: main, weight: 100}]\nfallback: [{deployment: spare}, {deployment: other}]\n"
		var r api.ApplyResult
		if a.ok("POST", "/apply", api.ApplyInput{Yaml: doc}, &r); len(r.Items) != 1 || r.Items[0].Action != "update" {
			t.Fatalf("%+v", r)
		}
		if a.ok("POST", "/apply", api.ApplyInput{Yaml: doc}, &r); r.Items[0].Action != "unchanged" {
			t.Errorf("%+v", r)
		}
	})
	t.Run("用着的部署不能删，不能移走", func(t *testing.T) {
		if d := c.deployment("spare"); len(d.Services) != 0 || !slices.Equal(d.FallbackFor, []string{"svc"}) {
			t.Errorf("%+v %+v", d.Services, d.FallbackFor)
		}
		if b := a.fails(http.StatusConflict, "DELETE", "/deployments/spare", nil); !strings.Contains(b, "svc") {
			t.Error(b)
		}
		a.ok("POST", "/projects", api.ProjectInput{Name: "red"}, nil)
		if code, b := a.do("PUT", "/services/svc", api.ServiceInput{Name: "svc", Project: "red", Spec: api.ServiceSpec{Targets: main}}); code < 400 {
			t.Error(code, string(b))
		}
	})
	if t.Failed() {
		return
	}

	key := c.key(api.ApiKeyInput{Name: "app"})
	eventually(t, 5*time.Second, "可以调用", func() bool { code, _ := c.chat(key, "svc"); return code == http.StatusOK })
	seen := map[string]int64{"main": 1}
	by := func() string { // 由谁处理；失败时是空的
		t.Helper()
		req, _ := http.NewRequest("POST", c.gw+"/v1/chat/completions", strings.NewReader(`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return ""
		}
		who := res.Header.Get("X-Yaihub-Target")
		seen[who]++
		return who
	}
	service := func() (s api.Service) {
		t.Helper()
		a.ok("GET", "/services/svc", nil, &s)
		return s
	}
	events := func(reason string) (out []api.Event) {
		t.Helper()
		var es []api.Event
		a.ok("GET", "/events?limit=200", nil, &es)
		for _, e := range es {
			if e.Reason == reason {
				out = append(out, e)
			}
		}
		return out
	}
	needs := func() bool { // 总览里有没有提醒
		t.Helper()
		var o api.Overview
		a.ok("GET", "/overview", nil, &o)
		return slices.ContainsFunc(o.Attention, func(x api.Attention) bool { return x.Object == "service/svc" })
	}
	if got := by(); got != "main" {
		t.Fatalf("平时由 %q 处理", got)
	}
	if s := service(); s.State != "available" || s.UsingFallback != nil || needs() {
		t.Fatalf("%+v", s)
	}

	oom := api.Diagnosis{Code: "oom", Title: "显存不足"}
	n.Fail("main", &oom)
	n.Crash(c.replicas("main")[0].Id, oom)
	time.Sleep(200 * time.Millisecond) // 让网关发现空闲连接已断开
	for range 5 {
		if got := by(); got != "spare" {
			t.Fatalf("主部署坏了以后由 %q 处理", got)
		}
	}
	eventually(t, 5*time.Second, "记下正在用备用目标", func() bool { return service().UsingFallback != nil && len(events("FallbackStarted")) == 1 })
	if s := service(); s.UsingFallback.Target != "spare" || s.UsingFallback.Busy || s.State != "partial" {
		t.Errorf("%s %+v", s.State, s.UsingFallback)
	}
	if e := events("FallbackStarted")[0]; e.Level != api.LevelSerious || e.Object != "service/svc" || !strings.Contains(e.Message, "spare") {
		t.Errorf("%+v", e)
	}
	if !needs() {
		t.Error("总览里没有提醒")
	}
	since := service().UsingFallback.Since

	c.reelect() // 换主以后网关重新报，不算新的一次
	eventually(t, 15*time.Second, "网关连上新主", func() bool { _, sure := c.s.gateways.fallbacks(); return sure })
	time.Sleep(6 * time.Second) // 比网关判断“不再用”的时间长：主部署没好，没有请求也不算结束
	if s := service(); s.UsingFallback == nil || !s.UsingFallback.Since.Equal(since) {
		t.Errorf("换主以后：%+v", s.UsingFallback)
	}

	n.Fail("main", nil)
	a.ok("POST", "/deployments/main/actions", api.DeploymentAction{Action: "retry"}, nil)
	c.waitState("main", api.DepRunning)
	eventually(t, 5*time.Second, "恢复后马上回来", func() bool { return by() == "main" })
	eventually(t, 10*time.Second, "记下结束", func() bool { return service().UsingFallback == nil && len(events("FallbackEnded")) == 1 })
	if e := events("FallbackEnded")[0]; e.Level != api.LevelGood || !strings.Contains(e.Message, "spare") || !strings.Contains(e.Message, " 秒") {
		t.Errorf("%+v", e)
	}
	if got := len(events("FallbackStarted")); got != 1 || needs() || service().State != "available" {
		t.Errorf("开始的事件 %d 个，%+v", got, service())
	}
	eventually(t, 5*time.Second, "用量按目标分开", func() bool {
		rows, _ := a.usage("groupBy=target&step=total&service=svc")
		got := map[string]int64{}
		for _, r := range rows {
			got[r.Target] = r.Requests
		}
		return maps.Equal(got, seen)
	})

	t.Run("去掉备用目标", func(t *testing.T) {
		n.Crash(c.replicas("main")[0].Id, oom)
		time.Sleep(200 * time.Millisecond)
		if got := by(); got != "spare" {
			t.Fatalf("由 %q 处理", got)
		}
		eventually(t, 5*time.Second, "又用上了", func() bool { return len(events("FallbackStarted")) == 2 })
		if code, b := put(api.ServiceSpec{Targets: main}); code != http.StatusOK {
			t.Fatal(code, b)
		}
		eventually(t, 10*time.Second, "不再用", func() bool { return service().UsingFallback == nil && len(events("FallbackEnded")) == 2 })
		a.ok("DELETE", "/deployments/spare", nil, nil)
	})
}

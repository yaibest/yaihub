// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
	"github.com/yaibest/yaihub/test/simnode"
)

// 过载保护的设置：改了不产生新修订、不重启副本；谁能设请求优先级。
func TestOverloadSettings(t *testing.T) { // 2-M1、2-M2
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	c.node(simnode.Config{Name: "gpu-01", Devices: 4, Engines: true})
	c.deploy("demo", 1)
	c.waitState("demo", api.DepRunning)
	id := c.replicas("demo")[0].Id

	put := func(n int) (int, string) {
		d := c.deployment("demo")
		code, b := a.do("PUT", "/deployments/demo", api.DeploymentInput{Name: "demo", Version: d.Version, MaxInflight: &n, Spec: d.Spec})
		return code, string(b)
	}
	for _, n := range []int{-1, maxInflightLimit + 1} {
		if code, b := put(n); code != http.StatusUnprocessableEntity && code != http.StatusBadRequest || !strings.Contains(b, "maxInflight") {
			t.Error(code, b)
		}
	}
	if code, b := put(32); code != http.StatusOK {
		t.Fatal(code, b)
	}
	d := c.deployment("demo")
	if d.MaxInflight != 32 || d.Revision != 1 {
		t.Errorf("maxInflight %d，修订 %d", d.MaxInflight, d.Revision)
	}
	// 不写就不变。
	a.ok("PUT", "/deployments/demo", api.DeploymentInput{Name: "demo", Version: d.Version, Replicas: ptr(2), Spec: d.Spec}, nil)
	if d = c.deployment("demo"); d.MaxInflight != 32 || d.Replicas != 2 {
		t.Errorf("%+v", d)
	}
	doc := "kind: Deployment\nname: demo\nmodel: { source: local, id: /data/models/demo }\nengine: fake\nengineVersion: v1\ndrainTimeout: 3s\nmaxInflight: 64\n---\nkind: Service\nname: svc\ntargets: [{deployment: demo, weight: 1}]\nmaxQueue: 0\nqueueTimeout: 20s\n"
	var r api.ApplyResult
	if a.ok("POST", "/apply", api.ApplyInput{Yaml: doc, DryRun: true}, &r); len(r.Items) != 2 || len(r.Items[0].Changes) != 1 || r.Items[0].Changes[0] != (api.FieldChange{Field: "maxInflight", From: "32", To: "64"}) {
		t.Errorf("%+v", r)
	}
	a.ok("POST", "/apply", api.ApplyInput{Yaml: doc}, nil)
	if a.ok("POST", "/apply", api.ApplyInput{Yaml: doc}, &r); r.Items[0].Action != "unchanged" || r.Items[1].Action != "unchanged" {
		t.Errorf("%+v", r)
	}
	if d = c.deployment("demo"); d.MaxInflight != 64 || d.Revision != 1 || c.replicas("demo")[0].Id != id {
		t.Errorf("副本不该重启：%+v", d)
	}
	var s api.Service
	if a.ok("GET", "/services/svc", nil, &s); s.Spec.MaxQueue == nil || *s.Spec.MaxQueue != 0 || s.Spec.QueueTimeout != "20s" {
		t.Errorf("%+v", s.Spec)
	}
	for want, edit := range map[string]func(*api.ServiceSpec){
		"maxQueue": func(sp *api.ServiceSpec) { sp.MaxQueue = ptr(-1) }, "queueTimeout": func(sp *api.ServiceSpec) { sp.QueueTimeout = "1h" },
	} {
		sp := api.ServiceSpec{Targets: s.Spec.Targets}
		edit(&sp)
		if code, b := a.do("PUT", "/services/svc", api.ServiceInput{Name: "svc", Version: s.Version, Spec: sp}); code < 400 || !strings.Contains(string(b), want) {
			t.Error(want, code, string(b))
		}
	}

	// “高”只有管理员能设；管理员设好的，项目管理员改别的内容时可以留着。
	a.ok("POST", "/users", api.UserInput{Name: "lead", Role: api.RoleOperator, Password: "initial-password", Projects: []string{"default"}}, nil)
	a.ok("PUT", "/projects/default/members/lead", api.ProjectMemberInput{Admin: true}, nil)
	lead := c.login("lead", "initial-password")
	var k api.ApiKeyCreated
	a.ok("POST", "/api-keys", api.ApiKeyInput{Name: "plain"}, &k)
	if k.ApiKey.Priority != api.PriorityNormal {
		t.Errorf("默认是 %q", k.ApiKey.Priority)
	}
	a.ok("POST", "/api-keys", api.ApiKeyInput{Name: "online", Priority: api.PriorityHigh}, &k)
	if b := lead.fails(http.StatusForbidden, "POST", "/api-keys", api.ApiKeyInput{Name: "mine", Priority: api.PriorityHigh}); !strings.Contains(b, "只有管理员") {
		t.Error(b)
	}
	lead.ok("POST", "/api-keys", api.ApiKeyInput{Name: "batch", Priority: api.PriorityLow}, nil)
	var v api.ApiKey
	lead.ok("PUT", "/api-keys/"+k.ApiKey.Id, api.ApiKeyInput{Name: "online-2", Version: k.ApiKey.Version, Priority: api.PriorityHigh}, &v)
	lead.ok("PUT", "/api-keys/"+k.ApiKey.Id, api.ApiKeyInput{Name: "online-2", Version: v.Version, Priority: api.PriorityLow}, &v)
	lead.fails(http.StatusForbidden, "PUT", "/api-keys/"+k.ApiKey.Id, api.ApiKeyInput{Name: "online-2", Version: v.Version, Priority: api.PriorityHigh})
	if code, b := a.do("POST", "/api-keys", api.ApiKeyInput{Name: "x", Priority: "urgent"}); code < 400 || !strings.Contains(string(b), "priority") {
		t.Error(code, string(b))
	}

	w, err := c.s.loadWorld(t.Context(), c.s.db)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := c.s.buildSnapshot(t.Context(), w)
	if err != nil {
		t.Fatal(err)
	}
	if g := snap.Services[0]; g.MaxQueue == nil || *g.MaxQueue != 0 || g.QueueTimeoutMs != 20_000 || snap.Deployments[0].MaxInflight != 64 {
		t.Errorf("%+v %+v", g, snap.Deployments[0].MaxInflight)
	}
	var levels []int32
	for _, g := range snap.Keys {
		levels = append(levels, g.Priority)
	}
	if slices.Sort(levels); !slices.Equal(levels, []int32{-1, -1, 0}) {
		t.Error(levels)
	}
}

// 选副本的方式交给网关；服务上能看到最近 1 小时的缓存命中率。
func TestRoutingSettings(t *testing.T) { // 2-M3
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	c.deploy("demo", 1)
	var s api.Service
	for _, how := range []string{"least_load", "prefix"} {
		a.ok("POST", "/apply", api.ApplyInput{Yaml: "kind: Service\nname: svc\ntargets: [{deployment: demo, weight: 1}]\nrouting: " + how + "\n"}, nil)
		w, err := c.s.loadWorld(t.Context(), c.s.db)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := c.s.buildSnapshot(t.Context(), w)
		if err != nil {
			t.Fatal(err)
		}
		a.ok("GET", "/services/svc", nil, &s)
		if i := slices.IndexFunc(snap.Services, func(g *pb.GwService) bool { return g.Name == "svc" }); snap.Services[i].Routing != how || s.Spec.Routing != how || s.Balancing == "" || s.CacheHitRate != nil {
			t.Errorf("%s：%+v %+v", how, snap.Services[i], s)
		}
	}
	if code, b := a.do("PUT", "/services/svc", api.ServiceInput{Name: "svc", Version: s.Version, Spec: api.ServiceSpec{Targets: s.Spec.Targets, Routing: "random"}}); code < 400 || !strings.Contains(string(b), "prefix") {
		t.Error(code, string(b))
	}
	at := func(ago time.Duration, in, cached int64) {
		c.s.metrics.record(&pb.RequestRecord{UnixMs: time.Now().Add(-ago).UnixMilli(), Service: "svc", Status: 200, InputTokens: in, CachedTokens: cached})
	}
	at(65*time.Minute, 1000, 0) // 1 小时以前的不算
	at(30*time.Minute, 1000, 200)
	at(0, 1000, 800)
	if a.ok("GET", "/services/svc", nil, &s); s.CacheHitRate == nil || *s.CacheHitRate != 0.5 {
		t.Errorf("%v", s.CacheHitRate)
	}
}

// 建议值来自容量档案；没有压到头的给不出。
func TestInflightAdvice(t *testing.T) { // 2-M1
	if inflightAdvice(nil) != nil {
		t.Error("没有档案就没有建议")
	}
	p := &profileRow{BenchmarkID: "b1", Doc: api.CapacityProfile{Capacity: api.Capacity{Concurrency: 47.9}}}
	if a := inflightAdvice(p); a == nil || a.Value != 47 || a.BenchmarkId != "b1" || a.Message != "" {
		t.Errorf("%+v", a)
	}
	p.Doc.Capacity.LowerBound = true
	if a := inflightAdvice(p); a == nil || a.Value != 0 || !strings.Contains(a.Message, "不低于 47") {
		t.Errorf("%+v", a)
	}
}

// 容量 100 个并发，两个网关一起来 400 个：同时处理的不超过 105，断开一个也一样。
// 拒绝的和出错的分开记，开始和结束各记一个事件。
func TestOverloadShared(t *testing.T) { // 2-M1
	t.Parallel()
	c := newCluster(t, func(c *Config) { c.AdvertiseURL = "https://127.0.0.1:1" })
	c.fakeEngine()
	a := c.admin
	const limit, each = 100, 500 * time.Millisecond // 请求不要太多：测试机的 CPU 占满了，副本就用不满
	var most atomic.Int64
	n := c.node(simnode.Config{Name: "gpu-01", Devices: 1, Engines: true, Engine: func(e *engine.Config) { e.TTFT = each }})
	d := api.DeploymentInput{Name: "demo", Replicas: ptr(1), MaxInflight: ptr(limit), Spec: localSpec()}
	a.ok("POST", "/deployments", d, nil)
	a.ok("POST", "/services", api.ServiceInput{Name: "svc", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "demo", Weight: 1}}}}, nil)
	c.waitState("demo", api.DepRunning)
	var k api.ApiKeyCreated
	a.ok("POST", "/api-keys", api.ApiKeyInput{Name: "app", Quota: perMonth(1_000_000)}, &k)
	tun := newTunnel(t, c.addr)
	gws := []string{c.gatewayAt("gw-a", c.addr), c.gatewayAt("gw-b", tun.addr)}
	c.known(k.Key, gws...)

	e := n.Members()[0].Engine
	stop := make(chan struct{})
	var watch sync.WaitGroup
	watch.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Microsecond):
				most.Store(max(most.Load(), int64(e.Running())))
			}
		}
	})
	defer watch.Wait()
	defer close(stop)

	shots := drive(gws, k.Key, 200, 250*time.Millisecond, 5*time.Second)
	ok, busy := passed(shots, -1), int64(0)
	for _, s := range shots {
		switch s.code {
		case http.StatusOK:
		case http.StatusServiceUnavailable:
			busy++
		default:
			t.Fatalf("意外的状态码 %d", s.code)
		}
	}
	t.Logf("两个网关，400 个调用方：处理了 %d，拒绝了 %d，同时处理最多 %d", ok, busy, most.Load())
	if m := most.Load(); m > limit*105/100 || m < limit*9/10 {
		t.Errorf("同时处理了 %d", m)
	}
	if ok < 5*limit*int64(time.Second/each)*7/10 {
		t.Errorf("副本没有用满：只处理了 %d", ok)
	}
	if busy == 0 {
		t.Error("应当有被拒绝的")
	}
	service := func() (s api.Service) { a.ok("GET", "/services/svc", nil, &s); return s }
	events := func(reason string) (n int) {
		var es []api.Event
		a.ok("GET", "/events?limit=200", nil, &es)
		for _, e := range es {
			if e.Reason == reason && e.Object == "service/svc" {
				n++
			}
		}
		return n
	}
	eventually(t, 5*time.Second, "记下过载", func() bool { return service().OverloadedSince != nil && events("OverloadStarted") == 1 })
	var o api.Overview
	if a.ok("GET", "/overview", nil, &o); !slices.ContainsFunc(o.Attention, func(x api.Attention) bool { return x.Object == "service/svc" && x.Level == api.LevelWarn }) {
		t.Errorf("总览里没有提醒：%+v", o.Attention)
	}
	usage := func() (row api.UsageRow) {
		var rows []api.UsageRow
		if a.ok("GET", "/usage?step=total&service=svc", nil, &rows); len(rows) > 0 {
			row = rows[0]
		}
		return row
	}
	eventually(t, 10*time.Second, "用量记全了", func() bool { return usage().Requests >= ok+busy })
	if u := usage(); u.Errors != 0 || u.Rejected != busy {
		t.Errorf("出错 %d，被拒绝 %d，应为 0 和 %d", u.Errors, u.Rejected, busy)
	}

	// 被拒绝的不占额度；换时区时按用量表重算，也一样。
	before := c.usedBy(k.ApiKey.Id).Requests
	c.settings(func(g *api.GlobalSettings) { g.TimeZone = "UTC" })
	if after := c.usedBy(k.ApiKey.Id).Requests; before != ok || after != ok {
		t.Errorf("额度用掉 %d，换时区后 %d，应为 %d", before, after, ok)
	}

	// 断开一个：各用各的一份，加起来还是不超过。
	tun.cut()
	eventually(t, 10*time.Second, "知道断开了一个", func() bool { all, away := c.s.gateways.fleet(); return all == 2 && away == 1 })
	time.Sleep(time.Second)
	most.Store(0)
	shots = drive(gws, k.Key, 200, 250*time.Millisecond, 3*time.Second)
	t.Logf("断开一个以后：处理了 %d 和 %d，同时处理最多 %d", passed(shots, 0), passed(shots, 1), most.Load())
	if m := most.Load(); m > limit*105/100 || m < limit*8/10 {
		t.Errorf("断开一个以后，同时处理了 %d", m)
	}
	if passed(shots, 0) == 0 || passed(shots, 1) == 0 {
		t.Error("两个网关都应当继续处理")
	}
	if n := events("OverloadStarted"); n != 1 {
		t.Errorf("开始过载只记一次，记了 %d 次", n)
	}
}

// 网关不再报过载，就记一个结束的事件；连着的网关还没报过时先不下结论。
func TestOverloadEnds(t *testing.T) { // 2-M1
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	c.node(simnode.Config{Name: "gpu-01", Devices: 1})
	c.deploy("demo", 1)
	a.ok("POST", "/services", api.ServiceInput{Name: "svc", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "demo", Weight: 1}}}}, nil)
	c.exec(`INSERT INTO service_overloads (service, since) VALUES ('svc', now()-interval '21 minutes')`)
	c.s.wake()
	time.Sleep(500 * time.Millisecond)
	var s api.Service
	if a.ok("GET", "/services/svc", nil, &s); s.OverloadedSince == nil {
		t.Error("没有网关连着，不能说恢复了")
	}
	c.startGateway()
	eventually(t, 10*time.Second, "恢复", func() bool {
		var es []api.Event
		a.ok("GET", "/events?limit=200", nil, &es)
		s = api.Service{}
		a.ok("GET", "/services/svc", nil, &s)
		return s.OverloadedSince == nil && slices.ContainsFunc(es, func(e api.Event) bool {
			return e.Reason == "OverloadEnded" && e.Level == api.LevelGood && strings.Contains(e.Message, "20 分钟")
		})
	})
}

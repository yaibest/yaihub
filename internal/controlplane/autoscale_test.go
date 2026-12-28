// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
	"github.com/yaibest/yaihub/test/simnode"
)

// auto 是一个打开了自动扩缩的部署，每个副本适合处理 10 个、平时用到一半。每一步是 5 秒。
func (s *sim) auto(name string, least, most, devices int) *Deployment {
	s.scaler = newScaler(0)
	d := s.deploy(name, least, devices)
	d.Autoscale = &api.Autoscale{Min: least, Max: most, Target: 0.5}
	d.per, d.perFrom = 10, "perReplica"
	return d
}

// load 让正在接请求的副本平分 n 个请求。正在排空的保持原样。
func (s *sim) load(name string, n int) {
	var rs []*Replica
	for _, r := range s.w.Replicas {
		if r.Deployment != name {
			continue
		}
		if r.State != api.ReplicaDraining {
			delete(s.w.Inflight, r.ID)
		}
		if r.State == api.ReplicaRunning && !r.Standby {
			rs = append(rs, r)
		}
	}
	for i := range n {
		if len(rs) > 0 {
			s.w.Inflight[rs[i%len(rs)].ID]++
		}
	}
}

// under 在负载 n 下过几分钟，每一步都看一眼。
func (s *sim) under(d *Deployment, minutes float64, n int, look func()) {
	for range int(minutes * 12) {
		s.load(d.Name, n)
		s.step()
		if look != nil {
			look()
		}
	}
}

func (s *sim) said(reason string) (out []string) {
	for _, e := range s.events {
		if e.Reason == reason {
			out = append(out, e.Message)
		}
	}
	return out
}

func (s *sim) scales(t *testing.T, d *Deployment, want int) {
	t.Helper()
	if d.Want != want {
		t.Fatalf("应有 %d 个副本，现在是 %d 个。%+v\n%s", want, d.Want, *s.scaler.status(d.Name), strings.Join(s.said("AutoScaled"), "\n"))
	}
}

// 负载翻倍后 1 分钟左右就加；降下来以后 15 分钟才减，一次一个，两次之间隔 5 分钟。
func TestAutoscale(t *testing.T) { // 2-M4
	s := newSim(t, 8)
	d := s.auto("a", 1, 6, 1)
	s.under(d, 3, 5, nil) // 正好一个副本的量
	s.scales(t, d, 1)
	from := s.w.Now
	for d.Want == 1 {
		s.under(d, 1./12, 10, nil)
		if s.w.Now.Sub(from) > 2*time.Minute {
			t.Fatal("两分钟还没有开始加")
		}
	}
	s.scales(t, d, 2)
	if msg := s.said("AutoScaled"); len(msg) != 1 || !strings.Contains(msg[0], "每个副本 5 个，由 1 个加到 2 个") {
		t.Error(msg)
	}
	s.under(d, 2, 28, nil) // 一次加到位
	s.scales(t, d, 6)
	s.under(d, 2, 500, nil) // 不超过上限
	s.scales(t, d, 6)
	s.want(api.ReplicaRunning, 1, 6)

	down := s.w.Now
	var at []time.Duration
	last := d.Want
	s.under(d, 45, 1, func() {
		if d.Want < last {
			at, last = append(at, s.w.Now.Sub(down)), d.Want
		}
	})
	s.scales(t, d, 1)
	if len(at) != 5 || at[0] < 14*time.Minute || at[0] > 17*time.Minute || at[1]-at[0] < 5*time.Minute {
		t.Errorf("减的时间不对：%v", at)
	}
	if msg := s.said("AutoScaled"); !strings.Contains(msg[len(msg)-1], "由 2 个减到 1 个") {
		t.Error(msg)
	}
	s.want(api.ReplicaRunning, 1, 1)
}

// 只有几个要跑很久的请求时，减副本不打断它们：先停空闲的，停到有请求的就等它做完。
func TestAutoscaleLongRequests(t *testing.T) { // 2-M4
	s := newSim(t, 8)
	d := s.auto("a", 1, 4, 1)
	s.under(d, 3, 20, nil)
	s.scales(t, d, 4)
	busy := map[string]int{} // 编号大的两个各有一个长请求
	for _, r := range s.w.Replicas {
		if r.Index >= 3 {
			busy[r.ID] = 1
		}
	}
	for range 60 * 12 {
		for _, r := range s.w.Replicas {
			if s.w.Inflight[r.ID] = busy[r.ID]; busy[r.ID] > 0 && r.State != api.ReplicaRunning && r.State != api.ReplicaDraining {
				t.Fatal("打断了还在跑的请求")
			}
		}
		s.step()
		if d.Want == 2 { // 空闲的两个先停掉了，长请求也做完了
			for id := range busy {
				if s.w.Inflight[id] == 0 {
					t.Fatal("先停了有请求的副本")
				}
			}
			break
		}
	}
	s.scales(t, d, 2)
}

// 负载每 5 分钟起伏一次：只加不减。
func TestAutoscaleSwing(t *testing.T) { // 2-M4
	s := newSim(t, 8)
	d := s.auto("a", 1, 6, 1)
	last := 0
	for i := range 24 {
		s.under(d, 5, []int{18, 4}[i%2], func() {
			if d.Want < last {
				t.Fatalf("第 %d 分钟减了副本", i*5)
			}
			last = d.Want
		})
	}
	s.scales(t, d, 4)
	if msg := s.said("AutoScaled"); len(msg) > 3 {
		t.Error("来回调整", msg)
	}
}

// 卡不够时只加到放得下的个数，不排队等卡，别的部署照样能放；腾出来以后自动加上。
func TestAutoscaleShort(t *testing.T) { // 2-M4
	s := newSim(t, 4)
	other := s.deploy("other", 2, 1)
	d := s.auto("a", 1, 6, 1)
	s.under(d, 3, 25, nil)
	s.scales(t, d, 2)
	if n := s.count(api.ReplicaWaiting, 0); n != 0 {
		t.Errorf("%d 个副本在排队等卡", n)
	}
	if st := s.scaler.status("a"); st.Needed != 5 || !strings.Contains(st.Short, "想加到 5 个，现在放不下") {
		t.Errorf("%+v", st)
	}
	if msg := s.said("AutoScaleShort"); len(msg) != 1 {
		t.Error("放不下时只说一次", msg)
	}
	other.Want = 1
	s.under(d, 2, 25, nil)
	s.scales(t, d, 3)

	// 有温备时先用它；补不上新的温备时说明，也不排队。
	s = newSim(t, 2)
	d = s.auto("b", 1, 3, 1)
	d.Warm = 1
	s.under(d, 1, 3, nil)
	s.want(api.ReplicaRunning, 1, 2)
	s.under(d, 2, 10, nil)
	s.scales(t, d, 2)
	for _, r := range s.w.Replicas {
		if r.Standby || r.State != api.ReplicaRunning {
			t.Errorf("温备应当顶上：%+v", r)
		}
	}
	if st := s.scaler.status("b"); !strings.Contains(st.Short, "温备") {
		t.Errorf("%+v", st)
	}
	// 下限以内的照常排队等卡。
	d.Autoscale.Min, d.Want = 3, 3
	s.run(2)
	s.want(api.ReplicaWaiting, 1, 2)
}

// 更新时先不动；新修订起不来时，按还在服务的旧修订照常加减。
func TestAutoscaleRollout(t *testing.T) { // 2-M4
	s := newSim(t, 8)
	d := s.auto("a", 2, 6, 1)
	s.under(d, 3, 8, nil)
	s.want(api.ReplicaRunning, 1, 2)
	s.hold = true
	s.update(d, 1)
	s.under(d, 3, 20, nil)
	s.scales(t, d, 2)
	if st := s.scaler.status("a"); !strings.Contains(st.Paused, "正在更新") || st.Needed != 4 {
		t.Errorf("%+v", st)
	}
	s.hold, s.broken[2] = false, true
	s.under(d, 1, 20, nil)
	s.scales(t, d, 4)
	s.want(api.ReplicaRunning, 1, 4)
	s.want(api.ReplicaFailed, 2, 1)
	if d.Blocked == "" {
		t.Error("应当说明更新停住了")
	}
	s.under(d, 40, 1, nil)
	s.scales(t, d, 2)
	s.want(api.ReplicaRunning, 1, 2)
	// 修好以后继续更新。
	s.update(d, 1)
	s.under(d, 3, 1, nil)
	s.want(api.ReplicaRunning, 3, 2)
	s.want(api.ReplicaRunning, 1, 0)

	// 新修订要更多的卡，放不下，停住了：旧修订放得下就照样加。
	s = newSim(t, 3)
	d = s.auto("b", 1, 3, 1)
	s.under(d, 1, 3, nil)
	s.update(d, 4)
	s.under(d, 3, 10, nil)
	s.scales(t, d, 2)
	s.want(api.ReplicaRunning, 1, 2)
	s.under(d, 5, 10, nil)
	s.want(api.ReplicaRunning, 1, 2)
}

// 看不全请求时不减：有网关断开，压测、调优，或刚换了主控制面。
func TestAutoscaleBlind(t *testing.T) { // 2-M4
	s := newSim(t, 8)
	d := s.auto("a", 1, 6, 1)
	s.under(d, 3, 20, nil)
	s.scales(t, d, 4)
	s.w.Away = 1
	s.under(d, 40, 1, nil)
	s.scales(t, d, 4)
	if st := s.scaler.status("a"); !strings.Contains(st.Note, "1 个网关和控制面断开") {
		t.Errorf("%+v", st)
	}
	s.under(d, 2, 25, nil) // 加照样加
	s.scales(t, d, 5)
	s.w.Away = 0
	s.under(d, 13, 1, nil) // 断开期间看到的不全，要重新攒够 15 分钟
	s.scales(t, d, 5)
	s.under(d, 4, 1, nil)
	s.scales(t, d, 4)

	s.w.Held = map[string]string{"a": "压测"}
	s.under(d, 30, 200, nil)
	s.scales(t, d, 4)
	s.w.Held = nil
	s.under(d, 14, 1, nil)
	s.scales(t, d, 4)
	s.under(d, 2, 1, nil)
	s.scales(t, d, 3)

	s.scaler.reset()
	s.under(d, 14, 1, nil)
	s.scales(t, d, 3)
	s.w.Gateways = 0
	s.under(d, 30, 0, nil)
	s.scales(t, d, 3)
}

// 到点调整最少几个；下一条到点以前一直算数。
func TestAutoscaleSchedule(t *testing.T) { // 2-M4
	s := newSim(t, 8)
	zone := wire.Zone("")
	s.w.Now = time.Date(2026, 12, 28, 7, 50, 0, 0, zone) // 周一
	d := s.auto("a", 1, 6, 1)
	d.Autoscale.Schedules = []api.AutoscaleSchedule{{Cron: "0 8 * * 1-5", Min: 4}, {Cron: "0 20 * * *", Min: 1}}
	s.under(d, 9.9, 1, nil)
	s.scales(t, d, 1)
	if st := s.scaler.status("a"); st.Min != 1 || st.NextMin != 4 || st.NextAt.In(zone).Format("15:04") != "08:00" {
		t.Errorf("%+v", st)
	}
	s.under(d, 0.3, 1, nil)
	s.scales(t, d, 4)
	if msg := s.said("AutoScaled"); len(msg) != 1 || !strings.Contains(msg[0], "按时间表 0 8 * * 1-5，最少 4 个，由 1 个加到 4 个") {
		t.Error(msg)
	}
	s.under(d, 60, 1, nil)
	s.scales(t, d, 4) // 白天没有请求也不减
	s.w.Now = time.Date(2026, 12, 28, 19, 50, 0, 0, zone)
	s.under(d, 22, 1, nil) // 8 点以后降下来，攒够 15 分钟再一个一个减
	s.scales(t, d, 2)
	s.w.Now = time.Date(2027, 1, 2, 9, 0, 0, 0, zone) // 周六
	s.under(d, 20, 1, nil)
	s.scales(t, d, 1)

	// 不知道每个副本能处理几个时，只按时间表。
	d.per = 0
	s.w.Now = time.Date(2027, 1, 4, 8, 0, 0, 0, zone)
	s.under(d, 2, 100, nil)
	s.scales(t, d, 4)
}

// 排队的请求按分流权重算给各个部署；发给外部来源的不算。
func TestQueuedByDeployment(t *testing.T) { // 2-M4
	got := queuedByDeployment([]service{
		{Name: "x", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "a", Weight: 30}, {Deployment: "b", Weight: 10}, {External: "e", Weight: 60}, {Deployment: "c"}}}},
		{Name: "y", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "a", Weight: 1, Adapter: "l"}}}},
		{Name: "z", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "a", Weight: 1}}}},
	}, map[string]int64{"x": 40, "y": 5})
	if fmt.Sprint(got) != "map[a:35 b:10]" {
		t.Error(got)
	}
}

func TestCheckAutoscale(t *testing.T) { // 2-M4
	for want, a := range map[string]api.Autoscale{
		"min 至少是 1":       {Min: 0, Max: 3},
		"max 应在 4":        {Min: 4, Max: 3},
		"perReplica":      {Min: 1, Max: 3, PerReplica: -1},
		"target":          {Min: 1, Max: 3, Target: 7},
		"5 段":             {Min: 1, Max: 3, Schedules: []api.AutoscaleSchedule{{Cron: "8:00", Min: 2}}},
		"min 应在 1 和 3 之间": {Min: 1, Max: 3, Schedules: []api.AutoscaleSchedule{{Cron: "0 8 * * *", Min: 5}}},
	} {
		if err := checkAutoscale(&a); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s：%v", want, err)
		}
	}
	a := api.Autoscale{Min: 1, Max: 6, PerReplica: 32, Target: 0.6, Schedules: []api.AutoscaleSchedule{{Cron: "0 8 * * 1-5", Min: 4}}}
	if err := checkAutoscale(&a); err != nil {
		t.Error(err)
	}
	if got := autoscaleText(&a); got != "1–6 个，每个副本处理 32 个，用到 60%，0 8 * * 1-5 起最少 4 个" {
		t.Error(got)
	}
}

// 真的控制面、两个网关和假引擎：请求多了就加，少了先等再减；长请求不被打断；有网关断开时不减。
// 规则里的一分钟缩成一秒。
func TestAutoscaleLive(t *testing.T) { // 2-M4
	t.Parallel()
	c := newCluster(t, func(c *Config) { c.AdvertiseURL, c.ScaleMinute = "https://127.0.0.1:1", time.Second })
	c.fakeEngine()
	a := c.admin
	c.node(simnode.Config{Name: "gpu-01", Devices: 4, Engines: true, Engine: func(e *engine.Config) {
		e.TTFT, e.TokenInterval, e.Tokens = 10*time.Millisecond, 100*time.Millisecond, 450
	}})
	sp := localSpec()
	sp.DrainTimeout = ""
	var d api.Deployment
	a.ok("POST", "/deployments", api.DeploymentInput{Name: "demo", MaxInflight: ptr(4), Autoscale: &api.Autoscale{Min: 1, Max: 3, Target: 0.5}, Spec: sp}, &d)
	if d.Replicas != 1 || d.Autoscale == nil {
		t.Fatalf("%+v", d)
	}
	a.ok("POST", "/services", api.ServiceInput{Name: "svc", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "demo", Weight: 1}}}}, nil)
	c.waitState("demo", api.DepRunning)
	var k api.ApiKeyCreated
	a.ok("POST", "/api-keys", api.ApiKeyInput{Name: "app"}, &k)
	tun := newTunnel(t, c.addr)
	gws := []string{c.gatewayAt("gw-a", c.addr), c.gatewayAt("gw-b", tun.addr)}
	c.known(k.Key, gws...)

	ask := func(gw, more string) int {
		req, _ := http.NewRequest("POST", "http://"+gw+"/v1/chat/completions", strings.NewReader(`{"model":"svc","messages":[]`+more+`}`))
		req.Header.Set("Authorization", "Bearer "+k.Key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0
		}
		defer func() { _ = resp.Body.Close() }()
		if b, err := io.ReadAll(resp.Body); err != nil || !strings.Contains(string(b), `"finish_reason"`) {
			t.Logf("%d %v %.300s", resp.StatusCode, err, b)
			return 0
		}
		return resp.StatusCode
	}
	stop := make(chan struct{})
	var short, long sync.WaitGroup
	for i := range 8 {
		short.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					ask(gws[i%2], `,"max_tokens":5`)
				}
			}
		})
	}
	eventually(t, 20*time.Second, "加到 3 个并且都能用", func() bool { d := c.deployment("demo"); return d.Replicas == 3 && d.Ready == 3 })
	if d = c.deployment("demo"); d.Autoscaling == nil || d.Autoscaling.Basis != "maxInflight" || d.Autoscaling.PerReplica != 2 || d.Autoscaling.Inflight+d.Autoscaling.Queued < 4 {
		t.Errorf("%+v", d.Autoscaling)
	}
	codes := make([]int, 2)
	for i := range codes {
		long.Go(func() { codes[i] = ask(gws[0], "") }) // 要跑 45 秒
	}
	tun.cut()
	close(stop)
	short.Wait()
	eventually(t, 10*time.Second, "说明有网关断开", func() bool {
		d := c.deployment("demo")
		return d.Autoscaling != nil && strings.Contains(d.Autoscaling.Note, "断开")
	})
	time.Sleep(18 * time.Second)
	if d = c.deployment("demo"); d.Replicas != 3 {
		t.Errorf("有网关断开时减到了 %d 个", d.Replicas)
	}
	tun.open(t)
	eventually(t, 40*time.Second, "减到 1 个", func() bool { return c.deployment("demo").Replicas == 1 })
	long.Wait()
	if codes[0] != http.StatusOK || codes[1] != http.StatusOK {
		t.Errorf("长请求被打断了：%v", codes)
	}
	var es []api.Event
	a.ok("GET", "/events?limit=200", nil, &es)
	var said []string
	for _, e := range es {
		if e.Reason == "AutoScaled" {
			said = append(said, e.Message)
		}
	}
	t.Log(strings.Join(said, "\n"))
	if len(said) < 3 || !strings.Contains(said[0], "由 2 个减到 1 个") || !strings.Contains(said[len(said)-1], "由 1 个加到") {
		t.Error("每次加减都要有事件")
	}
}

// 谁能改、写错时怎么说、改了不产生新修订；打开以后不能手动改副本数。
func TestAutoscaleSettings(t *testing.T) { // 2-M4
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	c.node(simnode.Config{Name: "gpu-01", Devices: 4, Engines: true})
	c.deploy("demo", 2)
	c.waitState("demo", api.DepRunning)
	put := func(edit func(*api.DeploymentInput)) (int, string) {
		d := c.deployment("demo")
		in := api.DeploymentInput{Name: "demo", Version: d.Version, Spec: d.Spec}
		edit(&in)
		code, b := a.do("PUT", "/deployments/demo", in)
		return code, string(b)
	}
	if code, b := put(func(in *api.DeploymentInput) { in.Autoscale = &api.Autoscale{Min: 1, Max: 3} }); code < 400 || !strings.Contains(b, "不知道每个副本适合同时处理几个") {
		t.Error(code, b)
	}
	if code, b := put(func(in *api.DeploymentInput) {
		in.Autoscale, in.Replicas = &api.Autoscale{Min: 1, Max: 3, PerReplica: 8}, ptr(2)
	}); code < 400 || !strings.Contains(b, "不要写 replicas") {
		t.Error(code, b)
	}
	if code, b := put(func(in *api.DeploymentInput) { in.Autoscale = &api.Autoscale{Min: 3, Max: 4, PerReplica: 8} }); code != http.StatusOK {
		t.Fatal(code, b)
	}
	d := c.deployment("demo")
	if d.Replicas != 3 || d.Revision != 1 || d.Autoscale == nil || d.Autoscale.Max != 4 {
		t.Errorf("%+v", d)
	}
	for _, x := range []struct {
		method, path string
		in           any
	}{
		{"POST", "/deployments/demo/actions", api.DeploymentAction{Action: "scale", Replicas: 1}},
		{"PUT", "/deployments/demo", api.DeploymentInput{Name: "demo", Version: d.Version, Replicas: ptr(1), Spec: d.Spec}},
	} {
		if code, b := a.do(x.method, x.path, x.in); code != http.StatusConflict || !strings.Contains(string(b), "改上下限") {
			t.Error(x.path, code, string(b))
		}
	}
	// 平台刚加减过，正开着编辑页的人不用重来，也不会把数改回去。
	c.exec(`UPDATE deployments SET replicas=4 WHERE name='demo'`)
	a.ok("PUT", "/deployments/demo", api.DeploymentInput{Name: "demo", Version: d.Version, Priority: ptr(5), Spec: d.Spec}, &d)
	if d.Replicas != 4 || d.Priority != 5 {
		t.Errorf("%+v", d)
	}

	doc := "kind: Deployment\nname: demo\nmodel: { source: local, id: /data/models/demo }\nengine: fake\nengineVersion: v1\ndrainTimeout: 3s\n"
	var r api.ApplyResult
	auto := doc + "autoscale:\n  min: 1\n  max: 6\n  perReplica: 32\n  schedules:\n    - { cron: \"0 8 * * 1-5\", min: 2 }\n"
	if a.ok("POST", "/apply", api.ApplyInput{Yaml: auto, DryRun: true}, &r); len(r.Items[0].Changes) != 1 || r.Items[0].Changes[0] != (api.FieldChange{Field: "autoscale", From: "3–4 个，每个副本处理 8 个", To: "1–6 个，每个副本处理 32 个，0 8 * * 1-5 起最少 2 个"}) || r.Items[0].RollsOut {
		t.Errorf("%+v", r)
	}
	a.ok("POST", "/apply", api.ApplyInput{Yaml: auto}, nil)
	for _, y := range []string{auto, doc} { // 再交一次没有变化；不写就不变
		if a.ok("POST", "/apply", api.ApplyInput{Yaml: y}, &r); r.Items[0].Action != "unchanged" {
			t.Errorf("%+v", r)
		}
	}
	// 写了 replicas 就是固定个数。
	a.ok("POST", "/apply", api.ApplyInput{Yaml: doc + "replicas: 1\n"}, nil)
	if d = c.deployment("demo"); d.Autoscale != nil || d.Replicas != 1 || d.Autoscaling != nil {
		t.Errorf("%+v", d)
	}
	if code, b := put(func(in *api.DeploymentInput) { in.Autoscale = &api.Autoscale{Min: 1, Max: 3, PerReplica: 8} }); code != http.StatusOK {
		t.Fatal(code, b)
	}
	eventually(t, 5*time.Second, "看得到现在的情况", func() bool { return c.deployment("demo").Autoscaling != nil })
	if code, b := put(func(in *api.DeploymentInput) { in.Autoscale = &api.Autoscale{} }); code != http.StatusOK {
		t.Fatal(code, b)
	}
	if d = c.deployment("demo"); d.Autoscale != nil || d.Replicas != 1 || d.Revision != 1 {
		t.Errorf("%+v", d)
	}
}

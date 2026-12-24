// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/testdb"
	"github.com/yaibest/yaihub/test/simnode"
)

// inProject 把部署放进项目，和 loadProjects 做的事一样。
func (s *sim) inProject(d *Deployment, p *Project) {
	d.Project = p.Name
	for _, v := range d.Revisions {
		v.Project = p
	}
}

func (s *sim) reasons(dep string) (out []string) {
	for _, r := range s.w.Replicas {
		if r.Deployment == dep && r.State == api.ReplicaWaiting {
			out = append(out, r.Reason)
		}
	}
	return out
}

func TestQuotaWaits(t *testing.T) {
	s := newSim(t, 8)
	p := &Project{Name: "asr", DeviceQuota: 3}
	a := s.deploy("a", 2, 2)
	s.inProject(a, p)
	s.run(4)
	s.want(api.ReplicaRunning, 1, 1)
	want := "项目 asr 的卡数配额不够：已用 2/3 张，还需要 2 张"
	if rs := s.reasons("a"); len(rs) != 1 || !strings.Contains(rs[0], want) {
		t.Fatalf("等待原因应写明已用和配额，得到 %q", rs)
	}
	if len(s.w.reserved) != 0 {
		t.Fatalf("超过配额的副本不该占住别人的卡：%v", s.w.reserved)
	}
	// 别的项目不受影响。
	b := s.deploy("b", 3, 2)
	s.inProject(b, &Project{Name: "llm"})
	s.run(4)
	if n := len(s.reasons("b")); n != 0 {
		t.Fatalf("其他项目也在等：%v", s.reasons("b"))
	}
	// 提高配额后自动继续。这时卡已用满，先给 b 缩容。
	b.Want = 1
	p.DeviceQuota = 4
	s.run(6)
	if n := len(s.reasons("a")); n != 0 {
		t.Fatalf("提高配额后还在等：%v", s.reasons("a"))
	}
}

func TestQuotaLetsReplacementThrough(t *testing.T) {
	// 配额刚好用满时，节点失联和排空都要能换到别的节点。
	for name, hit := range map[string]func(*sim){
		"失联": func(s *sim) { s.run(60, "n1") },
		"排空": func(s *sim) { s.w.Nodes["n1"].Cordoned, s.w.Nodes["n1"].Draining = true, true; s.run(40) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSim(t, 2, 2)
			d := s.deploy("a", 1, 2)
			s.inProject(d, &Project{Name: "asr", DeviceQuota: 2})
			s.w.Nodes["n2"].Cordoned = true
			s.run(4)
			s.w.Nodes["n2"].Cordoned = false
			hit(s)
			ok := false
			for _, r := range s.w.Replicas {
				ok = ok || (r.State == api.ReplicaRunning && r.Members[0].Node == "n2")
			}
			if !ok {
				t.Fatalf("没有换到 n2：%q %+v", s.reasons("a"), s.w.Replicas)
			}
		})
	}
}

func TestQuotaRollingUpdate(t *testing.T) {
	s := newSim(t, 8)
	d := s.deploy("a", 2, 1)
	p := &Project{Name: "asr", DeviceQuota: 2}
	s.inProject(d, p)
	s.run(3)
	s.minServing = 99
	s.update(d, 1)
	s.inProject(d, p)
	s.run(40)
	s.want(api.ReplicaRunning, 2, 2)
	if s.minServing < 1 {
		t.Fatal("更新期间一个副本都没有了")
	}
}

func TestQuotaSharedCard(t *testing.T) {
	// 共享一张卡的副本挤进本项目已经占着的卡时不多占卡，配额满了也能放。
	s := newSim(t, 2)
	p := &Project{Name: "asr", DeviceQuota: 1}
	d := s.deploy("a", 2, 1)
	d.Revisions[1].Spec.Resources = api.Resources{MemoryBudget: "20Gi"}
	s.inProject(d, p)
	s.run(4)
	s.want(api.ReplicaRunning, 1, 2)
	if n := len(projectCards(s.w, "asr", "")); n != 1 {
		t.Fatalf("两个副本应共享 1 张卡，占了 %d 张", n)
	}
	e := s.deploy("whole", 1, 1)
	s.inProject(e, p)
	s.run(3)
	if rs := s.reasons("whole"); len(rs) != 1 || !strings.Contains(rs[0], "已用 1/1 张") {
		t.Fatalf("独占的副本应等配额：%q", rs)
	}
}

func TestPoolLimitsNodes(t *testing.T) {
	s := newSim(t, 2, 2)
	s.w.Nodes["n1"].Pool, s.w.Nodes["n2"].Pool = "train", "online"
	d := s.deploy("a", 2, 2)
	p := &Project{Name: "asr", Pools: []string{"online"}}
	s.inProject(d, p)
	s.run(4)
	s.want(api.ReplicaRunning, 1, 1)
	for _, r := range s.w.Replicas {
		if r.State == api.ReplicaRunning && r.Members[0].Node != "n2" {
			t.Fatalf("放到了不能用的资源池：%s", r.Members[0].Node)
		}
	}
	if rs := s.reasons("a"); len(rs) != 1 || !strings.Contains(rs[0], "在资源池 train，项目 asr 不能使用") {
		t.Fatalf("等待原因应写明资源池：%q", rs)
	}
	p.Pools = nil
	s.run(4)
	s.want(api.ReplicaRunning, 1, 2)
}

// TestProjectScope 逐类对象核对：成员只能看到、改到自己项目的对象；别的项目的一律回答不存在。
func TestProjectScope(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	c.startGateway()
	a := c.admin
	c.node(simnode.Config{Name: "gpu-01", Devices: 8, Engines: true})
	for _, p := range []string{"red", "blue"} {
		a.ok("POST", "/projects", api.ProjectInput{Name: p}, nil)
		a.ok("PUT", "/secrets/"+p+"-tok", api.SecretInput{Project: p, Type: api.SecretToken, Value: "hf_" + p}, nil)
		a.ok("POST", "/deployments", api.DeploymentInput{Name: p + "-dep", Project: p, Replicas: ptr(1), Spec: localSpec()}, nil)
		a.ok("POST", "/services", api.ServiceInput{Name: p + "-svc", Project: p, Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: p + "-dep", Weight: 100}}}}, nil)
	}
	keys := map[string]api.ApiKeyCreated{}
	for _, p := range []string{"red", "blue"} {
		var k api.ApiKeyCreated
		a.ok("POST", "/api-keys", api.ApiKeyInput{Name: p + "-key", Project: p}, &k)
		keys[p] = k
		c.waitState(p+"-dep", api.DepRunning)
	}
	a.ok("POST", "/users", api.UserInput{Name: "ruby", Role: api.RoleOperator, Password: "initial-password", Projects: []string{"red"}}, nil)
	ruby := c.login("ruby", "initial-password")

	// 列表里只有自己项目的。
	for _, p := range []string{"/deployments", "/services", "/api-keys", "/secrets", "/projects", "/events?limit=500", "/usage", "/nodes", "/models", "/overview"} {
		_, b := ruby.do("GET", p, nil)
		if strings.Contains(string(b), "blue") {
			t.Errorf("GET %s 里出现了其他项目的内容：%s", p, b)
		}
	}
	for _, p := range []string{"/deployments", "/services", "/api-keys", "/secrets", "/projects", "/events?limit=500"} {
		if _, b := ruby.do("GET", p, nil); !strings.Contains(string(b), "red") {
			t.Errorf("GET %s 里没有自己项目的内容：%s", p, b)
		}
	}
	// 占着的卡仍显示为占用，但不说是谁。
	var n api.Node
	ruby.ok("GET", "/nodes/gpu-01", nil, &n)
	hidden := 0
	for _, d := range n.Devices {
		if d.Hidden {
			hidden++
			if d.Replica != "" {
				t.Errorf("透露了其他项目的副本：%+v", d)
			}
		}
	}
	if hidden != 1 {
		t.Errorf("应有 1 张卡显示为其他项目占用，得到 %d", hidden)
	}

	// 逐个接口：以别的项目的对象为目标都是 404。
	blueID := c.replicas("blue-dep")[0].Id
	for _, x := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/deployments/blue-dep", nil}, {"PUT", "/deployments/blue-dep", api.DeploymentInput{Name: "blue-dep", Version: 1, Spec: localSpec()}}, {"DELETE", "/deployments/blue-dep", nil},
		{"POST", "/deployments/blue-dep/actions", map[string]any{"action": "stop"}}, {"GET", "/deployments/blue-dep/revisions", nil}, {"GET", "/deployments/blue-dep/revisions/diff?from=1&to=1", nil},
		{"GET", "/deployments/blue-dep/replicas", nil}, {"POST", "/deployments/blue-dep/replicas/" + blueID + "/restart", nil}, {"GET", "/deployments/blue-dep/logs", nil}, {"GET", "/deployments/blue-dep/metrics", nil},
		{"GET", "/services/blue-svc", nil}, {"PUT", "/services/blue-svc", api.ServiceInput{Name: "blue-svc", Version: 1}}, {"DELETE", "/services/blue-svc", nil}, {"GET", "/projects/blue", nil},
	} {
		if code, b := ruby.do(x.method, x.path, x.body); code != http.StatusNotFound {
			t.Errorf("%s %s 应为 404，得到 %d %s", x.method, x.path, code, b)
		}
	}
	// 引用、占用名字、指定别的项目都不行。
	ruby.fails(http.StatusNotFound, "POST", "/services", api.ServiceInput{Name: "x", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "blue-dep", Weight: 1}}}})
	ruby.fails(http.StatusForbidden, "POST", "/deployments", api.DeploymentInput{Name: "x", Project: "blue", Replicas: ptr(0), Spec: localSpec()})
	if b := ruby.fails(http.StatusConflict, "POST", "/deployments", api.DeploymentInput{Name: "blue-dep", Replicas: ptr(0), Spec: localSpec()}); strings.Contains(b, "项目") {
		t.Errorf("名字冲突时透露了归属：%s", b)
	}
	ruby.fails(http.StatusBadRequest, "POST", "/apply", api.ApplyInput{Yaml: "kind: Deployment\nname: blue-dep\nmodel: { source: local, id: /data/x }\nengine: fake\nengineVersion: v1\n"})
	spec := localSpec()
	spec.Settings = api.EnvSettings{Huggingface: api.ModelSourceSettings{TokenSecret: "blue-tok"}}
	ruby.fails(http.StatusNotFound, "POST", "/deployments", api.DeploymentInput{Name: "y", Replicas: ptr(0), Spec: spec})
	if b := a.fails(http.StatusBadRequest, "POST", "/deployments", api.DeploymentInput{Name: "y", Project: "red", Replicas: ptr(0), Spec: spec}); !strings.Contains(b, "不属于项目 red") {
		t.Errorf("应说明凭据不属于本项目：%s", b)
	}
	// 只在一个项目里时，不写项目就放进它。
	ruby.ok("POST", "/deployments", api.DeploymentInput{Name: "red-two", Replicas: ptr(0), Spec: localSpec()}, nil)
	if p := c.deployment("red-two").Project; p != "red" {
		t.Errorf("默认项目不对：%q", p)
	}

	// 项目的密钥只能调用本项目的服务；体验页也一样。
	eventually(t, 5*time.Second, "网关可以调用", func() bool { code, _ := c.chat(keys["red"].Key, "red-svc"); return code == 200 })
	if code, _ := c.chat(keys["red"].Key, "blue-svc"); code == 200 {
		t.Error("red 的密钥能调用 blue 的服务")
	}
	play := func(x *client, model string) int {
		code, _ := x.do("POST", "/playground/v1/chat/completions", map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": "hi"}}})
		return code
	}
	if x := play(ruby, "red-svc"); x != 200 {
		t.Errorf("体验自己项目的服务得到 %d", x)
	}
	if x := play(ruby, "blue-svc"); x == 200 {
		t.Error("体验页能调用其他项目的服务")
	}
	if x := play(a, "blue-svc"); x != 200 {
		t.Errorf("管理员体验得到 %d", x)
	}

	// 移动：服务和部署必须一起走，不满足时一个都不动。
	if b := a.fails(http.StatusConflict, "POST", "/projects/red/move", api.ProjectMove{Deployments: []string{"blue-dep"}}); !strings.Contains(b, "一起移动") {
		t.Errorf("应说明要一起移动：%s", b)
	}
	if p := c.deployment("blue-dep").Project; p != "blue" {
		t.Fatalf("失败的移动改了归属：%s", p)
	}
	// 音色也属于项目：别人看不到它的事件；限定了服务时必须和服务一起移动。
	if _, err := c.s.db.Exec(t.Context(), `INSERT INTO voices (id, name, project, consent, ref_text, services, content_type, size_bytes, uploaded_by) VALUES ('v1', 'Ming', 'blue', '本人同意', '', '{blue-svc}', 'audio/wav', 1, 'admin')`); err != nil {
		t.Fatal(err)
	}
	c.s.emit(t.Context(), api.LevelInfo, "voice/Ming", "VoiceUploaded", "上传了音色 Ming")
	var es []api.Event
	if ruby.ok("GET", "/events?object=voice/Ming", nil, &es); len(es) != 0 {
		t.Errorf("看到了其他项目的音色事件：%+v", es)
	}
	all := api.ProjectMove{Deployments: []string{"blue-dep"}, Services: []string{"blue-svc"}, ApiKeys: []string{keys["blue"].ApiKey.Id}, Secrets: []string{"blue-tok"}}
	if b := a.fails(http.StatusConflict, "POST", "/projects/red/move", all); !strings.Contains(b, "音色 Ming") {
		t.Errorf("应说明音色要一起移动：%s", b)
	}
	all.Voices = []string{"Ming"}
	a.ok("POST", "/projects/red/move", all, nil)
	if ruby.ok("GET", "/events?object=voice/Ming", nil, &es); len(es) != 1 {
		t.Errorf("移动后应看到音色事件：%+v", es)
	}
	ruby.ok("GET", "/deployments/blue-dep", nil, nil)
	if c.replicas("blue-dep")[0].Id != blueID {
		t.Error("移动项目不该重启副本")
	}
	eventually(t, 5*time.Second, "移动后密钥跟着能调用新项目的服务", func() bool { code, _ := c.chat(keys["red"].Key, "blue-svc"); return code == 200 })
	a.ok("DELETE", "/projects/blue", nil, nil)
	a.fails(http.StatusConflict, "DELETE", "/projects/red", nil)
	a.fails(http.StatusBadRequest, "DELETE", "/projects/default", nil)

	// 不在任何项目里的人看不到东西，但能登录。
	a.ok("PUT", "/users/ruby", map[string]any{"name": "ruby", "role": "operator", "projects": []string{}}, nil)
	var ds []api.Deployment
	if ruby.ok("GET", "/deployments", nil, &ds); len(ds) != 0 {
		t.Errorf("没有项目的人看到了 %d 个部署", len(ds))
	}
	ruby.fails(http.StatusForbidden, "POST", "/deployments", api.DeploymentInput{Name: "z", Replicas: ptr(0), Spec: localSpec()})
}

// TestEventStreamScope 确认实时事件流也按项目过滤。
func TestEventStreamScope(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.admin.ok("POST", "/projects", api.ProjectInput{Name: "blue"}, nil)
	c.admin.ok("POST", "/users", api.UserInput{Name: "vic", Role: api.RoleViewer, Password: "initial-password"}, nil)
	vic := c.login("vic", "initial-password")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", vic.base+"/events?watch=true", nil)
	req.Header.Set("Authorization", "Bearer "+vic.token)
	resp, err := vic.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	c.admin.ok("PUT", "/projects/blue", api.ProjectInput{Version: 1, DeviceQuota: 4}, nil)
	c.admin.ok("PUT", "/projects/default", api.ProjectInput{Version: 1, DeviceQuota: 7}, nil)
	var got strings.Builder
	buf := make([]byte, 4096)
	for !strings.Contains(got.String(), "project/default") {
		n, err := resp.Body.Read(buf)
		got.Write(buf[:n])
		if err != nil {
			if err != io.EOF {
				t.Fatalf("没有等到自己项目的事件：%v %s", err, got.String())
			}
			break
		}
	}
	if strings.Contains(got.String(), "blue") {
		t.Fatalf("事件流里有其他项目的事件：%s", got.String())
	}
}

// TestQuotaAndPoolsInCluster 走完整的接口和数据库：配额、资源池、逐层配置、资源池自己的网关。
func TestQuotaAndPoolsInCluster(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	a.ok("POST", "/pools", api.PoolInput{Name: "online", Settings: api.EnvSettings{HttpProxy: "http://pool-proxy:3128", NoProxy: "pool.internal"}}, nil)
	a.fails(http.StatusConflict, "POST", "/pools", api.PoolInput{Name: "online"})
	a.ok("POST", "/projects", api.ProjectInput{Name: "red", DeviceQuota: 1, Pools: []string{"online"}}, nil)
	a.fails(http.StatusNotFound, "POST", "/projects", api.ProjectInput{Name: "bad", Pools: []string{"nope"}})
	c.node(simnode.Config{Name: "gpu-01", Devices: 4, Engines: true})
	c.node(simnode.Config{Name: "gpu-02", Devices: 4, Engines: true})
	setPool := func(node, pool string, env api.EnvSettings) {
		var n api.Node
		a.ok("GET", "/nodes/"+node, nil, &n)
		a.ok("PUT", "/nodes/"+node, api.NodeInput{Version: n.Version, Labels: n.Labels, Pool: pool, Settings: env}, nil)
	}
	setPool("gpu-02", "online", api.EnvSettings{NoProxy: "node.internal"})

	var es []api.EffectiveSetting
	a.ok("GET", "/nodes/gpu-02/effective-config", nil, &es)
	got := map[string]string{}
	for _, e := range es {
		got[e.Key] = e.Value + "@" + e.Source
	}
	if got["httpProxy"] != "http://pool-proxy:3128@pool" || got["noProxy"] != "node.internal@node" {
		t.Fatalf("逐层合并不对：%v", got)
	}

	a.ok("POST", "/deployments", api.DeploymentInput{Name: "red-dep", Project: "red", Replicas: ptr(2), Spec: localSpec()}, nil)
	eventually(t, 10*time.Second, "一个副本在 online 池运行，另一个等配额", func() bool {
		run, wait := 0, 0
		for _, r := range c.replicas("red-dep") {
			if r.State == api.ReplicaRunning && r.Members[0].Node == "gpu-02" {
				run++
			}
			if r.State == api.ReplicaWaiting && strings.Contains(r.Reason, "已用 1/1 张") {
				wait++
			}
		}
		return run == 1 && wait == 1
	})
	var p api.Project
	if a.ok("GET", "/projects/red", nil, &p); p.DevicesUsed != 1 || p.Deployments != 1 {
		t.Fatalf("项目用量不对：%+v", p)
	}
	var pl api.Pool
	if a.ok("GET", "/pools/online", nil, &pl); pl.DevicesUsed != 1 || pl.Devices != 4 || !slices.Equal(pl.Nodes, []string{"gpu-02"}) || !slices.Equal(pl.Projects, []string{"red"}) {
		t.Fatalf("资源池统计不对：%+v", pl)
	}
	a.fails(http.StatusConflict, "DELETE", "/pools/online", nil)
	a.fails(http.StatusBadRequest, "DELETE", "/pools/default", nil)

	// 资源池自己的网关只拿到池里的副本，和能用这个池的项目的服务。
	c.deploy("shared", 2)
	a.ok("POST", "/services", api.ServiceInput{Name: "shared", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "shared", Weight: 100}}}}, nil)
	a.ok("POST", "/services", api.ServiceInput{Name: "red", Project: "red", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "red-dep", Weight: 100}}}}, nil)
	c.waitState("shared", api.DepRunning)
	view := func(pool string) (svcs []string, nodes map[string]bool) {
		ctx := context.Background()
		w, err := c.s.loadWorld(ctx, c.s.db)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := c.s.buildSnapshot(ctx, w)
		if err != nil {
			t.Fatal(err)
		}
		snap, nodes = poolSnapshot(snap, w, pool), map[string]bool{}
		for _, v := range snap.Services {
			svcs = append(svcs, v.Name)
		}
		on := map[string]string{}
		for _, r := range w.Replicas {
			if len(r.Members) > 0 {
				on[r.ID] = r.Members[0].Node
			}
		}
		for _, d := range snap.Deployments {
			for _, r := range d.Replicas {
				nodes[on[r.Id]] = true
			}
		}
		slices.Sort(svcs)
		return svcs, nodes
	}
	if svcs, nodes := view("default"); !slices.Equal(svcs, []string{"shared"}) || nodes["gpu-02"] {
		t.Fatalf("default 池的网关拿到了 %v %v", svcs, catalog.SortedKeys(nodes))
	}
	if svcs, nodes := view("online"); !slices.Equal(svcs, []string{"red", "shared"}) || nodes["gpu-01"] {
		t.Fatalf("online 池的网关拿到了 %v %v", svcs, catalog.SortedKeys(nodes))
	}
	if svcs, nodes := view(""); len(svcs) != 2 || len(nodes) != 2 {
		t.Fatalf("共用网关拿到了 %v %v", svcs, nodes)
	}
}

// TestMigrateFromPhase1 用第 1 阶段的库升级：对象都在 default 项目里，原来的用户看到的不变，webhook 变成推送渠道。
func TestMigrateFromPhase1(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := store.Open(ctx, testdb.URL(t), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.MigrateTo(ctx, 1); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users (name, role, password_hash) VALUES ('ann','admin','x'),('op','operator','x')`,
		`INSERT INTO cluster (id, epoch, settings) VALUES (1, 1, '{"webhooks":[{"url":"http://a","minLevel":"warn"},{"url":"http://b","headerSecret":"h"}]}')`,
		`INSERT INTO events (time, level, object, reason, message, actor) VALUES (now(),'info','deployment/x','A','a',''),(now(),'info','node/x','A','a','')`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var members, channels, projects string
	if err := db.QueryRow(ctx, `SELECT (SELECT string_agg(project||'/'||user_name, ',') FROM project_members), (SELECT settings::text FROM cluster), (SELECT string_agg(object||'='||project, ',' ORDER BY object) FROM events)`).Scan(&members, &channels, &projects); err != nil {
		t.Fatal(err)
	}
	if members != "default/op" || projects != "deployment/x=default,node/x=" {
		t.Fatalf("归属不对：%s；%s", members, projects)
	}
	if strings.Contains(channels, "webhooks") || !strings.Contains(channels, `"name": "webhook-2"`) || !strings.Contains(channels, `"headerSecret": "h"`) {
		t.Fatalf("设置没有迁移：%s", channels)
	}
}

// 真的起两个网关：一个只服务资源池 online，一个服务全部。
func TestPoolGateway(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	a.ok("POST", "/pools", api.PoolInput{Name: "online"}, nil)
	for i, name := range []string{"gpu-01", "gpu-02"} {
		c.node(simnode.Config{Name: name, Devices: 2, Engines: true})
		eventually(t, 5*time.Second, "上线", func() bool { return len(c.s.nodes.online()) == i+1 })
	}
	var n api.Node
	a.ok("GET", "/nodes/gpu-02", nil, &n)
	a.ok("PUT", "/nodes/gpu-02", api.NodeInput{Version: n.Version, Labels: n.Labels, Pool: "online"}, nil)
	key := map[string]string{}
	for team, pool := range map[string]string{"in": "online", "out": "default"} {
		a.ok("POST", "/projects", api.ProjectInput{Name: team, Pools: []string{pool}}, nil)
		a.ok("POST", "/deployments", api.DeploymentInput{Name: "dep-" + team, Project: team, Replicas: ptr(1), Spec: localSpec()}, nil)
		a.ok("POST", "/services", api.ServiceInput{Name: "svc-" + team, Project: team, Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "dep-" + team, Weight: 1}}}}, nil)
		key[team] = c.key(api.ApiKeyInput{Name: team, Project: team})
		c.waitState("dep-"+team, api.DepRunning)
	}
	all, online := c.gatewayAt("gw-all", c.addr), c.gatewayAt("gw-online", c.addr, "online")
	status := func(gw, team string) int { code, _ := ask(gw, key[team], "svc-"+team); return code }
	eventually(t, 10*time.Second, "都能用", func() bool {
		return status(all, "in") == 200 && status(all, "out") == 200 && status(online, "in") == 200
	})
	if code := status(online, "out"); code == 200 {
		t.Error("资源池 online 的网关转发了别的资源池的服务")
	}
	var pool api.Pool
	if a.ok("GET", "/pools/online", nil, &pool); !slices.Equal(pool.Gateways, []string{"gw-online"}) {
		t.Errorf("资源池的网关 %v", pool.Gateways)
	}
}

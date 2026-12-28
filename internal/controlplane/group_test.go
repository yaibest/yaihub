// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/simnode"
)

func groupReq(tp, pp int) Request {
	return Request{Deployment: "big", ModelID: "m", Devices: tp * pp, Vendors: []string{"nvidia"}, TP: tp, Groups: pp, MultiNode: true}
}

func fixed(tp, pp, nodes int) Request {
	r := groupReq(tp, pp)
	r.Nodes = nodes
	return r
}

func TestPlaceGroup(t *testing.T) {
	cases := []struct {
		name  string
		cards []int
		req   Request
		mod   func(*sim, *Request)
		nodes []string // 各成员所在节点；空表示放不下
		text  string   // 结果或原因里应有的文字
	}{
		{"两台各八卡", []int{8, 8}, groupReq(8, 2), nil, []string{"n1", "n2"}, "拆成 2 个成员，每个 8 张"},
		{"单台放得下就不拆", []int{8, 16}, groupReq(8, 2), nil, []string{"n2"}, ""},
		{"单台够大但不空：等，不拆", []int{8, 8, 16}, groupReq(8, 2), func(s *sim, _ *Request) { s.occupy("n3", 0) }, nil, "当前最多 15 张空闲"},
		{"成员数取最少", []int{8, 8, 8, 8}, groupReq(4, 4), nil, []string{"n1", "n2"}, "每个 8 张"},
		{"最少的成员数放不下就拆得更细", []int{4, 4, 4, 4}, groupReq(4, 4), nil, []string{"n1", "n2", "n3", "n4"}, "每个 4 张"},
		{"少一台就一个都不放", []int{8, 8, 8}, groupReq(8, 3), func(s *sim, _ *Request) { s.occupy("n2", 3) }, nil, "需要 3 台节点，每台 8 张同型号的加速卡；当前只有 2 台"},
		{"节点数不够", []int{8, 8}, groupReq(8, 3), nil, nil, "节点数仍然不够（每个成员至少 8 张卡）"},
		{"引擎不支持", []int{8, 8}, groupReq(8, 2), func(_ *sim, r *Request) { r.MultiNode = false }, nil, "没有声明 multi_node"},
		{"型号必须相同", []int{8, 8, 8}, groupReq(8, 2), func(s *sim, _ *Request) {
			for _, d := range s.w.Nodes["n1"].Devices {
				d.Info.Model = "NVIDIA A100"
			}
		}, []string{"n2", "n3"}, ""},
		{"型号不同就放不下，要说清楚", []int{1, 1}, groupReq(1, 2), func(s *sim, _ *Request) { s.w.Nodes["n1"].Devices[0].Info.Model = "NVIDIA A100" }, nil, "各节点的卡型号不同（NVIDIA A100、"},
		{"同一网络域优先", []int{8, 8, 8, 8}, groupReq(8, 2), func(s *sim, r *Request) {
			r.GroupLabel = "switch"
			for n, v := range map[string]string{"n1": "a", "n2": "b", "n3": "c", "n4": "b"} {
				s.w.Nodes[n].Labels["switch"] = v
			}
		}, []string{"n2", "n4"}, "全部成员在同一个 switch（b）里"},
		{"指定两台：一台放得下也拆", []int{16, 8, 8}, fixed(8, 2, 2), nil, []string{"n2", "n3"}, "按你指定的，拆到 2 台节点，每台 8 张"},
		{"指定两台：张量并行跨节点", []int{8, 8}, fixed(16, 1, 2), nil, []string{"n1", "n2"}, "每台 8 张"},
		{"指定两台：只有一台", []int{16}, fixed(8, 2, 2), nil, nil, "需要 2 台节点，每台 8 张同型号的加速卡，符合条件的节点不够"},
		{"指定两台：有一台不空", []int{8, 8}, fixed(8, 2, 2), func(s *sim, _ *Request) { s.occupy("n2", 0) }, nil, "当前只有 1 台有这么多空闲"},
		{"指定两台：型号不同", []int{8, 8}, fixed(8, 2, 2), func(s *sim, _ *Request) {
			for _, d := range s.w.Nodes["n1"].Devices {
				d.Info.Model = "NVIDIA A100"
			}
		}, nil, "各节点的卡型号不同"},
		{"指定两台：引擎不支持", []int{8, 8}, fixed(8, 2, 2), func(_ *sim, r *Request) { r.MultiNode = false }, nil, "没有声明 multi_node"},
		{"指定一台：不拆", []int{8, 8}, fixed(8, 2, 1), nil, nil, "单台节点最多只有 8 张"},
		{"没有同域的也能放", []int{8, 8}, groupReq(8, 2), func(s *sim, r *Request) { r.GroupLabel = "switch"; s.w.Nodes["n1"].Labels["switch"] = "a" }, []string{"n1", "n2"}, "通信会慢一些"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newSim(t, c.cards...)
			if c.mod != nil {
				c.mod(s, &c.req)
			}
			pl, why := Place(s.w, c.req)
			var got []string
			total, size := 0, 0
			if pl != nil {
				why = strings.Join(pl.Reasons, "；")
				size = len(pl.Members[0].Devices)
				for _, m := range pl.Members {
					got = append(got, m.Node)
					total += len(m.Devices)
					if len(m.Devices) != size {
						t.Errorf("成员的卡数不同：%d 和 %d", len(m.Devices), size)
					}
				}
			}
			if !slices.Equal(got, c.nodes) || !strings.Contains(why, c.text) || (pl != nil && total != c.req.Devices) {
				t.Fatalf("得到 %v %q，应为 %v，含 %q", got, why, c.nodes, c.text)
			}
		})
	}
}

// occupy 让一张卡被别的部署占着。
func (s *sim) occupy(node string, i int) {
	s.w.Replicas = append(s.w.Replicas, &Replica{ID: fmt.Sprintf("o-%s-%d", node, i), Deployment: "other", State: api.ReplicaRunning, budgetKnown: true,
		Members: []*Member{{Node: node, Devices: []string{fmt.Sprintf("%s-g%d", node, i)}, NodeState: wire.MemberRunning}}})
}

func (s *sim) group(name string, tp, pp int) *Deployment {
	d := s.deploy(name, 1, tp*pp)
	v := d.Revisions[1]
	v.Spec.Resources = api.Resources{Layout: api.Layout{Tp: tp, Pp: pp}}
	v.Engine.MultiNode = &api.EngineMultiNode{ServeFrom: "leader"}
	return d
}

func TestGroupRestartsTogether(t *testing.T) { // 2-A3
	s := newSim(t, 8, 8)
	s.group("big", 8, 2)
	s.run(3)
	s.want(api.ReplicaRunning, 1, 1)
	r := s.w.Replicas[0]
	if len(r.Members) != 2 || r.DistPort < 25000 || (r.DistPort-25000)%wire.DistSpan != 0 {
		t.Fatalf("成员 %d 个，分布式端口 %d", len(r.Members), r.DistPort)
	}
	id, port := r.ID, r.DistPort
	for i := 1; i <= maxGroupRestarts; i++ {
		r.Members[1].NodeState = wire.MemberFailed
		s.hold = true
		s.step()
		if r.State != api.ReplicaStarting || r.Restarts != i || r.Generation != i+1 || r.DistPort == port {
			t.Fatalf("第 %d 次：%s，重启 %d 次，第 %d 代，端口 %d", i, r.State, r.Restarts, r.Generation, r.DistPort)
		}
		port = r.DistPort
		s.hold = false
		s.run(2)
		s.want(api.ReplicaRunning, 1, 1)
	}
	if s.w.Replicas[0].ID != id {
		t.Fatal("原节点健康时应在原地重启")
	}
	r.Members[0].NodeState = wire.MemberFailed
	s.step()
	s.want(api.ReplicaFailed, 1, 1)

	// 稳定运行后重新计数。
	s = newSim(t, 8, 8)
	s.group("big", 8, 2)
	s.run(3)
	r = s.w.Replicas[0]
	r.Restarts = 2
	s.w.Now = s.w.Now.Add(groupStable)
	s.run(2)
	if r.Restarts != 0 {
		t.Fatalf("稳定运行后还记着 %d 次重启", r.Restarts)
	}
	// 配置错误不重试。
	r.Members[1].NodeState, r.Members[1].NoRetry = wire.MemberFailed, true
	s.step()
	s.want(api.ReplicaFailed, 1, 1)
}

func TestGroupMovesWhenNodeLost(t *testing.T) { // 2-A3
	s := newSim(t, 8, 8, 8)
	s.group("big", 8, 2)
	s.run(3)
	r := s.w.Replicas[0]
	lost := r.Members[1].Node
	s.step(lost)
	for range 4 {
		s.step(lost)
	}
	if r.State != api.ReplicaLost {
		t.Fatalf("状态是 %s", r.State)
	}
	s.run(30, lost)
	s.want(api.ReplicaRunning, 1, 1)
	for _, m := range s.running()[0].Members {
		if m.Node == lost {
			t.Fatal("还在失联的节点上")
		}
	}
	s.run(3) // 节点回来，旧的一组清干净
	if len(s.w.Replicas) != 1 {
		t.Fatalf("剩下 %d 个副本", len(s.w.Replicas))
	}
}

func (s *sim) running() (out []*Replica) {
	for _, r := range s.w.Replicas {
		if r.State == api.ReplicaRunning {
			out = append(out, r)
		}
	}
	return out
}

func TestMayStart(t *testing.T) { // 2-A2
	r := &Replica{Generation: 2, Members: []*Member{{Rank: 0}, {Rank: 1}, {Rank: 2}}}
	check := func(when string, want ...bool) {
		t.Helper()
		for i, m := range r.Members {
			if got := mayStart(r, m); got != want[i] {
				t.Errorf("%s：成员 %d 得到 %v", when, i, got)
			}
		}
	}
	set := func(i, gen int, state, container string, phase api.Phase) {
		m := r.Members[i]
		m.Generation, m.NodeState, m.ContainerID, m.Phase = gen, state, container, string(phase)
	}
	check("刚放好", false, false, false)
	set(0, 2, wire.MemberPrepared, "", api.PhasePreflight)
	set(1, 2, wire.MemberPrepared, "", api.PhasePreflight)
	set(2, 1, wire.MemberRunning, "old", "")
	check("有成员还是上一代", false, false, false)
	set(2, 2, wire.MemberStarting, "", api.PhaseModel)
	check("有成员还在准备模型", false, false, false)
	set(2, 2, wire.MemberPrepared, "", api.PhasePreflight)
	check("都准备好了，0 号先起", true, false, false)
	set(0, 2, wire.MemberStarting, "", api.PhaseCreate)
	check("0 号正在创建容器", true, false, false)
	set(0, 2, wire.MemberStarting, "c0", api.PhaseLoad)
	check("0 号起来了", true, true, true)
	set(1, 2, wire.MemberStarting, "", api.PhaseCreate)
	check("其他成员陆续起来", true, true, true)
	set(2, 2, wire.MemberFailed, "", "")
	check("有成员失败", false, false, false)
	if one := (&Replica{Members: []*Member{{}}}); !mayStart(one, one.Members[0]) {
		t.Error("单成员应该直接启动")
	}
}

func TestSpreadByLabel(t *testing.T) { // 2-A5
	s := newSim(t, 8, 8, 8)
	s.w.Nodes["n1"].Labels["rack"], s.w.Nodes["n2"].Labels["rack"], s.w.Nodes["n3"].Labels["rack"] = "r1", "r1", "r2"
	d := s.deploy("a", 2, 1)
	d.Revisions[1].Spec.Placement.SpreadLabel = "rack"
	s.run(4)
	s.want(api.ReplicaRunning, 1, 2)
	if a, b := s.w.Replicas[0].Members[0].Node, s.w.Replicas[1].Members[0].Node; s.w.Nodes[a].Labels["rack"] == s.w.Nodes[b].Labels["rack"] {
		t.Fatalf("两个副本在 %s 和 %s，同一个机架", a, b)
	}
}

func TestBigReplicaNotStarved(t *testing.T) { // 2-A6
	s := newSim(t, 8)
	small := s.deploy("small", 4, 1)
	s.run(3)
	s.want(api.ReplicaRunning, 1, 4)
	s.group("big", 8, 1)
	s.run(2)
	s.want(api.ReplicaWaiting, 1, 1)
	// 没有卡正在释放、优先级相同：不压着别人。
	small.Want = 5
	s.run(3)
	s.want(api.ReplicaRunning, 1, 5)
	// 小部署整个缩掉，卡开始释放；这时又来了新的小部署，不能插队。
	small.Want = 0
	s.w.Now = s.w.Now.Add(time.Second)
	s.deploy("late", 3, 1)
	s.run(8)
	if r := s.running(); len(r) != 1 || r[0].Deployment != "big" {
		t.Fatalf("在跑的是 %+v", r)
	}
	s.want(api.ReplicaWaiting, 1, 3)
}

func TestPriorityAndReservationLimit(t *testing.T) { // 2-A6
	s := newSim(t, 8)
	s.deploy("busy", 2, 1)
	s.run(3)
	big := s.group("big", 8, 1)
	big.Priority = 10
	s.run(2)
	s.deploy("low", 1, 1)
	s.run(3)
	low := s.of("low")
	if low.State != api.ReplicaWaiting || !strings.Contains(low.Reason, "已预留给部署 big 的副本 1") {
		t.Fatalf("低优先级的应该等着：%s %q", low.State, low.Reason)
	}
	if r := s.of("big"); !strings.Contains(r.Reason, "已为它预留 8 张卡") {
		t.Errorf("大副本的说明是 %q", r.Reason)
	}
	// 优先级更高的不受影响。
	s.deploy("top", 1, 1).Priority = 20
	s.run(3)
	if r := s.of("top"); r.State != api.ReplicaRunning {
		t.Fatalf("更高优先级的副本 %s %q", r.State, r.Reason)
	}
	// 预留到期后放开。
	s.w.Now = s.w.Now.Add(defaultReservation)
	s.run(3)
	if r := s.of("low"); r.State != api.ReplicaRunning {
		t.Fatalf("预留到期后 %s %q", r.State, r.Reason)
	}
}

func (s *sim) of(dep string) *Replica {
	for _, r := range s.w.Replicas {
		if r.Deployment == dep {
			return r
		}
	}
	s.t.Fatalf("没有 %s 的副本", dep)
	return nil
}

func TestSharedCard(t *testing.T) { // 2-C1
	s := newSim(t, 2)
	share := func(name, budget string, want int) {
		s.deploy(name, want, 0).Revisions[1].Spec.Resources = api.Resources{MemoryBudget: budget}
	}
	share("asr", "30Gi", 1)
	share("tts", "30Gi", 1)
	s.run(3)
	s.want(api.ReplicaRunning, 1, 2)
	card := func(dep string) string { return s.of(dep).Members[0].Devices[0] }
	if card("asr") != card("tts") {
		t.Fatal("应该共用一张卡")
	}
	// 95% 是 76 GiB，已用 60，还能放 16，放不下 17。
	share("embed", "17Gi", 1)
	s.run(3)
	if card("embed") == card("asr") {
		t.Fatal("超过了预算上限")
	}
	share("rerank", "16Gi", 1)
	s.run(3)
	if card("rerank") != card("asr") {
		t.Fatal("应该填满已经共享的卡")
	}
	// 整卡副本不能用共享中的卡。
	s.deploy("whole", 1, 1)
	s.run(3)
	if r := s.of("whole"); r.State != api.ReplicaWaiting {
		t.Fatalf("整卡副本放到了 %v", r.Members)
	}
	// 同一部署的副本尽量不在一张卡上。
	s = newSim(t, 2)
	share("asr", "10Gi", 2)
	s.run(4)
	if a, b := s.w.Replicas[0].Members[0].Devices[0], s.w.Replicas[1].Members[0].Devices[0]; a == b {
		t.Fatal("同一部署的两个副本挤在一张卡上")
	}
	share("huge", "79Gi", 1)
	s.run(2)
	if r := s.of("huge"); !strings.Contains(r.Reason, "单张卡的显存小于显存预算") {
		t.Fatalf("原因是 %q", r.Reason)
	}
}

func TestMIG(t *testing.T) { // 2-G1
	s := newSim(t, 2)
	n := s.w.Nodes["n1"]
	n.Devices[0].Info.MigEnabled = true
	n.Devices = append(n.Devices, &Device{Node: "n1", UUID: "MIG-1", Index: 2, Health: api.DeviceHealthy,
		Info: api.Device{Vendor: "nvidia", Model: "NVIDIA H100 80GB HBM3 MIG 1g.10gb", MemoryBytes: 10 << 30, MigParent: "n1-g0"}})
	pl, _ := Place(s.w, Request{Deployment: "x", Devices: 1, Model: "H100"})
	if pl == nil || pl.Members[0].Devices[0].UUID != "n1-g1" {
		t.Fatalf("没写明 MIG 时应该用整卡：%+v", pl)
	}
	pl, _ = Place(s.w, Request{Deployment: "x", Devices: 1, Model: "1g.10gb"})
	if pl != nil {
		t.Fatal("型号里没写 MIG")
	}
	pl, _ = Place(s.w, Request{Deployment: "x", Devices: 1, Model: "MIG 1g.10gb"})
	if pl == nil || pl.Members[0].Devices[0].UUID != "MIG-1" {
		t.Fatalf("得到 %+v", pl)
	}
	if pl, why := Place(s.w, Request{Deployment: "x", Devices: 2, Model: "MIG"}); pl != nil {
		t.Fatalf("多卡副本用了切片：%+v %s", pl, why)
	}
}

func TestWarmStandby(t *testing.T) { // 2-G2
	s := newSim(t, 8, 8)
	d := s.deploy("a", 2, 1)
	d.Warm = 1
	s.run(4)
	s.want(api.ReplicaRunning, 1, 3)
	counts := func() (serving, warm int) {
		for _, r := range s.running() {
			if r.Standby {
				warm++
			} else {
				serving++
			}
		}
		return
	}
	if a, b := counts(); a != 2 || b != 1 {
		t.Fatalf("接请求 %d 个，温备 %d 个", a, b)
	}
	// 接请求的副本坏了：同一轮就顶上，不等新副本加载。
	for _, r := range s.running() {
		if !r.Standby {
			r.Members[0].NodeState = wire.MemberStalled
			break
		}
	}
	s.hold = true
	s.step()
	if a, b := counts(); a != 2 || b != 0 || !s.had("StandbyPromoted") {
		t.Fatalf("故障后接请求 %d 个，温备 %d 个", a, b)
	}
	s.hold = false
	s.run(3)
	if a, b := counts(); a != 2 || b != 1 {
		t.Fatalf("恢复后接请求 %d 个，温备 %d 个", a, b)
	}
	// 滚动更新：接请求的始终不少于 2 个。
	s.update(d, 1)
	for range 20 {
		s.step()
		if a, _ := counts(); a < 2 {
			t.Fatalf("更新中只剩 %d 个接请求", a)
		}
	}
	s.want(api.ReplicaRunning, 2, 3)
	s.want(api.ReplicaRunning, 1, 0)
	d.Warm = 0
	s.run(6)
	if a, b := counts(); a != 2 || b != 0 {
		t.Fatalf("取消温备后接请求 %d 个，温备 %d 个", a, b)
	}
	d.Want = 0
	d.Warm = 1
	s.run(6)
	if len(s.w.Replicas) != 0 {
		t.Fatal("停掉的部署不应该留温备")
	}
}

// 数据并行分到两台机器：每台各自对外服务，参数各写各的，发到哪一台都不返回 401。
func TestGroupDataParallel(t *testing.T) { // 2-J5
	t.Parallel()
	c := newCluster(t, nil)
	c.startGateway()
	for _, name := range []string{"gpu-01", "gpu-02"} {
		c.node(simnode.Config{Name: name, Devices: 2, Engines: true})
	}
	b, err := os.ReadFile("../../test/fake-engine/engine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c.admin.ok("POST", "/engines/fake/versions", api.EngineVersionInput{Yaml: strings.Replace(string(b), "ghcr.io/yaibest/yaihub-fake-engine:dev", "127.0.0.1:1/fake-engine:v1", 1)}, nil)
	spec := localSpec()
	spec.Resources.Layout = api.Layout{Dp: 2, Ep: true, Nodes: 2} // 一台就放得下，仍然按指定的分到两台
	c.admin.ok("POST", "/deployments", api.DeploymentInput{Name: "moe", Replicas: ptr(1), Spec: spec}, nil)
	c.waitState("moe", api.DepRunning)
	r := c.replicas("moe")[0]
	if len(r.Members) != 2 || r.Members[0].Node == r.Members[1].Node {
		t.Fatalf("没有分到两台：%+v", r.Members)
	}
	w, err := c.s.loadWorld(t.Context(), c.s.db)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := c.s.buildSnapshot(t.Context(), w)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range snap.Deployments {
		if x := d.Replicas; d.Name == "moe" && (len(x) != 1 || len(x[0].Endpoints) != 2 || x[0].EngineKeys[0] == x[0].EngineKeys[1]) {
			t.Fatalf("网关应看到两个地址，各用各的密钥：%v", x)
		}
	}
	c.admin.ok("POST", "/services", api.ServiceInput{Name: "moe", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "moe", Weight: 100}}}}, nil)
	key := c.key(api.ApiKeyInput{Name: "app"})
	eventually(t, 10*time.Second, "网关可以调用", func() bool { code, _ := c.chat(key, "moe"); return code == 200 })
	for i := range 6 {
		if code, body := c.chat(key, "moe"); code != 200 {
			t.Fatalf("第 %d 个请求：%d %s", i+1, code, body)
		}
	}
	// 张量并行跨机器时提醒没有 RDMA 会慢。
	spec.Resources.Layout = api.Layout{Tp: 2, Nodes: 2}
	c.node(simnode.Config{Name: "gpu-03", Devices: 1, Engines: true})
	c.node(simnode.Config{Name: "gpu-04", Devices: 1, Engines: true})
	eventually(t, 20*time.Second, "提醒 RDMA", func() bool {
		var p api.DeploymentPreview
		c.admin.ok("POST", "/deployments/preview", api.DeploymentInput{Name: "tp", Replicas: ptr(1), Spec: spec}, &p)
		return slices.ContainsFunc(p.Hints, func(h api.Hint) bool {
			return h.Level == api.LevelWarn && strings.Contains(h.Message, "没有 RDMA 网卡，会很慢")
		})
	})
	spec.Resources.Layout = api.Layout{Tp: 3, Nodes: 2}
	c.admin.fails(http.StatusBadRequest, "POST", "/deployments", api.DeploymentInput{Name: "odd", Replicas: ptr(1), Spec: spec})
}

// 每个成员都对外服务时，请求轮流发给各个成员，每个成员只认自己的引擎密钥。
func TestGroupServesFromAll(t *testing.T) {
	c := newCluster(t, nil)
	c.startGateway()
	for _, name := range []string{"gpu-01", "gpu-02"} {
		c.node(simnode.Config{Name: name, Devices: 1, Engines: true})
	}
	b, err := os.ReadFile("../../test/fake-engine/engine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	y := strings.NewReplacer("ghcr.io/yaibest/yaihub-fake-engine:dev", "127.0.0.1:1/fake-engine:v1", "serve_from: leader", "serve_from: all").Replace(string(b))
	c.admin.ok("POST", "/engines/fake/versions", api.EngineVersionInput{Yaml: y}, nil)
	spec := localSpec()
	spec.Resources.Layout = api.Layout{Tp: 1, Pp: 2}
	c.admin.ok("POST", "/deployments", api.DeploymentInput{Name: "big", Replicas: ptr(1), Spec: spec}, nil)
	c.waitState("big", api.DepRunning)
	c.admin.ok("POST", "/services", api.ServiceInput{Name: "big", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "big", Weight: 100}}}}, nil)
	key := c.key(api.ApiKeyInput{Name: "app"})
	eventually(t, 10*time.Second, "网关可以调用", func() bool { code, _ := c.chat(key, "big"); return code == 200 })
	for i := range 6 {
		if code, body := c.chat(key, "big"); code != 200 {
			t.Fatalf("第 %d 个请求：%d %s", i+1, code, body)
		}
	}
}

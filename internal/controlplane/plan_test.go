// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"fmt"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
)

// sim 模拟一个集群：节点代理在下一步把容器启动好，停止的容器在下一步消失。
type sim struct {
	t      *testing.T
	w      *World
	broken map[int]bool // 会启动失败的修订
	hold   bool         // 为真时启动中的副本不会就绪
	events []PlanEvent
	scaler *scaler
	// 历史上同时在服务的最少副本数。
	minServing int
}

func newSim(t *testing.T, cards ...int) *sim {
	s := &sim{t: t, broken: map[int]bool{}, minServing: 1 << 30}
	s.w = &World{Now: time.Unix(1_800_000_000, 0), Nodes: map[string]*Node{}, Cached: map[string]map[string]bool{}, Inflight: map[string]int{}, Gateways: 1}
	for i, c := range cards {
		s.node(fmt.Sprintf("n%d", i+1), c)
	}
	return s
}

func (s *sim) node(name string, cards int) *Node {
	now := s.w.Now
	n := &Node{Name: name, State: api.NodeOnline, LastSeen: &now, Labels: map[string]string{}, Inventory: api.Inventory{MaxCuda: "13.0"}}
	for i := range cards {
		n.Devices = append(n.Devices, &Device{Node: name, UUID: fmt.Sprintf("%s-g%d", name, i), Index: i, Health: api.DeviceHealthy,
			Info: api.Device{Vendor: "nvidia", MemoryBytes: 80 << 30, Model: "NVIDIA H100 80GB HBM3", ComputeCapability: "9.0", NumaNode: i / 4}})
	}
	for i := range cards {
		for j := i + 1; j < cards; j++ {
			l := api.DeviceLink{A: n.Devices[i].UUID, B: n.Devices[j].UUID, Type: "system"}
			if i/4 == j/4 {
				l.Type = "host"
			}
			if i/2 == j/2 {
				l.Type = "switch"
			}
			n.Inventory.DeviceLinks = append(n.Inventory.DeviceLinks, l)
		}
	}
	s.w.Nodes[name] = n
	return n
}

func (s *sim) deploy(name string, want, devices int) *Deployment {
	d := &Deployment{Name: name, Want: want, Revision: 1, Revisions: map[int]*Revision{1: rev(name, 1, devices)}}
	s.w.Deployments = append(s.w.Deployments, d)
	return d
}

func rev(dep string, n, devices int) *Revision {
	return &Revision{Deployment: dep, Number: n, ModelID: "m", Engine: api.EngineVersionSpec{Devices: []string{"nvidia"}}, Spec: api.DeploymentSpec{Resources: api.Resources{Devices: devices}}}
}

func (s *sim) update(d *Deployment, devices int) {
	d.Revision++
	d.Revisions[d.Revision] = rev(d.Name, d.Revision, devices)
}

func (s *sim) step(dead ...string) {
	s.w.Now = s.w.Now.Add(5 * time.Second)
	now := s.w.Now
next:
	for _, n := range s.w.Nodes {
		for _, x := range dead {
			if x == n.Name {
				continue next
			}
		}
		n.LastSeen = &now
	}
	for _, r := range s.w.Replicas {
		for _, m := range r.Members {
			if n := s.w.Nodes[m.Node]; n == nil || !n.LastSeen.Equal(now) {
				continue
			}
			switch r.State {
			case api.ReplicaStopping, api.ReplicaFailed:
				m.NodeState = wire.MemberGone
			case api.ReplicaStarting:
				m.Generation = r.Generation
				if s.broken[r.Revision] {
					m.NodeState = wire.MemberFailed
				} else if !s.hold {
					m.NodeState = wire.MemberRunning
				}
			}
		}
	}
	p := &Planner{W: s.w, Scaler: s.scaler}
	p.Run()
	s.events = append(s.events, p.Events...)
	var keep []*Replica
	for _, r := range s.w.Replicas {
		if !r.gone {
			keep = append(keep, r)
		}
	}
	s.w.Replicas = keep
	var deps []*Deployment
	for _, d := range s.w.Deployments {
		if !d.gone {
			deps = append(deps, d)
		}
	}
	s.w.Deployments = deps
	s.noSharing()
	serving := s.count(api.ReplicaRunning, 0) + s.count(api.ReplicaDraining, 0)
	s.minServing = min(s.minServing, serving)
}

// noSharing 是始终成立的不变量：一张卡同时只属于一个副本。
func (s *sim) noSharing() {
	owner := map[string]string{}
	for _, r := range s.w.Replicas {
		if !r.holdsDevices() {
			continue
		}
		if s.w.budget(r) > 0 {
			continue
		}
		for _, m := range r.Members {
			if m.NodeState == wire.MemberGone {
				continue
			}
			for _, d := range m.Devices {
				if owner[d] != "" {
					s.t.Fatalf("设备 %s 同时属于副本 %s 和 %s", d, owner[d], r.ID)
				}
				owner[d] = r.ID
			}
		}
	}
}

func (s *sim) run(n int, dead ...string) {
	for range n {
		s.step(dead...)
	}
}

func (s *sim) count(st api.ReplicaState, revision int) int {
	n := 0
	for _, r := range s.w.Replicas {
		if r.State == st && (revision == 0 || r.Revision == revision) {
			n++
		}
	}
	return n
}

func (s *sim) want(st api.ReplicaState, revision, n int) {
	s.t.Helper()
	if got := s.count(st, revision); got != n {
		for _, r := range s.w.Replicas {
			s.t.Logf("  副本 %d 修订 %d %s %q %+v", r.Index, r.Revision, r.State, r.Reason, r.Members)
		}
		for _, e := range s.events {
			s.t.Logf("  %s %s", e.Reason, e.Message)
		}
		s.t.Fatalf("修订 %d 处于 %s 的副本有 %d 个，应为 %d", revision, st, got, n)
	}
}

func (s *sim) had(reason string) bool {
	for _, e := range s.events {
		if e.Reason == reason {
			return true
		}
	}
	return false
}

func TestScaleSpreadsAcrossNodes(t *testing.T) { // U6
	s := newSim(t, 8, 8, 8)
	d := s.deploy("a", 1, 2)
	s.run(3)
	s.want(api.ReplicaRunning, 1, 1)
	d.Want = 3
	s.run(3)
	s.want(api.ReplicaRunning, 1, 3)
	nodes := map[string]bool{}
	for _, r := range s.w.Replicas {
		nodes[r.Members[0].Node] = true
	}
	if len(nodes) != 3 {
		t.Fatalf("3 个副本只分布在 %v", nodes)
	}
	d.Want = 1
	s.run(5)
	s.want(api.ReplicaRunning, 1, 1)
	if len(s.w.Replicas) != 1 {
		t.Fatalf("缩容后还剩 %d 个副本", len(s.w.Replicas))
	}
}

func TestSteadyStateIsIdempotent(t *testing.T) {
	s := newSim(t, 4)
	s.deploy("a", 2, 1)
	s.run(4)
	n := len(s.events)
	s.run(20)
	if len(s.events) != n {
		t.Fatalf("稳定后又产生了事件：%+v", s.events[n:])
	}
}

func TestRollingUpdateStartsBeforeStopping(t *testing.T) {
	s := newSim(t, 8)
	d := s.deploy("a", 3, 1)
	s.run(3)
	s.minServing = 99
	s.update(d, 1)
	s.run(30)
	s.want(api.ReplicaRunning, 2, 3)
	s.want(api.ReplicaRunning, 1, 0)
	if s.minServing < 3 {
		t.Fatalf("更新期间在服务的副本最少只有 %d 个", s.minServing)
	}
	// 回滚就是切回旧修订。
	d.Revision = 1
	s.run(30)
	s.want(api.ReplicaRunning, 1, 3)
}

func TestRollingUpdateStopsFirstWhenFull(t *testing.T) {
	s := newSim(t, 2)
	d := s.deploy("a", 2, 1)
	s.run(3)
	s.minServing = 99
	s.update(d, 1)
	s.run(40)
	s.want(api.ReplicaRunning, 2, 2)
	if !s.had("StopFirst") || s.minServing < 1 {
		t.Fatalf("应提示先停后起，且至少保留 1 个副本；最少 %d", s.minServing)
	}
}

func TestSingleReplicaNeedsConfirmation(t *testing.T) {
	s := newSim(t, 1)
	d := s.deploy("a", 1, 1)
	s.run(3)
	s.update(d, 1)
	s.run(10)
	s.want(api.ReplicaRunning, 1, 1)
	d.Blocked = ""
	s.step()
	if !strings.Contains(d.Blocked, "需要确认") {
		t.Fatalf("应等待确认，实际 %q", d.Blocked)
	}
	d.AllowDowntime = true
	s.run(10)
	s.want(api.ReplicaRunning, 2, 1)
}

func TestBrokenRevisionKeepsOldServing(t *testing.T) {
	s := newSim(t, 8)
	d := s.deploy("a", 2, 1)
	s.run(3)
	s.broken[2] = true
	s.update(d, 1)
	s.run(20)
	s.want(api.ReplicaRunning, 1, 2)
	s.want(api.ReplicaFailed, 2, 1)
	if !strings.Contains(d.Blocked, "启动失败") {
		t.Fatalf("Blocked = %q", d.Blocked)
	}
	// 修好后继续更新。
	s.update(d, 1)
	s.run(30)
	s.want(api.ReplicaRunning, 3, 2)
	s.want(api.ReplicaFailed, 0, 0)
}

func TestFixingFailedDeploymentRestartsAll(t *testing.T) {
	s := newSim(t, 2)
	d := s.deploy("a", 2, 1)
	s.broken[1] = true
	s.run(4)
	s.want(api.ReplicaFailed, 1, 2)
	s.update(d, 1)
	s.run(6)
	s.want(api.ReplicaRunning, 2, 2)
}

func TestNodeLostMigratesAfterGrace(t *testing.T) {
	s := newSim(t, 2, 2)
	s.deploy("a", 2, 1)
	s.run(3)
	s.run(4, "n1") // 20 秒
	s.want(api.ReplicaLost, 0, 1)
	if s.w.Nodes["n1"].State != api.NodeLost {
		t.Fatal("超过 15 秒应标为失联")
	}
	s.run(20, "n1") // 不到 120 秒
	s.want(api.ReplicaRunning, 0, 1)
	s.run(10, "n1")
	s.want(api.ReplicaRunning, 0, 2)
	// 节点恢复后，旧副本被停掉，不会多出来。
	s.run(5)
	s.want(api.ReplicaRunning, 0, 2)
	if len(s.w.Replicas) != 2 {
		t.Fatalf("还剩 %d 个副本", len(s.w.Replicas))
	}
}

func TestNodeBackBeforeReplacementReadyCancelsIt(t *testing.T) {
	s := newSim(t, 1, 1)
	s.deploy("a", 1, 1)
	s.run(3)
	orig, ready := s.w.Replicas[0].ID, *s.w.Replicas[0].ReadyAt
	home := s.w.Replicas[0].Members[0].Node
	s.hold = true
	s.run(35, home)
	s.want(api.ReplicaStarting, 0, 1)
	s.run(4)
	if len(s.w.Replicas) != 1 || s.w.Replicas[0].ID != orig || !s.had("MigrationCancelled") {
		t.Fatalf("应保留原副本：%+v", s.w.Replicas)
	}
	if !s.w.Replicas[0].ReadyAt.Equal(ready) {
		t.Error("引擎没有重启过，就绪时间不应变")
	}
}

func TestReadyAtFollowsEngineRestart(t *testing.T) {
	s := newSim(t, 1, 1)
	s.deploy("a", 1, 1)
	s.run(3)
	r := s.w.Replicas[0]
	first := *r.ReadyAt
	s.hold = true
	r.Members[0].NodeState = wire.MemberStarting // 引擎崩溃，节点代理正在重新启动它
	s.run(2)
	s.want(api.ReplicaStarting, 0, 1)
	s.hold = false
	s.run(2)
	s.want(api.ReplicaRunning, 0, 1)
	if !r.ReadyAt.After(first) {
		t.Error("引擎重新启动后，“运行自”应从新的就绪时间算起")
	}
}

func TestDeviceFaultMovesReplica(t *testing.T) {
	s := newSim(t, 2, 2)
	s.deploy("a", 1, 1)
	s.run(3)
	m := s.w.Replicas[0].Members[0]
	for _, d := range s.w.Nodes[m.Node].Devices {
		if d.UUID == m.Devices[0] {
			d.Health, d.ManualFault, d.HealthReason = api.DeviceFaulty, true, "Xid 79"
		}
	}
	bad := m.Devices[0]
	s.run(5)
	s.want(api.ReplicaRunning, 0, 1)
	if len(s.w.Replicas) != 1 || s.w.Replicas[0].Members[0].Devices[0] == bad {
		t.Fatal("副本没有离开故障卡")
	}
	// 故障卡不再分配。
	s.w.Deployments[0].Want = 4
	s.run(5)
	s.want(api.ReplicaRunning, 0, 3)
	s.want(api.ReplicaWaiting, 0, 1)
}

func TestStalledReplicaRestartsOnOtherCards(t *testing.T) {
	for _, cards := range []int{2, 1} {
		s := newSim(t, cards)
		s.deploy("a", 1, 1)
		s.run(3)
		r := s.w.Replicas[0]
		dev := r.Members[0].Devices[0]
		r.Members[0].NodeState = wire.MemberStalled
		s.run(5)
		s.want(api.ReplicaRunning, 0, 1)
		moved := s.w.Replicas[0].Members[0].Devices[0] != dev
		if s.w.Replicas[0].ID == r.ID || moved != (cards > 1) {
			t.Fatalf("%d 张卡：卡死后应重启，有别的卡时换卡；换卡 = %v", cards, moved)
		}
	}
}

func TestDrainNode(t *testing.T) {
	s := newSim(t, 4, 4)
	s.deploy("a", 2, 1)
	s.deploy("b", 1, 2)
	s.run(3)
	s.minServing = 99
	n := s.w.Nodes["n1"]
	n.Cordoned, n.Draining = true, true
	s.run(15)
	s.want(api.ReplicaRunning, 0, 3)
	for _, r := range s.w.Replicas {
		if r.on("n1") {
			t.Fatal("排空后还有副本")
		}
	}
	if s.minServing < 3 {
		t.Fatalf("排空时每个副本都应先在别处就绪；最少 %d", s.minServing)
	}
	if len(s.w.Replicas) != 3 {
		t.Fatalf("多出了副本：%d", len(s.w.Replicas))
	}
}

func TestDrainWaitsForInflight(t *testing.T) {
	s := newSim(t, 4)
	d := s.deploy("a", 2, 1)
	s.run(3)
	for _, r := range s.w.Replicas {
		s.w.Inflight[r.ID] = 1
	}
	d.Want = 1
	s.run(20)
	s.want(api.ReplicaDraining, 0, 1)
	s.w.Inflight = map[string]int{}
	s.run(3)
	if len(s.w.Replicas) != 1 {
		t.Fatal("请求结束后应停掉")
	}
	// 到时限也停。
	d.Want = 0
	s.w.Inflight[s.w.Replicas[0].ID] = 1
	s.run(1)
	s.w.Now = s.w.Now.Add(31 * time.Minute)
	s.run(3)
	if len(s.w.Replicas) != 0 || !s.had("DrainTimeout") {
		t.Fatal("排空超时后应停掉并记录事件")
	}
}

func TestDeleteDeployment(t *testing.T) {
	s := newSim(t, 2)
	d := s.deploy("a", 3, 1)
	s.run(3)
	s.want(api.ReplicaWaiting, 0, 1)
	d.Deleting = true
	s.run(4)
	if len(s.w.Replicas) != 0 || len(s.w.Deployments) != 0 {
		t.Fatalf("没有清理干净：%d 个副本", len(s.w.Replicas))
	}
}

func TestPlaceRules(t *testing.T) {
	base := func(_ *sim) Request {
		return Request{Deployment: "x", ModelID: "m", Devices: 1, Vendors: []string{"nvidia"}}
	}
	cases := []struct {
		name string
		mod  func(*sim, *Request)
		node string // 期望节点；空表示放不下
		why  string
	}{
		{"节点不在线", func(s *sim, _ *Request) { s.w.Nodes["n1"].State = api.NodeLost }, "n2", ""},
		{"全都不在线", func(s *sim, _ *Request) { s.w.Nodes["n1"].State, s.w.Nodes["n2"].State = api.NodeLost, api.NodeLost }, "", "2 台节点不在线"},
		{"封锁", func(s *sim, _ *Request) { s.w.Nodes["n1"].Cordoned = true }, "n2", ""},
		{"维护中", func(s *sim, _ *Request) { s.w.Nodes["n1"].Maintenance = true }, "n2", ""},
		{"厂商不匹配", func(_ *sim, r *Request) { r.Vendors = []string{"ascend"} }, "", "设备厂商不匹配"},
		{"指定型号", func(s *sim, r *Request) {
			r.Model = "l40s"
			for _, d := range s.w.Nodes["n2"].Devices {
				d.Info.Model = "NVIDIA L40S"
			}
		}, "n2", ""},
		{"降级的卡不分配", func(s *sim, _ *Request) {
			for _, d := range s.w.Nodes["n1"].Devices {
				d.Health = api.DeviceDegraded
			}
		}, "n2", ""},
		{"故障标记的卡不分配", func(s *sim, _ *Request) {
			for _, d := range s.w.Nodes["n1"].Devices {
				d.ManualFault = true
			}
		}, "n2", ""},
		{"驱动支持的 CUDA 太低", func(s *sim, r *Request) { r.CUDA = "13.2"; s.w.Nodes["n2"].Inventory.MaxCuda = "13.4" }, "n2", ""},
		{"CUDA 都不够", func(_ *sim, r *Request) { r.CUDA = "14.0" }, "", "驱动最高支持 CUDA 13.0，镜像需要 14.0"},
		{"算力架构不支持", func(_ *sim, r *Request) { r.Compute = []string{"8.0"} }, "", "算力架构 9.0"},
		{"节点标签", func(s *sim, r *Request) {
			r.Selector = map[string]string{"zone": "b"}
			s.w.Nodes["n2"].Labels["zone"] = "b"
		}, "n2", ""},
		{"同型号才能凑一组", func(s *sim, r *Request) {
			r.Devices = 8
			s.w.Nodes["n1"].Devices[0].Info.Model = "NVIDIA A100"
		}, "n2", ""},
		{"一台放不下，张量并行拆不开", func(_ *sim, r *Request) { r.Devices, r.TP, r.Groups = 16, 16, 1 }, "", "只按张量并行切分时不能跨节点，请把并行布局改成 tp: 8、pp: 2"},
		{"同部署分散", func(s *sim, _ *Request) {
			s.w.Replicas = []*Replica{{ID: "r", Deployment: "x", State: api.ReplicaRunning, Members: []*Member{{Node: "n1", Devices: []string{"n1-g0"}}}}}
		}, "n2", ""},
		{"已缓存的优先", func(s *sim, _ *Request) { s.w.Cached["n2"] = map[string]bool{"m": true} }, "n2", ""},
		{"优先填满已用的节点", func(s *sim, _ *Request) {
			s.w.Replicas = []*Replica{{ID: "r", Deployment: "y", State: api.ReplicaRunning, Members: []*Member{{Node: "n2", Devices: []string{"n2-g0"}}}}}
		}, "n2", ""},
		{"跨插槽不如空节点", func(s *sim, r *Request) {
			r.Devices = 4
			s.w.Replicas = []*Replica{{ID: "r", Deployment: "y", State: api.ReplicaRunning, Members: []*Member{{Node: "n1", Devices: []string{"n1-g0", "n1-g4"}}}}}
		}, "n2", ""},
		{"平台外占用太多的卡不整卡分配", func(s *sim, _ *Request) {
			for _, d := range s.w.Nodes["n1"].Devices {
				d.other = 5 << 30 // 80 GiB 的卡，5% 是 4 GiB
			}
		}, "n2", ""},
		{"少量平台外占用不影响", func(s *sim, _ *Request) {
			for _, d := range s.w.Nodes["n1"].Devices {
				d.other = 1 << 30
			}
		}, "n1", ""},
		{"都被平台外的程序占着", func(s *sim, _ *Request) {
			for _, n := range s.w.Nodes {
				for _, d := range n.Devices {
					d.other = 40 << 30
				}
			}
		}, "", "16 张卡上有平台以外的程序占着显存，不能整卡分配，可以改填显存预算来共享"},
		{"共享时扣掉平台外占用", func(s *sim, r *Request) {
			r.Budget = 40 << 30
			for _, d := range s.w.Nodes["n1"].Devices {
				d.other = 37 << 30 // 上限 76 GiB，还剩 39
			}
		}, "n2", ""},
		{"共享时还放得下", func(s *sim, r *Request) {
			r.Budget = 40 << 30
			for _, d := range s.w.Nodes["n1"].Devices {
				d.other = 35 << 30
			}
			s.w.Nodes["n2"].Cordoned = true
		}, "n1", ""},
		{"刚连上还没有报告显存占用", func(s *sim, _ *Request) {
			for _, d := range s.w.Nodes["n1"].Devices {
				d.measuring = true
			}
		}, "n2", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newSim(t, 8, 8)
			req := base(s)
			c.mod(s, &req)
			pl, why := Place(s.w, req)
			if c.node == "" {
				if pl != nil || !strings.Contains(why, c.why) {
					t.Fatalf("应放不下并说明 %q，实际 %+v %q", c.why, pl, why)
				}
				return
			}
			if pl == nil || pl.Members[0].Node != c.node {
				t.Fatalf("应放到 %s，实际 %+v %q", c.node, pl, why)
			}
		})
	}
}

func TestPlacePicksAdjacentCards(t *testing.T) {
	s := newSim(t, 8)
	s.w.Replicas = []*Replica{{ID: "r", Deployment: "y", State: api.ReplicaRunning, Members: []*Member{{Node: "n1", Devices: []string{"n1-g0", "n1-g3"}}}}}
	pl, _ := Place(s.w, Request{Deployment: "x", Devices: 2})
	if a, b := pl.Members[0].Devices[0].Index, pl.Members[0].Devices[1].Index; a/2 != b/2 {
		t.Fatalf("应选同一交换芯片下的两张卡，实际 %d 和 %d", a, b)
	}
	pl, _ = Place(s.w, Request{Deployment: "x", Devices: 4})
	for _, d := range pl.Members[0].Devices {
		if d.Index < 4 {
			t.Fatalf("4 张卡应都在第二个插槽，实际含 %d", d.Index)
		}
	}
}

func TestWaitReason(t *testing.T) {
	s := newSim(t, 8)
	s.w.Replicas = []*Replica{{ID: "r", Deployment: "y", State: api.ReplicaRunning, Members: []*Member{{Node: "n1", Devices: []string{"n1-g0", "n1-g1"}}}}}
	_, why := Place(s.w, Request{Deployment: "x", Devices: 8, Model: "H100"})
	if want := "需要 8 张同节点、同型号的 H100，当前最多 6 张空闲"; why != want {
		t.Fatalf("得到 %q，应为 %q", why, want)
	}
}

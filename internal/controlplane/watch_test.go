// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"net/http"
	"slices"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/simnode"
)

func TestWatch(t *testing.T) {
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	world := func(now time.Time, seen ...time.Time) *World {
		w := &World{Now: now, Nodes: map[string]*Node{}}
		for i, x := range seen {
			w.Nodes[string(rune('a'+i))] = &Node{State: api.NodeOnline, LastSeen: &x}
		}
		return w
	}
	var x watch
	x.begin(t0)
	for i := 1; i < 100; i++ {
		if got := x.check(at(i)); !got.Equal(t0) {
			t.Fatalf("一直在走动，不应当重新开始：第 %d 秒", i)
		}
	}
	if got := x.check(at(160)); !got.Equal(at(160)) { // 停住了一分钟
		t.Fatalf("停住过却没有重新开始：%v", got.Sub(t0))
	}
	// 主机休眠时单调时钟不走，只有墙上时钟变了。
	x.begin(t0)
	if wall := t0.Round(0).Add(time.Minute); !x.check(wall).Equal(wall) {
		t.Fatal("主机休眠过却没有重新开始")
	}

	const lost, grace = 14 * time.Second, 30 * time.Second
	x.begin(t0)
	clock := 0
	hold := func(w *World) (bool, []PlanEvent) { // 时钟每秒走一次，一直走到 w.Now
		for ; at(clock).Before(w.Now); clock++ {
			x.check(at(clock))
		}
		return x.hold(w, lost, grace)
	}
	if h, _ := hold(world(at(29), at(29))); !h {
		t.Fatal("刚启动时先不判断")
	}
	if h, es := hold(world(at(31), at(17), at(26))); h || es != nil {
		t.Fatalf("还有节点在说话：%v %v", h, es)
	}
	if h, _ := hold(world(at(100), at(1))); h {
		t.Fatal("只有一台节点时，没消息就是它的问题")
	}
	w := world(at(100), at(1), at(1))
	w.Nodes["b"].State = api.NodeLost
	if h, _ := hold(w); h {
		t.Fatal("早就失联的不算，只剩一台")
	}
	// 一台真的坏了，另一台的心跳只是晚到：等它一说话就判，不再另外等。
	if h, _ := hold(world(at(110), at(95), at(101))); !h {
		t.Fatal("都没有消息时先不判断")
	}
	if h, _ := hold(world(at(111), at(95), at(111))); h {
		t.Fatal("心跳晚到不应当重新计时")
	}
	var all []PlanEvent
	for i := 120; i < 170; i++ {
		h, es := hold(world(at(i), at(111), at(110)))
		if all = append(all, es...); !h {
			t.Fatalf("两台同时没消息，应当按控制面断网处理：第 %d 秒", i)
		}
	}
	if len(all) != 1 || all[0].Level != api.LevelCritical {
		t.Fatalf("断网久了应当说一次：%+v", all)
	}
	if h, es := hold(world(at(170), at(170), at(110))); !h || len(es) != 1 || es[0].Level != api.LevelGood {
		t.Fatalf("一台回来之后，给另一台时间重连：%v %+v", h, es)
	}
	if h, _ := hold(world(at(200), at(200), at(110))); h {
		t.Fatal("等够了就要判")
	}
}

// 控制面自己停住、断网：恢复后节点还没连上时，不能判它们失联，否则网关会摘掉全部副本。
func TestControlPlaneStallKeepsServing(t *testing.T) {
	for name, nodes := range map[string][]string{"只有一台节点，控制面停住": {"gpu-01"}, "两台节点，控制面断网": {"gpu-01", "gpu-02"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, func(x *Config) { x.LostAfter, x.ReconnectGrace = 2*time.Second, 4*time.Second })
			c.fakeEngine()
			c.startGateway()
			var sims []*simnode.Node
			for _, n := range nodes {
				sims = append(sims, c.node(simnode.Config{Name: n, Devices: 1, Engines: true}))
			}
			c.deploy("demo", len(nodes))
			c.waitState("demo", api.DepRunning)
			c.admin.ok("POST", "/services", api.ServiceInput{Name: "svc", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "demo", Weight: 100}}}}, nil)
			k := c.key(api.ApiKeyInput{Name: "k"})
			eventually(t, 5*time.Second, "可以调用", func() bool { code, _ := c.chat(k, "svc"); return code == http.StatusOK })
			time.Sleep(c.s.cfg.ReconnectGrace) // 过了刚启动的宽限

			for _, n := range sims {
				n.Stop() // 引擎还在运行，只是和控制面断开
			}
			if len(nodes) == 1 { // 装作进程刚从停住一分钟里醒来
				c.s.watch.mu.Lock()
				c.s.watch.tick = c.s.watch.tick.Add(-time.Minute)
				c.s.watch.mu.Unlock()
				c.s.nodes.mu.Lock()
				for n, at := range c.s.nodes.seen {
					c.s.nodes.seen[n] = at.Add(-time.Minute)
				}
				c.s.nodes.mu.Unlock()
			}
			for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
				if code, b := c.chat(k, "svc"); code != http.StatusOK {
					t.Fatalf("控制面恢复时请求失败：%d %s", code, b)
				}
			}
			for _, n := range sims {
				n.Start()
			}
			eventually(t, 5*time.Second, "节点重新连上", func() bool { return len(c.s.nodes.online()) == len(nodes) })
			var es []api.Event
			c.admin.ok("GET", "/events?limit=200", nil, &es)
			if slices.ContainsFunc(es, func(e api.Event) bool { return e.Reason == "NodeLost" }) {
				t.Fatal("误判了节点失联")
			}
			// 宽限过后，节点真的断开仍然要判。
			time.Sleep(c.s.cfg.ReconnectGrace)
			sims[0].Kill()
			eventually(t, 5*time.Second, "真的失联", func() bool {
				var n api.Node
				c.admin.ok("GET", "/nodes/"+nodes[0], nil, &n)
				return n.State == api.NodeLost
			})
		})
	}
}

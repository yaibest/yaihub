// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/simnode"
)

func TestWatch(t *testing.T) {
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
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
}

// 一秒一秒模拟 5 分钟：节点每 5 秒一次心跳，14 秒没有心跳判失联，控制面刚恢复时宽限 30 秒。
func TestNodeLossTiming(t *testing.T) {
	type spans [][2]int // 从第几秒到第几秒有心跳
	always := spans{{0, 300}}
	for _, c := range []struct {
		name   string
		stall  [2]int // 控制面在这段时间里停住
		nodes  []spans
		lost   []int // 各节点第几秒判失联，0 表示没有判
		events string
	}{
		{"都正常", [2]int{}, []spans{always, always}, []int{0, 0}, ""},
		{"断了一台", [2]int{}, []spans{{{0, 100}}, always}, []int{115, 0}, ""},
		{"三台断了两台", [2]int{}, []spans{{{0, 100}}, {{0, 100}}, always}, []int{115, 115, 0}, ""},
		{"只有一台，断了", [2]int{}, []spans{{{0, 100}}}, []int{115}, ""},
		{"断了一台，另一台的心跳晚到", [2]int{}, []spans{{{0, 100}}, {{0, 105}, {117, 300}}}, []int{117, 0}, ""},
		{"先断一台，剩下的一台后来也断了", [2]int{}, []spans{{{0, 100}}, {{0, 200}}}, []int{115, 215}, ""},
		{"控制面启动后，有一台一直没连上", [2]int{}, []spans{nil, always}, []int{31, 0}, ""},
		{"控制面启动后连上，马上又断了", [2]int{}, []spans{{{0, 5}}, always}, []int{20, 0}, ""},
		{"控制面停住，都重连了", [2]int{100, 160}, []spans{{{0, 100}, {165, 300}}, {{0, 100}, {167, 300}}}, []int{0, 0}, ""},
		{"控制面停住，只有一台节点", [2]int{100, 160}, []spans{{{0, 100}, {180, 300}}}, []int{0}, ""},
		{"控制面停住，有一台重连后真的断了", [2]int{100, 160}, []spans{{{0, 100}, {165, 170}}, {{0, 100}, {165, 300}}}, []int{185, 0}, ""},
		{"控制面停住，有一台没有回来", [2]int{100, 160}, []spans{{{0, 100}}, {{0, 100}, {165, 300}}}, []int{195, 0}, ""},
		{"控制面断网，都回来了", [2]int{}, []spans{{{0, 100}, {200, 300}}, {{0, 102}, {203, 300}}}, []int{0, 0}, "NodesSilent NodesHeard"},
		{"控制面断网，有一台没有回来", [2]int{}, []spans{{{0, 100}}, {{0, 100}, {200, 300}}}, []int{230, 0}, "NodesSilent NodesHeard"},
		{"控制面断网，时间很短", [2]int{}, []spans{{{0, 100}, {120, 300}}, {{0, 102}, {121, 300}}}, []int{0, 0}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t0 := time.Now()
			at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
			before := at(-60) // 上一次运行时留下的
			w := &World{Nodes: map[string]*Node{}}
			for i := range c.nodes {
				w.Nodes[strconv.Itoa(i)] = &Node{Name: strconv.Itoa(i), State: api.NodeOnline, LastSeen: &before}
			}
			lost, events := make([]int, len(c.nodes)), []string{}
			var x watch
			x.begin(t0)
			for s := range 300 {
				if s > c.stall[0] && s < c.stall[1] {
					continue
				}
				w.Now = at(s)
				for i, n := range c.nodes {
					for _, r := range n {
						if s >= r[0] && s <= r[1] && (s-r[0])%5 == 0 {
							now := w.Now
							w.Nodes[strconv.Itoa(i)].LastSeen = &now
						}
					}
				}
				p := &Planner{W: w, LostAfter: 14 * time.Second, Grace: 30 * time.Second}
				p.Since, p.Events = x.trust(w, p.LostAfter)
				for _, e := range p.Events {
					events = append(events, e.Reason)
				}
				p.nodes()
				for i := range lost {
					if w.Nodes[strconv.Itoa(i)].State == api.NodeLost && lost[i] == 0 {
						lost[i] = s
					}
				}
			}
			if !slices.Equal(lost, c.lost) || strings.Join(events, " ") != c.events {
				t.Errorf("判失联的时间 %v，应当是 %v；事件 %v，应当是 %q", lost, c.lost, events, c.events)
			}
		})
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

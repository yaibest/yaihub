// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/simnode"
)

// 热备缓存：运行副本的节点之外默认再备一台；数量可以改；节点失联时副本迁到已有缓存的那台，再补一台热备。
func TestStandbyCache(t *testing.T) {
	t.Parallel()
	c := newCluster(t, func(x *Config) { x.LostAfter = 2 * time.Second })
	c.fakeEngine()
	nodes := map[string]*simnode.Node{}
	for _, name := range []string{"gpu-01", "gpu-02", "gpu-03", "gpu-04"} {
		nodes[name] = c.node(simnode.Config{Name: name, Devices: 1})
	}
	c.settings(func(g *api.GlobalSettings) { g.MigrateAfterSeconds = 1 })
	sp := localSpec()
	sp.Model = api.ModelRef{Source: api.SourceHuggingFace, Id: "o/m", Revision: strings.Repeat("a", 40)}
	c.admin.ok("POST", "/deployments", api.DeploymentInput{Name: "demo", Replicas: ptr(1), Spec: sp}, nil)
	c.waitState("demo", api.DepRunning)
	dead := ""
	at := func() string { // 失联节点上的旧副本要等节点回来才能确认停止
		for _, r := range c.replicas("demo") {
			if r.State == api.ReplicaRunning && r.Members[0].Node != dead {
				return r.Members[0].Node
			}
		}
		return ""
	}
	complete := func() (out []string) {
		var ms []api.ModelVersion
		c.admin.ok("GET", "/models", nil, &ms)
		for _, m := range ms {
			for _, e := range m.Caches {
				if m.Name == "o/m" && e.State == api.CacheComplete {
					out = append(out, e.Node)
				}
			}
		}
		slices.Sort(out)
		return out
	}
	eventually(t, 10*time.Second, "默认多备一台", func() bool { return len(complete()) == 2 && slices.Contains(complete(), at()) })
	time.Sleep(500 * time.Millisecond)
	if n := complete(); len(n) != 2 {
		t.Fatalf("默认只备一台：%v", n)
	}
	had := complete()
	dead = at()
	nodes[dead].Kill()
	eventually(t, 15*time.Second, "副本迁走", func() bool { return at() != "" })
	if !slices.Contains(had, at()) {
		t.Errorf("应当迁到已有缓存的节点：缓存在 %v，迁到了 %s", had, at())
	}
	online := func() (n int) {
		for _, x := range complete() {
			if x != dead {
				n++
			}
		}
		return n
	}
	eventually(t, 10*time.Second, "补一台热备", func() bool { return online() == 2 })

	sp.StandbyCaches = ptr(2)
	var d api.Deployment
	c.admin.ok("GET", "/deployments/demo", nil, &d)
	c.admin.ok("PUT", "/deployments/demo", api.DeploymentInput{Name: "demo", Replicas: ptr(1), Spec: sp, Version: d.Version}, nil)
	eventually(t, 20*time.Second, "按部署的设置备两台", func() bool { return online() == 3 })
}

// 磁盘快满的节点不新增热备；副本重新启动时，已有的热备留着，不会清掉又重新下载。
func TestStandbyKeepsDisk(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	c.node(simnode.Config{Name: "gpu-01", Devices: 1})
	c.node(simnode.Config{Name: "gpu-02", Devices: 1, Disk: 1 << 40, DiskFree: 100 << 30}) // 用了九成
	sp := localSpec()
	sp.Model = api.ModelRef{Source: api.SourceHuggingFace, Id: "o/m", Revision: strings.Repeat("a", 40)}
	wants := func() (n int) {
		if err := c.s.db.QueryRow(t.Context(), `SELECT count(*) FROM cache_wants WHERE reason='standby'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	c.admin.ok("POST", "/nodes/gpu-02/actions", map[string]any{"action": "cordon"}, nil)
	c.admin.ok("POST", "/deployments", api.DeploymentInput{Name: "demo", Replicas: ptr(1), Spec: sp}, nil)
	c.waitState("demo", api.DepRunning)
	time.Sleep(500 * time.Millisecond)
	if n := wants(); n != 0 {
		t.Fatalf("磁盘快满的节点不应当做热备，实际 %d 台", n)
	}
	c.node(simnode.Config{Name: "gpu-03", Devices: 1})
	eventually(t, 10*time.Second, "磁盘够的节点做热备", func() bool { return wants() == 1 })
	c.admin.ok("POST", "/deployments/demo/replicas/"+c.replicas("demo")[0].Id+"/restart", nil, nil)
	for range 40 { // 重启期间每 50 毫秒看一次
		if wants() != 1 {
			t.Fatal("副本重启时热备被取消了")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 只有一台节点时没有地方放热备，不算缺；加了节点再要求。
func TestStandbyOnSingleNode(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	c.node(simnode.Config{Name: "gpu-01", Devices: 1})
	sp := localSpec()
	sp.Model = api.ModelRef{Source: api.SourceHuggingFace, Id: "o/m", Revision: strings.Repeat("a", 40)}
	c.admin.ok("POST", "/deployments", api.DeploymentInput{Name: "demo", Replicas: ptr(1), Spec: sp}, nil)
	c.waitState("demo", api.DepRunning)
	wanted := func() (int, int) {
		var ms []api.ModelVersion
		c.admin.ok("GET", "/models", nil, &ms)
		return ms[0].StandbyWanted, ms[0].StandbyReady
	}
	if n, _ := wanted(); n != 0 {
		t.Errorf("单机不应提示缺热备：要 %d 份", n)
	}
	c.node(simnode.Config{Name: "gpu-02", Devices: 1})
	eventually(t, 10*time.Second, "加了节点后备一份", func() bool { n, ready := wanted(); return n == 1 && ready == 1 })
}

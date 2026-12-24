// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/simnode"
)

// TestScale 用模拟节点验证规模目标。默认跑 1a 的规模；YAIHUB_SCALE=large 跑 1b 的规模。
// 量三件事：一轮调和多久、接口多久返回、改动多久下发到节点。
func TestScale(t *testing.T) {
	size := struct{ nodes, cards, deps, replicas int }{20, 8, 10, 100}
	limit := 500 * time.Millisecond // 管理接口 p99 上限，见设计 01
	switch os.Getenv("YAIHUB_SCALE") {
	case "large":
		size.nodes, size.deps, size.replicas, limit = 200, 50, 1000, 300*time.Millisecond
	case "":
		if testing.Short() {
			t.Skip("短测试跳过")
		}
	}
	c := newCluster(t, func(x *Config) { x.Tick = 2 * time.Second })
	c.fakeEngine()
	c.startGateway()
	var wg sync.WaitGroup
	toks := make([]api.NodeToken, size.nodes)
	for i := range toks {
		c.admin.ok("POST", "/node-tokens", nil, &toks[i])
	}
	begin := time.Now()
	lim := make(chan struct{}, 16)
	for i := range size.nodes {
		wg.Go(func() {
			lim <- struct{}{}
			defer func() { <-lim }()
			n, err := simnode.Join(context.Background(), simnode.Config{Server: c.addr, Fingerprint: c.s.ca.Fingerprint(), Token: toks[i].Token, Name: fmt.Sprintf("gpu-%03d", i), Devices: size.cards, Metrics: true, Status: 500 * time.Millisecond})
			if err != nil {
				t.Error(err)
				return
			}
			n.Start()
			t.Cleanup(n.Kill)
		})
	}
	wg.Wait()
	eventually(t, 60*time.Second, "节点全部上线", func() bool { return len(c.s.nodes.online()) == size.nodes })
	t.Logf("%d 台节点加入并上线用时 %s", size.nodes, time.Since(begin).Round(time.Millisecond))

	begin = time.Now()
	for i := range size.deps {
		c.deploy(fmt.Sprintf("dep-%03d", i), size.replicas/size.deps)
	}
	for i := range size.deps {
		name := fmt.Sprintf("dep-%03d", i)
		eventually(t, 120*time.Second, name+" 全部就绪", func() bool { return c.deployment(name).Ready == size.replicas/size.deps })
	}
	t.Logf("%d 个副本全部就绪用时 %s", size.replicas, time.Since(begin).Round(time.Millisecond))

	measure := func(what string, n int, limit time.Duration, fn func()) {
		var ds []time.Duration
		for range n {
			b := time.Now()
			fn()
			ds = append(ds, time.Since(b))
		}
		slices.Sort(ds)
		p99 := ds[len(ds)*99/100] // 次数不到 100 时就是最大值
		t.Logf("%s：P50 %s，P99 %s", what, ds[len(ds)/2].Round(time.Microsecond), p99.Round(time.Microsecond))
		if p99 > limit {
			t.Errorf("%s 的 P99 是 %s，超过上限 %s", what, p99, limit)
		}
	}
	ctx := context.Background()
	measure("一轮调和", 20, time.Second, func() {
		if err := c.s.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	})
	measure("GET /deployments", 300, limit, func() { c.admin.ok("GET", "/deployments", nil, nil) })
	measure("GET /nodes", 300, limit, func() { c.admin.ok("GET", "/nodes", nil, nil) })
	measure("GET /overview", 300, limit, func() { c.admin.ok("GET", "/overview", nil, nil) })
	per := size.replicas / size.deps
	i := 0
	measure("缩一个副本到状态收敛", 6, 10*time.Second, func() {
		name := fmt.Sprintf("dep-%03d", i)
		i++
		c.admin.ok("POST", "/deployments/"+name+"/actions", api.DeploymentAction{Action: "scale", Replicas: per - 1}, nil)
		eventually(t, 20*time.Second, "收敛", func() bool { return len(c.replicas(name)) == per-1 })
	})
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	t.Logf("进程堆内存（含模拟节点和网关）%d MB，协程 %d", m.HeapAlloc>>20, runtime.NumGoroutine())
}

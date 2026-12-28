// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/yaibest/yaihub/internal/plugin"
)

// 1A-J3：按设计 13“采集什么”的间隔采集。先核对间隔本身，再把它们都缩短到五十分之一，看循环是不是真的按这个节奏走。
func TestCollectIntervals(t *testing.T) {
	for name, c := range map[string]struct{ got, most time.Duration }{
		"加速卡和引擎":  {sampleEvery, 5 * time.Second},
		"压测期间":    {fastEvery, time.Second},
		"主机":      {sampleEvery, 15 * time.Second}, // 和加速卡一起采
		"副本容器":    {statsEvery, 15 * time.Second},
		"加速卡健康":   {healthEvery, 30 * time.Second},
		"网卡等硬件信息": {hostEvery, time.Minute},
	} {
		if c.got > c.most {
			t.Errorf("%s每 %s 采一次，设计是 %s", name, c.got, c.most)
		}
	}
	const scale = 50
	for _, p := range []*time.Duration{&sampleEvery, &fastEvery, &statsEvery, &healthEvery, &hostEvery} {
		setFor(t, p, *p/scale)
	}

	var stats, info atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/stats"):
			stats.Add(1)
		case strings.HasSuffix(r.URL.Path, "/info"):
			info.Add(1)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c, err := client.New(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithAPIVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "fake")
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/yaibest/yaihub/test/fake-device-plugin").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	a := testAgent(t)
	a.id, a.dk, a.plug = &Identity{Server: "https://127.0.0.1:1"}, &docker{c}, plugin.NewRunner(bin)
	defer a.plug.Close()
	k := memberKey{Replica: "r1"}
	a.members[k] = &member{a: a, key: k, container: "x"}
	if _, err := a.plug.Inventory(t.Context()); err != nil { // 第一次要等插件启动，不算在节奏里
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	health := 0
	wg.Go(func() { a.metricsLoop(ctx) })
	wg.Go(func() { a.deviceLoop(ctx) })
	wg.Go(func() {
		for {
			select {
			case <-a.statusCh:
				health++
			case <-ctx.Done():
				return
			}
		}
	})
	wg.Wait()

	// 用“每几轮采一次”来比，机器忙、每一轮都变慢时也不会误报。
	a.mx.mu.Lock()
	samples := len(a.mx.ring)
	a.mx.mu.Unlock()
	t.Logf("样本 %d 个，容器用量 %d 次，健康检查 %d 次，硬件信息 %d 次", samples, stats.Load(), health, info.Load())
	if samples < 10 || health < 5 {
		t.Fatalf("循环没有按时走：样本 %d 个，健康检查 %d 次", samples, health)
	}
	if n := int(stats.Load()); n*3 < samples-2 || n*2 > samples+2 {
		t.Errorf("%d 个样本里只采了 %d 次容器用量，应当每 3 个采一次", samples, n)
	}
	if n := int(info.Load()); n*6 < health-5 || n*3 > health+3 {
		t.Errorf("%d 次健康检查里更新了 %d 次硬件信息，应当每 6 次更新一次", health, n)
	}
}

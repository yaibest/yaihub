// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"slices"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// 网关看着还连着，却收不到新配置：自己断开重连，新配置马上生效。
func TestGatewayRecoversFromSilence(t *testing.T) { // 2-K3
	t.Parallel()
	c := newCluster(t, nil)
	c.s.gateways.statusEvery = 500 * time.Millisecond
	gw := c.gatewayAt("gw-1", c.addr)
	works := func(key string) bool {
		code, _ := ask(gw, key, "nope")
		return code != 401 && code != 503 && code != 0
	}
	key := c.key(api.ApiKeyInput{Name: "before"})
	eventually(t, 10*time.Second, "新密钥生效", func() bool { return works(key) })

	h := c.s.gateways
	h.mu.Lock()
	lost := h.conns["gw-1"]
	delete(h.conns, "gw-1") // 从此推不到它；连接本身还好好的
	h.mu.Unlock()
	if lost == nil {
		t.Fatal("网关没有连着")
	}
	key = c.key(api.ApiKeyInput{Name: "after"})
	eventually(t, 5*time.Second, "重连之后新密钥生效", func() bool { return works(key) })
	h.mu.Lock()
	defer h.mu.Unlock()
	if now := h.conns["gw-1"]; now == nil || now == lost {
		t.Error("应该是一条新的连接")
	}
}

// 一直生成不出快照时记事件；配置很久没改时不误报。
func TestSnapshotStale(t *testing.T) { // 2-K3
	t.Parallel()
	c := newCluster(t, nil)
	built := func() time.Time { return time.UnixMilli(c.s.gateways.built.Load()) }
	reasons := func() (out []string) {
		var es []api.Event
		c.admin.ok("GET", "/events?object=platform", nil, &es)
		for _, e := range es {
			out = append(out, e.Reason)
		}
		return out
	}
	version := func() int64 { return c.s.gateways.status("").Version }
	eventually(t, 5*time.Second, "生成过快照", func() bool { return version() > 0 })
	v, at := version(), built()
	eventually(t, 5*time.Second, "配置没变，时间照样前移", func() bool { return built().Sub(at) > 300*time.Millisecond })
	if version() != v {
		t.Error("配置没变，不该有新版本")
	}
	if c.s.checkSnapshot(t.Context(), false, time.Now()) || len(reasons()) != 0 {
		t.Error("配置没变不算旧", reasons())
	}

	if _, err := c.s.db.Exec(t.Context(), `ALTER TABLE controllers RENAME TO controllers_gone`); err != nil { // 从此每次都生成失败
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	at = built()
	time.Sleep(500 * time.Millisecond)
	if !built().Equal(at) {
		t.Fatal("生成失败时，时间不该前移")
	}
	if c.s.checkSnapshot(t.Context(), false, at.Add(snapshotStale-time.Second)) {
		t.Error("还没到两分钟")
	}
	if !c.s.checkSnapshot(t.Context(), false, at.Add(snapshotStale+time.Second)) || !c.s.checkSnapshot(t.Context(), true, at.Add(snapshotStale+time.Minute)) {
		t.Error("超过两分钟应该算旧")
	}
	if rs := reasons(); !slices.Equal(rs, []string{"SnapshotStale"}) {
		t.Error("应该只记一条", rs)
	}
	if _, err := c.s.db.Exec(t.Context(), `ALTER TABLE controllers_gone RENAME TO controllers`); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "恢复生成", func() bool { return built().After(at) })
	if c.s.checkSnapshot(t.Context(), true, time.Now()) || reasons()[0] != "SnapshotRecovered" {
		t.Error("应该记一条恢复", reasons())
	}
}

func TestMetricsAddress(t *testing.T) { // 2-K3
	s := &Server{cfg: Config{AdvertiseURL: "https://10.0.0.1:8080"}}
	for _, c := range []struct {
		peer string
		port int32
		want string
	}{{"10.0.0.7", 19092, "10.0.0.7:19092"}, {"127.0.0.1", 19092, "10.0.0.1:19092"}, {"::1", 19092, "10.0.0.1:19092"}, {"fd00::7", 19092, "[fd00::7]:19092"}, {"10.0.0.7", 0, ""}, {"", 19092, ""}} {
		if got := s.metricsAddress(c.peer, c.port); got != c.want {
			t.Errorf("%s 得到 %q，应为 %q", c.peer, got, c.want)
		}
	}
}

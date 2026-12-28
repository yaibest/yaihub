// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/simnode"
)

func perMonth(requests int64) api.Quota {
	return api.Quota{Period: api.QuotaMonth, Requests: requests}
}

// quotaCluster 是一套能用服务 svc 的集群，网关由测试自己启动。
func quotaCluster(t *testing.T) *cluster {
	t.Helper()
	// 公布的地址连不上，网关只能走隧道；否则切断后它会按快照里的地址直接连回来。
	c := newCluster(t, func(c *Config) { c.AdvertiseURL = "https://127.0.0.1:1" })
	c.fakeEngine()
	c.node(simnode.Config{Name: "gpu-01", Devices: 4, Engines: true})
	c.deploy("demo", 2)
	c.admin.ok("POST", "/services", api.ServiceInput{Name: "svc", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "demo", Weight: 1}}}}, nil)
	c.waitState("demo", api.DepRunning)
	return c
}

func (c *cluster) limited(name string, q api.Quota) api.ApiKeyCreated {
	c.t.Helper()
	var k api.ApiKeyCreated
	c.admin.ok("POST", "/api-keys", api.ApiKeyInput{Name: name, Quota: q}, &k)
	return k
}

func (c *cluster) usedBy(id string) (u api.QuotaUsed) {
	c.t.Helper()
	var ks []api.ApiKey
	c.admin.ok("GET", "/api-keys", nil, &ks)
	for _, k := range ks {
		if k.Id == id && k.QuotaUsed != nil {
			return *k.QuotaUsed
		}
	}
	return u
}

// known 等每个网关都认得密钥，并且不是在用自己的那一份。
func (c *cluster) known(key string, gws ...string) {
	c.t.Helper()
	for _, g := range gws {
		eventually(c.t, 10*time.Second, "网关认得密钥", func() bool { return listModels(c.t, "http://"+g, key) == http.StatusOK })
	}
	time.Sleep(1500 * time.Millisecond) // 新额度的已用量随下一次更新到
}

type shot struct {
	gw     int
	at     time.Time
	code   int
	tokens int64
}

// drive 从几个网关同时按固定的间隔发请求。
func drive(gws []string, key string, workers int, gap, last time.Duration) (out []shot) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	end := time.Now().Add(last)
	for i, g := range gws {
		for range workers {
			wg.Go(func() {
				for time.Now().Before(end) {
					code, n := ask(g, key, "svc")
					mu.Lock()
					out = append(out, shot{i, time.Now(), code, n})
					mu.Unlock()
					time.Sleep(gap)
				}
			})
		}
	}
	wg.Wait()
	slices.SortFunc(out, func(a, b shot) int { return a.at.Compare(b.at) })
	return out
}

func passed(shots []shot, gw int) (n int64) {
	for _, s := range shots {
		if s.code == http.StatusOK && (gw < 0 || s.gw == gw) {
			n++
		}
	}
	return n
}

// reelect 让控制面退下再当选。
func (c *cluster) reelect() {
	c.t.Helper()
	first := c.s.term()
	dropLeader(c.t, c.s)
	eventually(c.t, 15*time.Second, "退下", func() bool { return first.ctx.Err() != nil })
	eventually(c.t, 15*time.Second, "重新当选", func() bool { return c.s.term() != nil })
}

// 两个网关共用一份额度；重启、换主、保存失败以后，已用量都不变。
func TestQuotaOneLedger(t *testing.T) { // 2-L3
	t.Parallel()
	c := quotaCluster(t)
	tun := newTunnel(t, c.addr)
	gws := []string{c.gatewayAt("gw-a", tun.addr), c.gatewayAt("gw-b", tun.addr)}

	const limit, workers = 300, 4
	k := c.limited("shared", perMonth(limit))
	tk := c.limited("tokens", api.Quota{Period: api.QuotaMonth, Tokens: 3000})
	c.known(k.Key, gws...)
	c.known(tk.Key, gws...)

	t.Run("超出的不多于正在处理的，加上另一个网关五秒内完成的", func(t *testing.T) {
		shots := drive(gws, k.Key, workers, 50*time.Millisecond, 8*time.Second)
		n, stopped := passed(shots, -1), time.Time{}
		for _, s := range shots {
			if s.code == http.StatusOK {
				stopped = s.at
			}
		}
		if n < limit || shots[len(shots)-1].at.Sub(stopped) < time.Second {
			t.Fatalf("应当用完，放行了 %d", n)
		}
		var other [2]int64
		for _, s := range shots {
			if s.code == http.StatusOK && stopped.Sub(s.at) < 5*time.Second {
				other[s.gw]++
			}
		}
		allowed := int64(len(gws)*workers) + max(other[0], other[1])
		t.Logf("额度 %d，两个网关一共放行 %d，超出 %d，允许超出 %d", limit, n, n-limit, allowed)
		if n-limit > allowed {
			t.Error("超出太多")
		}
		eventually(t, 10*time.Second, "每个请求都记上了", func() bool { return c.usedBy(k.ApiKey.Id).Requests == n })
	})

	t.Run("按 token 算的也一样", func(t *testing.T) {
		shots := drive(gws, tk.Key, workers, 50*time.Millisecond, 5*time.Second)
		var sum, most int64
		for _, s := range shots {
			sum, most = sum+s.tokens, max(most, s.tokens)
		}
		t.Logf("额度 3000 token，两个网关一共用掉 %d，每个请求 %d", sum, most)
		if sum < 3000 || shots[len(shots)-1].code != http.StatusTooManyRequests {
			t.Fatal("应当用完")
		}
		eventually(t, 10*time.Second, "每个 token 都记上了", func() bool { return c.usedBy(tk.ApiKey.Id).Tokens == sum })
	})

	t.Run("用完以后说清楚，不让 SDK 重试", func(t *testing.T) {
		req, _ := http.NewRequest("POST", "http://"+gws[0]+"/v1/chat/completions", strings.NewReader(`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+k.Key)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Body.Close() }()
		b, _ := io.ReadAll(r.Body)
		if r.StatusCode != http.StatusTooManyRequests || r.Header.Get("X-Should-Retry") != "false" || r.Header.Get("Retry-After") != "" {
			t.Errorf("%d %v", r.StatusCode, r.Header)
		}
		for _, want := range []string{`"insufficient_quota"`, "密钥", "300", "恢复"} {
			if !strings.Contains(string(b), want) {
				t.Errorf("缺少 %s：%s", want, b)
			}
		}
	})

	t.Run("控制面重新当选，已用量不变", func(t *testing.T) {
		was := c.usedBy(k.ApiKey.Id)
		c.reelect()
		shots := drive(gws, k.Key, 1, 100*time.Millisecond, 4*time.Second)
		if n := passed(shots, -1); n != 0 {
			t.Errorf("放行了 %d 个", n)
		}
		if now := c.usedBy(k.ApiKey.Id); now.Requests != was.Requests {
			t.Errorf("%d → %d", was.Requests, now.Requests)
		}
	})

	t.Run("加额度五秒内生效", func(t *testing.T) {
		more := k.ApiKey
		c.admin.ok("PUT", "/api-keys/"+more.Id, api.ApiKeyInput{Name: more.Name, Version: more.Version, Quota: perMonth(limit * 10)}, nil)
		eventually(t, 5*time.Second, "两个网关都放行", func() bool {
			x, _ := ask(gws[0], k.Key, "svc")
			y, _ := ask(gws[1], k.Key, "svc")
			return x == 200 && y == 200
		})
	})

	t.Run("保存失败会再交，一个不少", func(t *testing.T) {
		x := c.limited("broken", perMonth(1000))
		c.known(x.Key, gws...)
		c.exec(`CREATE SEQUENCE tries`)
		c.exec(`CREATE FUNCTION broken() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM nextval('tries'); RAISE EXCEPTION '磁盘满了'; END $$`)
		c.exec(`CREATE TRIGGER broken BEFORE INSERT ON quota_usage FOR EACH ROW EXECUTE FUNCTION broken()`)
		n := passed(drive(gws, x.Key, 2, 50*time.Millisecond, 2*time.Second), -1)
		var tries int64
		eventually(t, 15*time.Second, "失败了几次", func() bool {
			return c.s.db.QueryRow(t.Context(), `SELECT last_value FROM tries`).Scan(&tries) == nil && tries >= 4
		})
		var rows int
		if err := c.s.db.QueryRow(t.Context(), `SELECT count(*) FROM usage_minutes WHERE key_id=$1`, x.ApiKey.Id).Scan(&rows); err != nil || rows != 0 {
			t.Errorf("用量表和额度在同一个事务里，不该只记下一半：%d %v", rows, err)
		}
		c.exec(`DROP TRIGGER broken ON quota_usage`)
		eventually(t, 10*time.Second, "补上了", func() bool { return c.usedBy(x.ApiKey.Id).Requests == n })
		var sum int64
		if err := c.s.db.QueryRow(t.Context(), `SELECT sum(requests) FROM usage_minutes WHERE key_id=$1`, x.ApiKey.Id).Scan(&sum); err != nil || sum != n {
			t.Errorf("用量表里 %d，放行了 %d：%v", sum, n, err)
		}
	})
}

// 断开一个网关，两边加起来不超过剩余量；它回来、被移除、正常退出以后，留着的那一份都放得回来。
func TestQuotaAwayGateway(t *testing.T) { // 2-L3
	t.Parallel()
	c := quotaCluster(t)
	tun := newTunnel(t, c.addr)
	a, stop := c.gatewayWith("gw-a", tun.addr)
	gws := []string{a, c.gatewayAt("gw-b", c.addr)}
	list := func() (out []string) {
		var gs []api.Gateway
		c.admin.ok("GET", "/gateways", nil, &gs)
		for _, g := range gs {
			if g.Online == (g.AwaySince != nil) {
				t.Errorf("%+v", g)
			}
			out = append(out, fmt.Sprint(g.Id, " ", g.Online))
		}
		return out
	}
	reminded := func() (string, bool) {
		var o api.Overview
		c.admin.ok("GET", "/overview", nil, &o)
		for _, x := range o.Attention {
			if x.Object == "gateway/gw-a" {
				return x.Message, true
			}
		}
		return "", false
	}

	const limit, before = 100, 20
	k := c.limited("away", perMonth(limit))
	k2, k3 := c.limited("removed", perMonth(limit)), c.limited("left", perMonth(limit))
	c.known(k3.Key, gws...)
	c.known(k.Key, gws...)
	if got := list(); !slices.Equal(got, []string{"gw-a true", "gw-b true"}) {
		t.Fatalf("网关列表：%v", got)
	}
	for i := range before {
		if code, _ := ask(gws[i%2], k.Key, "svc"); code != http.StatusOK {
			t.Fatal(code)
		}
	}
	eventually(t, 10*time.Second, "记上了", func() bool { return c.usedBy(k.ApiKey.Id).Requests == before })
	time.Sleep(1500 * time.Millisecond) // 分好的份额随下一次更新到

	tun.cut()
	total := int64(before)
	t.Run("加起来正好是剩余量", func(t *testing.T) {
		shots := drive(gws, k.Key, 4, 20*time.Millisecond, 4*time.Second)
		x, y := passed(shots, 0), passed(shots, 1)
		total += x + y
		t.Logf("剩余 %d，断开的放行 %d，连着的放行 %d", limit-before, x, y)
		if half := int64(limit-before) / 2; x < half || y < half || x+y > limit-before+8 { // 正在处理的请求不中断
			t.Error("应当各用一半")
		}
		if got := list(); !slices.Equal(got, []string{"gw-a false", "gw-b true"}) {
			t.Errorf("网关列表：%v", got)
		}
	})
	t.Run("控制面重新当选以后还替它留着", func(t *testing.T) {
		c.reelect()
		eventually(t, 10*time.Second, "连着的网关回来", func() bool { return slices.Contains(list(), "gw-b true") })
		if n := passed(drive(gws, k.Key, 1, 50*time.Millisecond, 3*time.Second), -1); n != 0 {
			t.Errorf("又放行了 %d 个", n)
		}
		if _, ok := reminded(); ok {
			t.Error("刚断开就提醒太早了")
		}
		c.s.gateways.ledger.mu.Lock()
		c.s.gateways.ledger.away["gw-a"].since = time.Now().Add(-2 * time.Minute)
		c.s.gateways.ledger.mu.Unlock()
		if text, _ := reminded(); !strings.Contains(text, "2 分之 1") {
			t.Errorf("首页应当提醒：%q", text)
		}
	})
	t.Run("回来以后账是对的", func(t *testing.T) {
		tun.open(t)
		eventually(t, 20*time.Second, "断开期间的用量补上了", func() bool { return c.usedBy(k.ApiKey.Id).Requests == total })
		eventually(t, 10*time.Second, "不再留着", func() bool {
			return slices.Equal(list(), []string{"gw-a true", "gw-b true"}) && len(c.s.gateways.ledger.gone()) == 0
		})
		if n := passed(drive(gws, k.Key, 1, 50*time.Millisecond, 2*time.Second), -1); n != 0 {
			t.Errorf("用完了还放行 %d 个", n)
		}
		c.admin.fails(http.StatusConflict, "DELETE", "/gateways/gw-a", nil)
		c.admin.fails(http.StatusNotFound, "DELETE", "/gateways/none", nil)
	})
	t.Run("移除以后，剩下的都归连着的网关", func(t *testing.T) {
		time.Sleep(1500 * time.Millisecond)
		tun.cut()
		eventually(t, 10*time.Second, "断开", func() bool { return slices.Contains(list(), "gw-a false") })
		time.Sleep(time.Second)
		var first int64
		if n := passed(drive(gws[1:], k2.Key, 4, 20*time.Millisecond, 3*time.Second), -1); n < limit/2 || n > limit/2+4 {
			t.Errorf("没有移除时应当放行一半，得到 %d", n)
		} else {
			first = n
		}
		c.admin.ok("DELETE", "/gateways/gw-a", nil, nil)
		if got := list(); !slices.Equal(got, []string{"gw-b true"}) {
			t.Errorf("网关列表：%v", got)
		}
		time.Sleep(1500 * time.Millisecond)
		if n := passed(drive(gws[1:], k2.Key, 4, 20*time.Millisecond, 3*time.Second), -1); first+n < limit || first+n > limit+4 {
			t.Errorf("移除前放行 %d，移除后 %d，加起来应当是 %d", first, n, limit)
		}
	})
	t.Run("正常退出的不用留", func(t *testing.T) {
		tun.open(t)
		eventually(t, 20*time.Second, "回来", func() bool { return slices.Contains(list(), "gw-a true") })
		c.known(k3.Key, gws...)
		for range 10 {
			if code, _ := ask(gws[0], k3.Key, "svc"); code != http.StatusOK {
				t.Fatal(code)
			}
		}
		stop()
		if n := c.usedBy(k3.ApiKey.Id).Requests; n != 10 {
			t.Errorf("退出前应当交上全部用量，得到 %d", n)
		}
		eventually(t, 5*time.Second, "从列表里消失", func() bool { return slices.Equal(list(), []string{"gw-b true"}) })
		time.Sleep(1500 * time.Millisecond)
		if n := passed(drive(gws[1:], k3.Key, 4, 20*time.Millisecond, 3*time.Second), -1); n < limit-10 || n > limit-10+4 {
			t.Errorf("剩下的 %d 个都归还在的网关，放行了 %d", limit-10, n)
		}
	})
}

// 三层额度各由谁定、体验页也管、快用完有事件。
func TestQuotaPeopleAndProjects(t *testing.T) { // 2-L3
	t.Parallel()
	c, uma, pam, keys := team(t)
	a := c.admin
	project := func() (p api.Project) { a.ok("GET", "/projects/red", nil, &p); return p }
	mine := func(x *client) (out []string) {
		var qs []api.MyQuota
		x.ok("GET", "/me/usage", nil, &qs)
		for _, q := range qs {
			out = append(out, fmt.Sprintf("%s %s%s %d/%d", q.Layer, q.Project, q.KeyName, q.Used.Requests, q.Quota.Requests))
		}
		return out
	}
	untilStops := func(x *client, model string) (n int, body string) {
		for range 200 {
			code, b := x.play(model)
			if code != http.StatusOK {
				return n, b
			}
			n++
			time.Sleep(50 * time.Millisecond)
		}
		return n, ""
	}
	eventually(t, 5*time.Second, "网关可以调用", func() bool { code, _ := uma.play("red-svc"); return code == 200 })

	t.Run("谁能定", func(t *testing.T) {
		if got := mine(uma); len(got) != 0 {
			t.Errorf("没有设额度时不列：%v", got)
		}
		uma.fails(http.StatusForbidden, "PUT", "/projects/red/person-quota", perMonth(5))
		pam.fails(http.StatusForbidden, "PUT", "/projects/blue/person-quota", perMonth(5))
		p := project()
		pam.fails(http.StatusForbidden, "PUT", "/projects/red", api.ProjectInput{Name: "red", Version: p.Version, Quota: perMonth(5)})
		for _, bad := range []api.Quota{{Requests: 5}, {Period: "week", Requests: 5}, {Period: api.QuotaDay, Tokens: -1}} {
			pam.fails(http.StatusBadRequest, "PUT", "/projects/red/person-quota", bad)
			a.fails(http.StatusBadRequest, "PUT", "/projects/red", api.ProjectInput{Name: "red", Version: p.Version, DeviceQuota: 4, Quota: bad})
			a.fails(http.StatusBadRequest, "POST", "/api-keys", api.ApiKeyInput{Name: "x", Quota: bad})
		}
		uma.fails(http.StatusForbidden, "GET", "/gateways", nil)
		uma.fails(http.StatusForbidden, "DELETE", "/gateways/gw-1", nil)
	})

	t.Run("每个人的默认额度，体验页也停，单独给一个人改", func(t *testing.T) {
		pam.ok("PUT", "/projects/red/person-quota", perMonth(5), nil)
		time.Sleep(1500 * time.Millisecond)
		_, b := untilStops(uma, "red-svc")
		if !strings.Contains(b, "insufficient_quota") || !strings.Contains(b, "red") {
			t.Errorf("体验页应当停下来，并说清楚：%s", b)
		}
		if got := mine(uma); len(got) != 1 || !strings.HasPrefix(got[0], "person red ") || !strings.HasSuffix(got[0], "/5") {
			t.Errorf("%v", got)
		}
		if code, b := pam.play("red-svc"); code != http.StatusOK {
			t.Errorf("每个人各算各的：%d %s", code, b)
		}
		if code, b := c.chat(keys["red"].Key, "red-svc"); code != http.StatusOK {
			t.Errorf("程序用的密钥不属于哪个人：%d %s", code, b)
		}
		pam.ok("PUT", "/projects/red/members/uma", api.ProjectMemberInput{Quota: ptr(perMonth(1000))}, nil)
		eventually(t, 5*time.Second, "加了就能用", func() bool { code, _ := uma.play("red-svc"); return code == 200 })
		eventually(t, 5*time.Second, "项目管理员看得到他用了多少", func() bool {
			ms := project().Members
			i := slices.IndexFunc(ms, func(x api.ProjectMember) bool { return x.User == "uma" })
			return ms[i].Quota != nil && ms[i].Quota.Requests == 1000 && ms[i].QuotaUsed != nil && ms[i].QuotaUsed.Requests >= 6
		})
		pam.ok("PUT", "/projects/red/members/uma", api.ProjectMemberInput{Quota: &api.Quota{}}, nil)
		eventually(t, 5*time.Second, "单独给他定成不限", func() bool { return len(mine(uma)) == 0 })
		pam.ok("PUT", "/projects/red/members/uma", api.ProjectMemberInput{}, nil)
		eventually(t, 5*time.Second, "回到默认值，已经用完", func() bool { code, _ := uma.play("red-svc"); return code == 429 })
		pam.ok("PUT", "/projects/red/person-quota", api.Quota{}, nil)
		eventually(t, 5*time.Second, "不限", func() bool { code, _ := uma.play("red-svc"); return code == 200 })
	})

	t.Run("自己给自己的密钥定", func(t *testing.T) {
		k := uma.myKey(api.MyApiKeyInput{Name: "本子", Quota: perMonth(3)})
		other := pam.myKey(api.MyApiKeyInput{Name: "别人的", Project: "red"})
		uma.fails(http.StatusNotFound, "PUT", "/me/api-keys/"+other.ApiKey.Id+"/quota", perMonth(3))
		eventually(t, 5*time.Second, "认得密钥", func() bool { return listModels(t, c.gw, k.Key) == http.StatusOK })
		eventually(t, 10*time.Second, "用完", func() bool {
			code, b := c.chat(k.Key, "red-svc")
			return code == 429 && strings.Contains(b, "这个 API 密钥这个月的请求数额度 3 已用完")
		})
		eventually(t, 5*time.Second, "看得到用了多少", func() bool { return slices.Contains(mine(uma), "key red本子 3/3") })
		var v api.ApiKey
		if uma.ok("PUT", "/me/api-keys/"+k.ApiKey.Id+"/quota", perMonth(50), &v); v.Quota.Requests != 50 || v.QuotaUsed == nil || v.QuotaUsed.Requests != 3 {
			t.Errorf("%+v", v)
		}
		eventually(t, 5*time.Second, "改了马上能用", func() bool { code, _ := c.chat(k.Key, "red-svc"); return code == 200 })
	})

	near := func(object string) (out []string) {
		var es []api.Event
		a.ok("GET", "/events?object="+object, nil, &es)
		for _, e := range es {
			if e.Reason == "QuotaNearLimit" {
				out = append(out, e.Message)
			}
		}
		return out
	}
	t.Run("项目的额度管所有人，用到八成有一条事件", func(t *testing.T) {
		p := project()
		var used int64
		if err := c.s.db.QueryRow(t.Context(), `SELECT requests FROM quota_usage WHERE subject='project/red' AND period='month'`).Scan(&used); err != nil {
			t.Fatal(err)
		}
		limit := used + 40
		a.ok("PUT", "/projects/red", api.ProjectInput{Name: "red", Version: p.Version, DeviceQuota: 4, Quota: perMonth(limit)}, nil)
		before := near("project/red")
		time.Sleep(1500 * time.Millisecond)
		if len(near("project/red")) != len(before) {
			t.Error("还没到八成就报了")
		}
		for i := range 34 { // 不到上限，但过了八成
			if code, b := uma.play("red-svc"); code != http.StatusOK {
				t.Fatalf("第 %d 个：%d %s", i, code, b)
			}
		}
		var got []string
		eventually(t, 5*time.Second, "有事件", func() bool { got = near("project/red"); return len(got) > len(before) })
		if !strings.Contains(got[0], fmt.Sprintf("/ %d）", limit)) || !strings.Contains(got[0], "%") {
			t.Errorf("%s", got[0])
		}
		_, b := untilStops(uma, "red-svc")
		if !strings.Contains(b, "insufficient_quota") || !strings.Contains(b, "项目") {
			t.Errorf("%s", b)
		}
		for name, code := range map[string]int{"pam 的体验页": first(pam.play("red-svc")), "程序的密钥": first(c.chat(keys["red"].Key, "red-svc"))} {
			if code != http.StatusTooManyRequests {
				t.Errorf("%s 也应当停：%d", name, code)
			}
		}
		if code, b := pam.play("blue-svc"); code != http.StatusOK {
			t.Errorf("别的项目不受影响：%d %s", code, b)
		}
		c.reelect()
		// 网关重新连上以后，才把最后几个请求报上来。
		eventually(t, 15*time.Second, "最后几个请求也记上", func() bool { p := project(); return p.QuotaUsed != nil && p.QuotaUsed.Requests >= limit })
		if p := project(); p.QuotaUsed.ResetsAt.Before(time.Now()) {
			t.Errorf("%+v", p.QuotaUsed)
		}
		time.Sleep(1500 * time.Millisecond)
		if again := near("project/red"); len(again) != len(before)+1 {
			t.Errorf("同一个月只报一次，重新当选以后也一样：%v", again)
		}
	})

	t.Run("密钥换了项目，历史还在原来的项目里", func(t *testing.T) {
		rows := func(project string) (n int64) {
			var us []api.UsageRow
			a.ok("GET", "/usage?step=day&project="+project+"&key="+keys["red"].ApiKey.Id, nil, &us)
			for _, u := range us {
				n += u.Requests - u.Errors
			}
			return n
		}
		was := rows("red")
		if was == 0 {
			t.Fatal("没有历史")
		}
		a.ok("POST", "/projects/blue/move", api.ProjectMove{ApiKeys: []string{keys["red"].ApiKey.Id}}, nil)
		eventually(t, 5*time.Second, "在新项目里能用", func() bool { code, _ := c.chat(keys["red"].Key, "blue-svc"); return code == 200 })
		eventually(t, 10*time.Second, "新的用量算在新项目", func() bool { return rows("blue") == 1 })
		if n := rows("red"); n != was {
			t.Errorf("%d → %d", was, n)
		}
	})
}

func first[A, B any](a A, _ B) A { return a }

// 一个请求算在它开始的那一天；换了时区，已用量按新的重新算，和一开始就用那个时区一样。
func TestQuotaZone(t *testing.T) { // 2-L3
	t.Parallel()
	c := newCluster(t, nil)
	day, month := c.limited("day", api.Quota{Period: api.QuotaDay, Tokens: 1 << 40, Requests: 1 << 40, Images: 1 << 40}), c.limited("month", api.Quota{Period: api.QuotaMonth, Tokens: 1 << 40, Requests: 1 << 40, Images: 1 << 40})
	now := time.Now()
	b := &pb.UsageBatch{BatchId: "zone"}
	for _, id := range []string{day.ApiKey.Id, month.ApiKey.Id} {
		for h := range 24 * 29 {
			b.Records = append(b.Records, &pb.RequestRecord{UnixMs: now.Add(-time.Duration(h) * time.Hour).UnixMilli(), KeyId: id, Service: "svc", Project: "default", Status: []int32{200, 200, 499, 503}[h%4], InputTokens: 3, OutputTokens: 4, Images: 1, LatencyMs: 1})
		}
	}
	want := func(zone, id string, monthly bool) (u api.QuotaUsed) {
		today := time.Now().In(wire.Zone(zone)).Format(time.DateOnly)
		for _, r := range b.Records {
			if r.KeyId == id && r.Status != 503 && wire.SamePeriod(time.UnixMilli(r.UnixMs).In(wire.Zone(zone)).Format(time.DateOnly), today, monthly) {
				u.Tokens, u.Requests, u.Images = u.Tokens+7, u.Requests+1, u.Images+1
			}
		}
		return u
	}
	check := func(zone string) {
		t.Helper()
		for id, monthly := range map[string]bool{day.ApiKey.Id: false, month.ApiKey.Id: true} {
			got, x := c.usedBy(id), want(zone, id, monthly)
			next := wire.NextPeriod(time.Now().In(wire.Zone(zone)), monthly)
			if got.Tokens != x.Tokens || got.Requests != x.Requests || got.Images != x.Images || !got.ResetsAt.Equal(next) {
				t.Errorf("%s 按月 %v：得到 %+v，应为 %+v，%s 重新开始", zone, monthly, got, x, next)
			}
		}
	}
	for range 2 { // 同一批重复上报只算一次
		in := &pb.UsageBatch{BatchId: b.BatchId}
		for _, r := range b.Records {
			x, _ := json.Marshal(r)
			y := &pb.RequestRecord{}
			_ = json.Unmarshal(x, y)
			in.Records = append(in.Records, y)
		}
		if _, err := c.s.saveUsage(t.Context(), "gw", in); err != nil {
			t.Fatal(err)
		}
		check("")
	}
	set := func(zone string) (int, []byte) {
		var g api.GlobalSettings
		c.admin.ok("GET", "/settings", nil, &g)
		g.TimeZone = zone
		return c.admin.do("PUT", "/settings", g)
	}
	for _, zone := range []string{"Pacific/Kiritimati", "America/Los_Angeles", "UTC", wire.DefaultZone} {
		if code, b := set(zone); code != http.StatusOK {
			t.Fatalf("%s：%d %s", zone, code, b)
		}
		check(zone)
	}
	for _, zone := range []string{"Mars/Base", "Local", "上海"} {
		if code, b := set(zone); code != http.StatusBadRequest || !strings.Contains(string(b), "Asia/Shanghai") {
			t.Errorf("%s：%d %s", zone, code, b)
		}
	}
	var g api.GlobalSettings
	if c.admin.ok("GET", "/settings", nil, &g); g.TimeZone != "" {
		t.Errorf("和默认的一样就不存：%q", g.TimeZone)
	}
}

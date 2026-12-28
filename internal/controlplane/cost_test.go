// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// 成本按请求当时的单价存，改价不影响历史；能按成本设额度；没填单价时处处没有。
func TestCosts(t *testing.T) { // 2-L5
	t.Parallel()
	c, uma, pam, keys := team(t)
	a := c.admin
	one := func(query string) (r api.UsageRow) {
		t.Helper()
		rows, _ := a.usage("groupBy=service&step=total&project=red" + query)
		if len(rows) == 1 {
			r = rows[0]
		}
		return r
	}
	sent := int64(0)
	chat := func(key string) {
		t.Helper()
		if code, b := c.chat(key, "red-svc"); code != http.StatusOK {
			t.Fatal(code, b)
		}
		sent++
		eventually(t, 10*time.Second, "记下用量", func() bool { return one("").Requests == sent })
	}
	price := func(p *api.ServicePrice) {
		t.Helper()
		var s api.Service
		a.ok("GET", "/services/red-svc", nil, &s)
		s.Spec.Price = p
		a.ok("PUT", "/services/red-svc", api.ServiceInput{Name: s.Name, Version: s.Version, Spec: s.Spec}, &s)
		if (p == nil) != (s.Spec.Price == nil) || p != nil && s.Spec.Price.Output != p.Output {
			t.Errorf("存下的单价：%+v", s.Spec.Price)
		}
		time.Sleep(time.Second) // 等网关收到新的快照
	}
	csv := func() string {
		_, b := a.do("GET", "/usage?format=csv&step=total&project=red", nil)
		return string(b)
	}
	same := func(name string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-9 {
			t.Errorf("%s：%v，应为 %v", name, got, want)
		}
	}

	var k api.ApiKeyCreated
	pam.ok("POST", "/api-keys", api.ApiKeyInput{Name: "app", Project: "red", EndUsers: api.EndUsersPlain}, &k)
	eventually(t, 5*time.Second, "网关认得密钥", func() bool { return listModels(t, c.gw, k.Key) == 200 })
	chat(k.Key)
	first := one("")
	if first.Cost != 0 || strings.Contains(csv(), "成本") {
		t.Errorf("没填单价时没有成本：%+v", first)
	}
	in, out := float64(first.InputTokens), float64(first.OutputTokens)
	if in == 0 || out == 0 {
		t.Fatalf("%+v", first)
	}

	price(&api.ServicePrice{Input: 1000, Output: 3000})
	chat(k.Key)
	old := in*0.001 + out*0.003
	same("填了单价以后", one("").Cost, old)
	price(&api.ServicePrice{Input: 1, Output: 1}) // 降价，以前的不变
	same("改价以后", one("").Cost, old)
	chat(k.Key)
	total := old + (in+out)*0.000001
	same("新的按新单价", one("").Cost, total)
	price(nil)
	chat(k.Key)
	same("去掉单价以后不再加", one("").Cost, total)
	ends, _ := a.usage("groupBy=endUser&step=total&key=" + k.ApiKey.Id)
	if len(ends) != 1 {
		t.Fatalf("%+v", ends)
	}
	same("按最终用户看也一样", ends[0].Cost, total)
	if !strings.Contains(csv(), "成本（元）") {
		t.Errorf("%s", csv())
	}

	t.Run("货币只是一个标签", func(t *testing.T) {
		set := func(v string) (int, string) {
			var g api.GlobalSettings
			a.ok("GET", "/settings", nil, &g)
			g.Currency = v
			code, b := a.do("PUT", "/settings", g)
			return code, string(b)
		}
		if code, b := set("一二三四五六七八九"); code != http.StatusBadRequest {
			t.Error(code, b)
		}
		if code, b := set(" USD "); code != http.StatusOK || !strings.Contains(csv(), "成本（USD）") {
			t.Error(code, b, csv())
		}
		var g api.GlobalSettings
		if uma.ok("GET", "/settings", nil, &g); g.Currency != "USD" {
			t.Errorf("使用者也要知道是什么货币：%+v", g)
		}
		same("不换算", one("").Cost, total)
	})
	t.Run("单价写错", func(*testing.T) {
		for _, p := range []api.ServicePrice{{Input: -1}, {Output: 1e6}, {CachedInput: ptr(-0.1)}} {
			a.fails(http.StatusBadRequest, "PUT", "/services/red-svc", api.ServiceInput{Name: "red-svc", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "red-dep", Weight: 1}}, Price: &p}})
		}
		for _, q := range []api.Quota{{Period: api.QuotaDay, Cost: -1}, {Cost: 5}, {Period: api.QuotaDay, Cost: 1e-9}, {Period: api.QuotaDay, Cost: 1e12}} {
			a.fails(http.StatusBadRequest, "PUT", "/projects/red/person-quota", q)
		}
	})
	t.Run("用 YAML 写", func(t *testing.T) {
		doc := "kind: Service\nname: red-svc\nproject: red\ntargets: [{deployment: red-dep, weight: 100}]\nprice: {input: 1000, cachedInput: 100, output: 3000}\n"
		var r api.ApplyResult
		if a.ok("POST", "/apply", api.ApplyInput{Yaml: doc}, &r); len(r.Items) != 1 || r.Items[0].Action != "update" {
			t.Fatalf("%+v", r)
		}
		if a.ok("POST", "/apply", api.ApplyInput{Yaml: doc}, &r); r.Items[0].Action != "unchanged" {
			t.Errorf("%+v", r)
		}
		var s api.Service
		if uma.ok("GET", "/services/red-svc", nil, &s); s.Spec.Price == nil || *s.Spec.Price.CachedInput != 100 || len(s.Spec.Targets) != 0 {
			t.Errorf("使用者看得到单价，看不到部署：%+v", s.Spec)
		}
		time.Sleep(time.Second)
	})
	t.Run("按成本设额度", func(t *testing.T) {
		each := in*0.001 + out*0.003
		limit := math.Ceil((total+each*4)*100) / 100 // 以前花的也算，还够再发四五个
		var p api.Project
		a.ok("GET", "/projects/red", nil, &p)
		same("设额度之前花的已经记在账上", c.costOf("project/red"), total)
		a.ok("PUT", "/projects/red", api.ProjectInput{Name: "red", Version: p.Version, DeviceQuota: 4, Quota: api.Quota{Period: api.QuotaMonth, Cost: limit}}, &p)
		if p.QuotaUsed == nil {
			t.Fatal("应当有已用量")
		}
		same("项目的已用量", p.QuotaUsed.Cost, total)
		a.ok("POST", "/services", api.ServiceInput{Name: "free", Project: "red", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "red-dep", Weight: 100}}}}, nil)
		eventually(t, 5*time.Second, "网关知道新的服务", func() bool { code, _ := c.chat(k.Key, "free"); return code == 200 })
		n, body := 0, ""
		for ; n < 50; n++ {
			code, b := uma.play("red-svc")
			if code != http.StatusOK {
				body = b
				break
			}
			time.Sleep(300 * time.Millisecond)
		}
		if n < 4 || n > 8 || !strings.Contains(body, fmt.Sprintf("项目 red 这个月的成本额度 %v USD 已用完", limit)) {
			t.Errorf("放行了 %d 个：%s", n, body)
		}
		if code, b := c.chat(k.Key, "free"); code != http.StatusOK {
			t.Errorf("没填单价的服务不受影响：%d %s", code, b)
		}
		if code, b := c.chat(keys["blue"].Key, "blue-svc"); code != http.StatusOK {
			t.Errorf("别的项目不受影响：%d %s", code, b)
		}
		var es []api.Event
		eventually(t, 5*time.Second, "有事件", func() bool {
			a.ok("GET", "/events?object=project/red", nil, &es)
			for _, e := range es {
				if e.Reason == "QuotaNearLimit" && strings.Contains(e.Message, "成本额度") && strings.Contains(e.Message, "USD") {
					return true
				}
			}
			return false
		})
		var mine []api.MyQuota
		eventually(t, 5*time.Second, "使用者看得到自己这边的成本额度", func() bool {
			uma.ok("GET", "/me/usage", nil, &mine)
			return len(mine) == 1 && mine[0].Quota.Cost == limit && mine[0].Used.Cost >= limit
		})
		// 换时区要从用量表重新算，成本也一样。
		was := c.costOf("project/red")
		var g api.GlobalSettings
		a.ok("GET", "/settings", nil, &g)
		g.TimeZone = "UTC"
		a.ok("PUT", "/settings", g, nil)
		same("重新算以后", c.costOf("project/red"), was)
	})
}

// costOf 是账本上一个对象这个月的成本。
func (c *cluster) costOf(subject string) (v float64) {
	c.t.Helper()
	if err := c.s.db.QueryRow(c.t.Context(), `SELECT coalesce(sum(cost), 0)/1e9 FROM quota_usage WHERE subject=$1 AND period='month'`, subject).Scan(&v); err != nil {
		c.t.Fatal(err)
	}
	return v
}

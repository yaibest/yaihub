// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

func (x *client) myKey(in api.MyApiKeyInput) (k api.ApiKeyCreated) {
	x.t.Helper()
	x.ok("POST", "/me/api-keys", in, &k)
	return k
}

func (x *client) myKeys() (ks []api.ApiKey) {
	x.t.Helper()
	x.ok("GET", "/me/api-keys", nil, &ks)
	return ks
}

func (c *cluster) exec(sql string, args ...any) {
	c.t.Helper()
	if _, err := c.s.db.Exec(c.t.Context(), sql, args...); err != nil {
		c.t.Fatal(err)
	}
}

func TestMyKeys(t *testing.T) { // 2-L2
	t.Parallel()
	c, uma, pam, _ := team(t)
	a := c.admin
	day := 24 * time.Hour
	near := func(at *time.Time, days int) bool {
		return at != nil && time.Until(*at).Round(day) == time.Duration(days)*day
	}

	var first api.ApiKeyCreated
	t.Run("自己建，马上能用，用量算在自己头上", func(t *testing.T) {
		first = uma.myKey(api.MyApiKeyInput{Name: "笔记本"})
		if k := first.ApiKey; k.Person != "uma" || k.Owner != "uma" || k.Project != "red" || !near(k.ExpiresAt, 90) || k.Paused != "" {
			t.Fatalf("%+v", k)
		}
		eventually(t, 5*time.Second, "网关认得新密钥", func() bool { code, _ := c.chat(first.Key, "red-svc"); return code == 200 })
		if code, b := c.chat(first.Key, "blue-svc"); code != 404 {
			t.Errorf("不能用别的项目的服务：%d %s", code, b)
		}
		var rows []api.UsageRow
		eventually(t, 10*time.Second, "用量", func() bool { uma.ok("GET", "/usage?step=day", nil, &rows); return len(rows) == 1 })
		if x := rows[0]; x.User != "uma" || x.KeyName != "笔记本" || x.Service != "red-svc" {
			t.Errorf("%+v", x)
		}
		if a.ok("GET", "/usage?step=day&user=uma", nil, &rows); len(rows) != 1 {
			t.Errorf("按使用人筛：%+v", rows)
		}
		if a.ok("GET", "/usage?step=day&user=pam", nil, &rows); len(rows) != 0 {
			t.Errorf("按使用人筛：%+v", rows)
		}
		var reqs api.RequestList
		eventually(t, 10*time.Second, "请求记录", func() bool { uma.ok("GET", "/requests", nil, &reqs); return reqs.Total == 1 })
		if x := reqs.Items[0]; x.User != "uma" || x.Status != 404 {
			t.Errorf("%+v", x)
		}
	})

	t.Run("不对的说清楚", func(t *testing.T) {
		for want, in := range map[string]api.MyApiKeyInput{
			"请填写密钥名称":           {Name: " "},
			"1–365 天":           {Name: "x", Days: 366},
			"1–365 天之":          {Name: "x", Days: -1},
			"不在项目 blue 里":       {Name: "x", Project: "blue"},
			`服务 \"blue-svc\"`:   {Name: "x", Services: []string{"blue-svc"}},
			`服务 \"no\" 不存在`:     {Name: "x", Services: []string{"no"}},
			`服务 \"blue-svc\" 不`: {Name: "x", Project: "red", Services: []string{"red-svc", "blue-svc"}},
		} {
			if code, b := uma.do("POST", "/me/api-keys", in); code < 400 || code >= 500 || !strings.Contains(string(b), want) {
				t.Errorf("应当说明“%s”，得到 %d %s", want, code, b)
			}
		}
		if b := pam.fails(http.StatusBadRequest, "POST", "/me/api-keys", api.MyApiKeyInput{Name: "x", Project: "red", Services: []string{"blue-svc"}}); !strings.Contains(b, "只能用本项目的服务") {
			t.Error(b)
		}
	})

	t.Run("每个项目最多五把", func(t *testing.T) {
		var wg sync.WaitGroup
		codes := make([]int, 12)
		for i := range codes {
			wg.Go(func() {
				codes[i], _ = uma.do("POST", "/me/api-keys", api.MyApiKeyInput{Name: fmt.Sprint("k", i), Days: 1, Services: []string{"red-svc"}})
			})
		}
		wg.Wait()
		ks := uma.myKeys()
		if len(ks) != 5 || slices.Contains(codes, 500) {
			t.Fatalf("同时建 12 把，应当只留 5 把，得到 %d：%v", len(ks), codes)
		}
		// 过期的不占名额；续期时又要占。
		old := ks[0]
		c.exec(`UPDATE api_keys SET expires_at=now()-interval '1 day' WHERE id=$1`, old.Id)
		uma.myKey(api.MyApiKeyInput{Name: "补上"})
		uma.fails(http.StatusConflict, "POST", "/me/api-keys/"+old.Id+"/renew", api.ApiKeyRenew{})
		uma.ok("DELETE", "/me/api-keys/"+ks[1].Id, nil, nil)
		var k api.ApiKey
		if uma.ok("POST", "/me/api-keys/"+old.Id+"/renew", api.ApiKeyRenew{Days: 30}, &k); !near(k.ExpiresAt, 30) || k.Prefix != old.Prefix {
			t.Errorf("%+v", k)
		}
		uma.fails(http.StatusBadRequest, "POST", "/me/api-keys/"+old.Id+"/renew", api.ApiKeyRenew{Days: 400})
		for _, k := range uma.myKeys() {
			if k.Id != first.ApiKey.Id {
				uma.ok("DELETE", "/me/api-keys/"+k.Id, nil, nil)
			}
		}
	})

	t.Run("只碰得到自己的", func(t *testing.T) {
		mine := pam.myKey(api.MyApiKeyInput{Name: "pam 的", Project: "red"})
		for _, id := range []string{mine.ApiKey.Id, "none"} {
			uma.fails(http.StatusNotFound, "DELETE", "/me/api-keys/"+id, nil)
			uma.fails(http.StatusNotFound, "POST", "/me/api-keys/"+id+"/renew", api.ApiKeyRenew{})
		}
		if ks := uma.myKeys(); len(ks) != 1 || ks[0].Id != first.ApiKey.Id {
			t.Errorf("%+v", ks)
		}
		a.fails(http.StatusNotFound, "DELETE", "/me/api-keys/"+mine.ApiKey.Id, nil)
		var ks []api.ApiKey
		if uma.ok("GET", "/api-keys", nil, &ks); len(ks) != 0 {
			t.Errorf("使用者看不到项目的密钥：%+v", ks)
		}
		pam.ok("DELETE", "/me/api-keys/"+mine.ApiKey.Id, nil, nil)
		pam.fails(http.StatusNotFound, "POST", "/me/api-keys/"+mine.ApiKey.Id+"/renew", api.ApiKeyRenew{})
	})

	t.Run("项目管理员能收紧，不能变成别的", func(t *testing.T) {
		var ks []api.ApiKey
		pam.ok("GET", "/api-keys", nil, &ks)
		k := ks[slices.IndexFunc(ks, func(k api.ApiKey) bool { return k.Id == first.ApiKey.Id })]
		in := api.ApiKeyInput{Name: k.Name, Owner: k.Owner, Version: k.Version, ExpiresAt: k.ExpiresAt, Rpm: 1000, Services: []string{"red-svc"}, Priority: api.PriorityLow}
		uma.fails(http.StatusForbidden, "PUT", "/api-keys/"+k.Id, in) // 请求优先级本人改不了
		pam.ok("PUT", "/api-keys/"+k.Id, in, &k)
		if k.Person != "uma" || k.Rpm != 1000 || k.Priority != api.PriorityLow {
			t.Errorf("%+v", k)
		}
		in.Version = k.Version
		for what, edit := range map[string]func(*api.ApiKeyInput){
			"换归属人":   func(in *api.ApiKeyInput) { in.Owner = "pam" },
			"变成长期的":  func(in *api.ApiKeyInput) { in.ExpiresAt = nil },
			"超过一年":   func(in *api.ApiKeyInput) { in.ExpiresAt = timePtr(time.Now().Add(400 * day)) },
			"跨项目的服务": func(in *api.ApiKeyInput) { in.Services = []string{"blue-svc"} },
		} {
			bad := in
			edit(&bad)
			if code, b := a.do("PUT", "/api-keys/"+k.Id, bad); code != 400 {
				t.Errorf("%s：%d %s", what, code, b)
			}
		}
		if b := a.fails(http.StatusBadRequest, "POST", "/projects/blue/move", api.ProjectMove{ApiKeys: []string{k.Id}}); !strings.Contains(b, "不能换项目") {
			t.Error(b)
		}
	})

	t.Run("关掉自助", func(t *testing.T) {
		uma.fails(http.StatusForbidden, "PUT", "/projects/red/self-service", api.SelfService{})
		pam.fails(http.StatusForbidden, "PUT", "/projects/blue/self-service", api.SelfService{})
		var p api.Project
		if pam.ok("PUT", "/projects/red/self-service", api.SelfService{}, &p); p.SelfService {
			t.Errorf("%+v", p)
		}
		if b := uma.fails(http.StatusForbidden, "POST", "/me/api-keys", api.MyApiKeyInput{Name: "x"}); !strings.Contains(b, "找项目管理员") {
			t.Error(b)
		}
		a.fails(http.StatusForbidden, "POST", "/me/api-keys", api.MyApiKeyInput{Name: "x", Project: "red"})
		uma.ok("POST", "/me/api-keys/"+first.ApiKey.Id+"/renew", api.ApiKeyRenew{}, nil)
		if code, b := c.chat(first.Key, "red-svc"); code != 200 {
			t.Errorf("已有的不受影响：%d %s", code, b)
		}
		if uma.ok("GET", "/projects/red", nil, &p); p.SelfService {
			t.Errorf("使用者要看得到能不能自己建：%+v", p)
		}
		pam.ok("PUT", "/projects/red/self-service", api.SelfService{Keys: true}, nil)
		uma.ok("DELETE", "/me/api-keys/"+uma.myKey(api.MyApiKeyInput{Name: "又能建了"}).ApiKey.Id, nil, nil)
	})

	t.Run("服务账号没有个人密钥", func(*testing.T) {
		a.ok("POST", "/service-accounts", api.ServiceAccountInput{Name: "ci", Role: api.RoleOperator, Projects: []string{"red"}}, nil)
		p := c.program("ci")
		p.fails(http.StatusForbidden, "GET", "/me/api-keys", nil)
		p.fails(http.StatusForbidden, "POST", "/me/api-keys", api.MyApiKeyInput{Name: "x"})
	})

	t.Run("明文只给一次", func(*testing.T) { c.noLeaks(first.Key) })
}

func TestPersonalKeysFollowPeople(t *testing.T) { // 2-L2
	t.Parallel()
	// 调和一分钟才自己跑一次：每种改动都要自己叫醒它，不然密钥要等到下一轮才停。
	c, uma, pam, keys := team(t, func(x *Config) { x.Tick = time.Minute })
	a := c.admin
	second := c.gatewayAt("gw-2", c.addr)
	mine := uma.myKey(api.MyApiKeyInput{Name: "笔记本"})
	// 应用密钥写着同一个人的名字，也不跟着他走。
	app := c.key(api.ApiKeyInput{Name: "线上应用", Project: "red", Owner: "uma"})
	gws := map[string]string{"gw-1": strings.TrimPrefix(c.gw, "http://"), "gw-2": second}
	code := func(gw, key string) int { n, _ := ask(gw, key, "red-svc"); return n }
	both := func(what string, want int) {
		t.Helper()
		start := time.Now()
		for gw, at := range gws {
			eventually(t, 5*time.Second, what+"，"+gw, func() bool { return code(at, mine.Key) == want })
			if n := code(at, app); n != 200 {
				t.Errorf("%s 之后，应用密钥在 %s 上得到 %d", what, gw, n)
			}
		}
		t.Logf("%s：两个网关 %d ms 内都变成 %d", what, time.Since(start).Milliseconds(), want)
	}
	why := func(want string) {
		t.Helper()
		if n, b := c.chat(mine.Key, "red-svc"); n != 401 || !strings.Contains(b, "paused_api_key") || !strings.Contains(b, want) {
			t.Errorf("要告诉调用方为什么：%d %s", n, b)
		}
		var ks []api.ApiKey
		a.ok("GET", "/api-keys", nil, &ks)
		for _, k := range ks {
			if paused := k.Id == mine.ApiKey.Id; paused != strings.Contains(k.Paused, want) {
				t.Errorf("%s 的暂停原因：%q", k.Name, k.Paused)
			}
		}
	}
	for _, at := range gws {
		eventually(t, 5*time.Second, "应用密钥可用", func() bool { return code(at, app) == 200 })
	}
	both("建好", 200)

	user := api.UserInput{Name: "uma", Role: api.RoleUser}
	user.Disabled = true
	a.ok("PUT", "/users/uma", user, nil)
	both("停用用户", 401)
	why("账号已停用")
	user.Disabled = false
	a.ok("PUT", "/users/uma", user, nil)
	both("恢复用户", 200)

	pam.ok("PUT", "/projects/red/members/uma", api.ProjectMemberInput{Disabled: true}, nil)
	both("在项目里停用", 401)
	why("不在项目 red 里")
	pam.ok("PUT", "/projects/red/members/uma", api.ProjectMemberInput{}, nil)
	both("在项目里恢复", 200)

	pam.ok("DELETE", "/projects/red/members/uma", nil, nil)
	both("移出项目", 401)
	pam.ok("PUT", "/projects/red/members/uma", api.ProjectMemberInput{}, nil)
	both("加回项目", 200)

	// 太久没登录：过了 30 天就暂停，天数能改；登录一次马上恢复。
	c.exec(`UPDATE users SET last_login_at=now()-interval '31 days' WHERE name='uma'`)
	c.s.wake()
	both("31 天没登录", 401)
	why("登录一次控制台")
	var us []api.User
	a.ok("GET", "/users", nil, &us)
	for _, u := range us {
		if (u.Name == "uma") != strings.Contains(u.Paused, "30 天没有登录") {
			t.Errorf("%s：%q", u.Name, u.Paused)
		}
	}
	c.settings(func(g *api.GlobalSettings) { g.Identity.IdleDays = 60 })
	both("改成 60 天", 200)
	c.settings(func(g *api.GlobalSettings) { g.Identity.IdleDays = 0 })
	both("改回默认", 401)
	c.login("uma", testPassword)
	both("登录一次", 200)

	// 还没升级的网关不认得“暂停”，要让它当成过期的。
	c.exec(`UPDATE users SET disabled=true WHERE name='uma'`)
	w, err := c.s.loadWorld(t.Context(), c.s.db)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := c.s.buildSnapshot(t.Context(), w)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range snap.Keys {
		if k.Id == mine.ApiKey.Id && (k.Paused == "" || k.ExpiresUnix != 1) {
			t.Errorf("%+v", k)
		}
	}
	c.exec(`UPDATE users SET disabled=false WHERE name='uma'`)
	c.s.wake()
	both("恢复", 200)

	a.ok("DELETE", "/users/uma", nil, nil)
	both("删除用户", 401)
	if n, b := c.chat(mine.Key, "red-svc"); !strings.Contains(b, "已吊销") {
		t.Errorf("%d %s", n, b)
	}
	// 同名的新人不会继承它，用量还在。
	a.ok("POST", "/users", api.UserInput{Name: "uma", Role: api.RoleUser, Password: "initial-password", Projects: []string{"red"}}, nil)
	if ks := c.login("uma", "initial-password").myKeys(); len(ks) != 0 {
		t.Errorf("%+v", ks)
	}
	eventually(t, 10*time.Second, "用量保留", func() bool {
		var rows []api.UsageRow
		a.ok("GET", "/usage?step=day&key="+mine.ApiKey.Id, nil, &rows)
		return len(rows) == 1 && rows[0].KeyName == "笔记本" && rows[0].Requests > 5
	})
	if n, b := c.chat(keys["red"].Key, "red-svc"); n != 200 {
		t.Errorf("%d %s", n, b)
	}
}

func TestDirectoryCheck(t *testing.T) { // 2-L2
	t.Parallel()
	c, _, _, _ := team(t)
	a := c.admin
	d := newDirectory(t)
	c.trust(d.cert)
	people, red, blue := "ou=people,dc=example,dc=com", "cn=red,ou=groups,dc=example,dc=com", "cn=blue,ou=groups,dc=example,dc=com"
	dn := func(uid string) string { return "uid=" + uid + "," + people }
	set := func(uid string, change map[string][]string) { // 改条目的属性；空值是去掉
		d.mu.Lock()
		defer d.mu.Unlock()
		e := map[string][]string{"objectClass": {"person"}, "uid": {uid}, "memberOf": {red}, "entryUUID": {"uuid-" + uid}}
		for k, v := range change {
			if e[k] = v; v == nil {
				delete(e, k)
			}
		}
		d.entries[dn(uid)], d.pass[dn(uid)] = e, "password-"+uid
	}
	drop := func(uid string) { d.mu.Lock(); defer d.mu.Unlock(); delete(d.entries, dn(uid)) }
	use := func(change func(*api.LdapSettings)) {
		t.Helper()
		c.settings(func(g *api.GlobalSettings) {
			g.Identity = api.Identity{Ldap: api.LdapSettings{Enabled: true, Url: d.addr, BaseDn: people},
				GroupRules: []api.GroupRule{{Group: red, Role: api.RoleUser, Projects: []string{"red"}}, {Group: blue, Role: api.RoleUser, Projects: []string{"blue"}}}}
			if change != nil {
				change(&g.Identity.Ldap)
			}
		})
	}
	if b := a.fails(http.StatusBadRequest, "POST", "/auth/ldap/check", api.DirectoryCheckRun{}); !strings.Contains(b, "没有启用 LDAP") {
		t.Error(b)
	}
	use(nil)

	names := []string{"ad", "guid", "ipa", "mover", "openldap", "p1", "p2", "p3", "p4", "quitter", "renamed", "typo"}
	guid := string([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, '*'})
	in, keys := map[string]*client{}, map[string]string{}
	for _, n := range names {
		set(n, nil)
		if n == "guid" {
			set(n, map[string][]string{"entryUUID": nil, "objectGUID": {guid}})
		}
		in[n] = c.login(n, "password-"+n)
		keys[n] = in[n].myKey(api.MyApiKeyInput{Name: n + " 的"}).Key
	}
	app := c.key(api.ApiKeyInput{Name: "线上应用", Project: "red", Owner: "quitter"})
	works := func(key string) bool { n, _ := c.chat(key, "red-svc"); return n == 200 }
	expect := func(what string, off ...string) {
		t.Helper()
		for _, n := range names {
			eventually(t, 5*time.Second, fmt.Sprintf("%s 之后，%s 的密钥能不能用不对", what, n), func() bool { return works(keys[n]) != slices.Contains(off, n) })
		}
		if !works(app) {
			t.Errorf("%s 之后，应用密钥停了", what)
		}
	}
	check := func(confirm ...string) (v api.DirectoryCheck) {
		t.Helper()
		a.ok("POST", "/auth/ldap/check", api.DirectoryCheckRun{Confirm: confirm}, &v)
		var saved api.DirectoryCheck
		if a.ok("GET", "/auth/ldap/check", nil, &saved); saved.CheckedAt == nil || saved.Problem != v.Problem || len(saved.Held) != len(v.Held) {
			t.Errorf("存下来的和返回的不一样：%+v %+v", saved, v)
		}
		return v
	}
	events := func(reason string) (n int) {
		var es []api.Event
		a.ok("GET", "/events?limit=1000", nil, &es)
		for _, e := range es {
			if e.Reason == reason {
				n++
			}
		}
		return n
	}
	expect("登录")
	if v := check(); v.Checked != 12 || v.Changed != 0 || len(v.Held) != 0 || v.Problem != "" {
		t.Fatalf("什么都没变：%+v", v)
	}

	t.Run("停用和删除", func(t *testing.T) {
		set("ad", map[string][]string{"userAccountControl": {"514"}})
		set("ipa", map[string][]string{"nsAccountLock": {"TRUE"}})
		set("openldap", map[string][]string{"pwdAccountLockedTime": {"000001010000Z"}})
		set("typo", map[string][]string{"pwdAccountLockedTime": {"20261228080000Z"}, "userAccountControl": {"512"}, "nsAccountLock": {"FALSE"}}) // 输错密码，临时锁一会儿
		drop("quitter")
		if v := check(); v.Changed != 4 {
			t.Errorf("%+v", v)
		}
		expect("核对", "ad", "ipa", "openldap", "quitter")
		if n, b := c.chat(keys["ad"], "red-svc"); n != 401 || !strings.Contains(b, "ad 的企业账号查不到，或者已停用") {
			t.Errorf("%d %s", n, b)
		}
		in["quitter"].fails(http.StatusUnauthorized, "GET", "/me", nil) // 已有的登录也断开
		in["typo"].ok("GET", "/me", nil, nil)
		var us []api.User
		a.ok("GET", "/users", nil, &us)
		for _, u := range us {
			if want := map[string]string{"ad": "已停用", "ipa": "已停用", "openldap": "已停用", "quitter": "查不到这个人"}[u.Name]; (want == "") != (u.Paused == "") || !strings.Contains(u.Paused, want) {
				t.Errorf("%s：%q", u.Name, u.Paused)
			}
		}
		anon := &client{t: t, base: a.base, http: a.http}
		if b := anon.fails(http.StatusForbidden, "POST", "/login", map[string]string{"username": "ad", "password": "password-ad"}); !strings.Contains(b, "已停用") {
			t.Errorf("只做标记、不拒绝绑定的服务器：%s", b)
		}
		if v := check(); v.Changed != 0 {
			t.Errorf("没有新的变化：%+v", v)
		}
		if n := events("DirectoryUserChanged"); n != 4 {
			t.Errorf("事件 %d 条", n)
		}
		for _, n := range []string{"ad", "ipa", "openldap", "quitter"} {
			set(n, nil)
		}
		if v := check(); v.Changed != 4 {
			t.Errorf("%+v", v)
		}
		expect("恢复")
	})

	t.Run("改名、同名的另一个人", func(t *testing.T) {
		drop("renamed")
		drop("guid")
		d.mu.Lock()
		d.entries[dn("newname")] = map[string][]string{"objectClass": {"person"}, "uid": {"newname"}, "memberOf": {red}, "entryUUID": {"uuid-renamed"}}
		d.entries[dn("newguid")] = map[string][]string{"objectClass": {"person"}, "uid": {"newguid"}, "memberOf": {red}, "objectGUID": {guid}}
		d.mu.Unlock()
		set("p4", map[string][]string{"entryUUID": {"uuid-another"}})
		if v := check(); v.Changed != 1 {
			t.Errorf("%+v", v)
		}
		expect("核对", "p4")
		set("p4", nil)
		check()
		expect("恢复")
	})

	t.Run("换了用户组", func(t *testing.T) {
		a.ok("PUT", "/users/p1", api.UserInput{Name: "p1", Role: api.RoleUser, Projects: []string{"red"}}, nil) // 用户组之外，管理员又另外加了他
		for _, n := range []string{"mover", "p1"} {
			set(n, map[string][]string{"memberOf": {blue}})
		}
		set("p2", map[string][]string{"memberOf": nil})
		if v := check(); v.Changed != 3 {
			t.Errorf("%+v", v)
		}
		expect("核对", "mover", "p2")
		var me api.User
		if in["mover"].ok("GET", "/me", nil, &me); !slices.Equal(me.Projects, []string{"blue"}) {
			t.Errorf("%+v", me)
		}
		in["p2"].fails(http.StatusUnauthorized, "GET", "/me", nil)
		if n := events("DirectoryUserChanged"); n != 4+1+2 { // 停用四个、同名的一个，加上 mover 和 p2；p1 的密钥没停
			t.Errorf("事件 %d 条", n)
		}
		for _, n := range []string{"mover", "p1", "p2"} {
			set(n, nil)
		}
		check()
		expect("恢复")
	})

	t.Run("一下子少了很多人", func(t *testing.T) {
		before := events("DirectoryUserChanged")
		use(func(l *api.LdapSettings) { l.BaseDn = "ou=typo,dc=example,dc=com" })
		v := check()
		if v.Changed != 0 || len(v.Held) != 12 || events("DirectoryCheckHeld") != 1 {
			t.Errorf("%+v", v)
		}
		expect("先不动")
		var o api.Overview
		held := func(x api.Attention) bool { return x.Object == "directory" }
		if a.ok("GET", "/overview", nil, &o); !slices.ContainsFunc(o.Attention, held) {
			t.Errorf("首页没有提醒：%+v", o.Attention)
		}
		a.ok("POST", "/users", api.UserInput{Name: "vic", Role: api.RoleViewer, Password: "initial-password"}, nil)
		vic := c.login("vic", "initial-password")
		if vic.ok("GET", "/overview", nil, &o); slices.ContainsFunc(o.Attention, held) {
			t.Error("名单只有管理员能看")
		}
		var es []api.Event
		vic.ok("GET", "/events?limit=1000", nil, &es)
		for _, e := range es {
			if strings.HasPrefix(e.Object, "user/") || e.Object == "directory" {
				t.Errorf("只有管理员能看：%+v", e)
			}
		}
		if v = check("p1", "p2", "p3"); v.Changed != 0 || len(v.Held) != 12 {
			t.Errorf("只确认了三个：%+v", v)
		}
		var all []string
		for _, h := range v.Held {
			all = append(all, h.User)
		}
		if v = check(all...); v.Changed != 12 || len(v.Held) != 0 {
			t.Errorf("%+v", v)
		}
		expect("确认", names...)
		use(nil)
		if v = check(); v.Changed != 12 {
			t.Errorf("%+v", v)
		}
		expect("改回来")
		if n := events("DirectoryUserChanged") - before; n != 12 {
			t.Errorf("事件 %d 条", n)
		}
	})

	t.Run("连不上时保持原样", func(t *testing.T) {
		drop("quitter")
		use(func(l *api.LdapSettings) { l.Url = "ldaps://127.0.0.1:1" })
		for range 2 {
			if v := check(); v.Problem == "" || v.Changed != 0 {
				t.Errorf("%+v", v)
			}
		}
		expect("连不上")
		if n := events("DirectoryCheckFailed"); n != 1 {
			t.Errorf("一直连不上时只记一次，得到 %d", n)
		}
		use(nil)
		if v := check(); v.Problem != "" || v.Changed != 1 {
			t.Errorf("%+v", v)
		}
		expect("连上了", "quitter")
	})

	t.Run("多久核对一遍", func(t *testing.T) {
		now := time.Now()
		ago := func(d time.Duration) *time.Time { return timePtr(now.Add(-d)) }
		for want, vs := range map[bool][]api.DirectoryCheck{
			true:  {{}, {CheckedAt: ago(12 * time.Hour)}, {CheckedAt: ago(time.Hour), Problem: "连不上"}},
			false: {{CheckedAt: ago(11 * time.Hour)}, {CheckedAt: ago(59 * time.Minute), Problem: "连不上"}},
		} {
			for _, v := range vs {
				if directoryDue(&v, now) != want {
					t.Errorf("%+v 应当是 %v", v, want)
				}
			}
		}
	})
}

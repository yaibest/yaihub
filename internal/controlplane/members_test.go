// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/simnode"
)

// team 是两个项目，各有一个部署、服务和密钥；uma 是 red 的使用者，pam 是使用者兼 red 的项目管理员、也在 blue 里。
func team(t *testing.T, edit ...func(*Config)) (c *cluster, uma, pam *client, keys map[string]api.ApiKeyCreated) {
	c = newCluster(t, func(x *Config) {
		x.Recheck = 100 * time.Millisecond
		for _, f := range edit {
			f(x)
		}
	})
	c.fakeEngine()
	c.startGateway()
	a := c.admin
	c.node(simnode.Config{Name: "gpu-01", Devices: 8, Engines: true})
	keys = map[string]api.ApiKeyCreated{}
	for _, p := range []string{"red", "blue"} {
		a.ok("POST", "/projects", api.ProjectInput{Name: p, Description: p + " 的说明", DeviceQuota: 4}, nil)
		a.ok("POST", "/deployments", api.DeploymentInput{Name: p + "-dep", Project: p, Replicas: ptr(1), Spec: localSpec()}, nil)
		a.ok("POST", "/services", api.ServiceInput{Name: p + "-svc", Project: p, Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: p + "-dep", Weight: 100}}}}, nil)
		var k api.ApiKeyCreated
		a.ok("POST", "/api-keys", api.ApiKeyInput{Name: p + "-key", Project: p}, &k)
		keys[p] = k
	}
	for _, p := range []string{"red", "blue"} {
		c.waitState(p+"-dep", api.DepRunning)
	}
	a.ok("POST", "/users", api.UserInput{Name: "uma", Role: api.RoleUser, Password: "initial-password", Projects: []string{"red"}}, nil)
	a.ok("POST", "/users", api.UserInput{Name: "pam", Role: api.RoleUser, Password: "initial-password", Projects: []string{"red", "blue"}}, nil)
	a.ok("PUT", "/projects/red/members/pam", api.ProjectMemberInput{Admin: true}, nil)
	return c, c.login("uma", "initial-password"), c.login("pam", "initial-password"), keys
}

func (x *client) play(model string) (int, string) {
	x.t.Helper()
	code, b := x.do("POST", "/playground/v1/chat/completions", map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": "hi"}}})
	return code, string(b)
}

func TestUserRole(t *testing.T) { // 2-L1
	t.Parallel()
	c, uma, pam, keys := team(t)
	a := c.admin
	if _, err := c.s.db.Exec(t.Context(), `INSERT INTO voices (id, name, project, consent, ref_text, services, content_type, size_bytes, uploaded_by, description) VALUES ('v1', 'Ming', 'red', '本人同意', '参考文字', '{red-svc}', 'audio/wav', 1, 'admin', '女声')`); err != nil {
		t.Fatal(err)
	}

	t.Run("看得到服务，看不到它由谁提供", func(t *testing.T) {
		var s api.Service
		if uma.ok("GET", "/services/red-svc", nil, &s); s.State != "available" || s.Project != "red" {
			t.Errorf("写调用代码要用的内容不全：%+v", s)
		}
		uma.fails(http.StatusNotFound, "GET", "/services/blue-svc", nil)
		var g api.GlobalSettings
		if uma.ok("GET", "/settings", nil, &g); g.GatewayAddress != c.s.cfg.GatewayPublicURL {
			t.Errorf("%+v", g)
		}
		for path, want := range map[string]string{"/services": "red-svc", "/services/red-svc": "red-svc", "/projects": "red 的说明", "/projects/red": "red 的说明", "/voices": "女声", "/settings": "version", "/api-keys": "[]", "/usage": "[]", "/requests": "items", "/me": "uma"} {
			_, b := uma.do("GET", path, nil)
			if !strings.Contains(string(b), want) {
				t.Errorf("GET %s 里没有 %s：%s", path, want, b)
			}
			for _, no := range []string{"-dep", "blue", "gpu-01", "pam", "red-key", keys["red"].ApiKey.Id, "本人同意", "参考文字", "admin\"", `"env":{"`, `"deviceQuota":4`} {
				if strings.Contains(string(b), no) {
					t.Errorf("GET %s 里不该有 %s：%s", path, no, b)
				}
			}
		}
		for _, path := range []string{"/nodes", "/deployments", "/deployments/red-dep", "/models", "/events", "/overview", "/secrets", "/voices/Ming", "/engines", "/pools", "/requests?deployment=red-dep"} {
			uma.fails(http.StatusForbidden, "GET", path, nil)
		}
	})

	t.Run("体验页算在本人头上", func(t *testing.T) {
		eventually(t, 5*time.Second, "网关可以调用", func() bool { code, _ := uma.play("red-svc"); return code == 200 })
		if code, b := uma.play("blue-svc"); code != 404 || !strings.Contains(b, "不在它所属的项目") {
			t.Errorf("%d %s", code, b)
		}
		if code, b := pam.play("red-svc"); code != 200 {
			t.Errorf("%d %s", code, b)
		}
		if code, b := c.chat(keys["red"].Key, "red-svc"); code != 200 {
			t.Fatal(code, b)
		}
		users := func(x *client, query string) (out []string) {
			var rows []api.UsageRow
			x.ok("GET", "/usage?step=day"+query, nil, &rows)
			for _, r := range rows {
				out = append(out, r.Service+"/"+r.KeyName+"/"+r.User)
			}
			slices.Sort(out)
			return out
		}
		all := []string{"red-svc/red-key/", "red-svc/控制台体验/pam", "red-svc/控制台体验/uma"}
		eventually(t, 10*time.Second, "用量到齐", func() bool { return slices.Equal(users(a, ""), all) })
		if got := users(uma, ""); !slices.Equal(got, []string{"red-svc/控制台体验/uma"}) {
			t.Errorf("使用者只看得到自己的：%v", got)
		}
		if got := users(pam, ""); !slices.Equal(got, all) {
			t.Errorf("项目管理员看得到项目的全部用量：%v", got)
		}
		if got := users(a, "&user=pam"); !slices.Equal(got, all[1:2]) {
			t.Errorf("按使用人筛选：%v", got)
		}
		if _, b := a.do("GET", "/usage?format=csv&user=pam", nil); !strings.Contains(string(b), "使用人") || !strings.Contains(string(b), ",控制台体验,pam,red-svc,") {
			t.Errorf("%s", b)
		}
		find := func(x *client, query string) (l api.RequestList) {
			x.ok("GET", "/requests?"+query, nil, &l)
			return l
		}
		eventually(t, 10*time.Second, "失败的请求查得到", func() bool { return find(a, "user=uma").Total > 0 })
		mine := find(uma, "").Items
		if i := slices.IndexFunc(mine, func(x api.RequestLog) bool { return x.Model == "blue-svc" }); i < 0 || mine[i].User != "uma" || mine[i].Gateway != "" || mine[i].Status != 404 {
			t.Errorf("自己的请求记录：%+v", mine)
		}
		if l := find(pam, ""); slices.ContainsFunc(l.Items, func(x api.RequestLog) bool { return x.User == "uma" && x.Service == "" }) {
			t.Errorf("没有找到服务的请求不属于任何项目，别人看不到：%+v", l.Items)
		}
	})

	t.Run("项目的上限对体验页也有效", func(t *testing.T) {
		var p api.Project
		a.ok("GET", "/projects/red", nil, &p)
		a.ok("PUT", "/projects/red", api.ProjectInput{Name: "red", Version: p.Version, Limits: api.Limits{Rpm: 1}}, nil)
		eventually(t, 10*time.Second, "超过后拒绝", func() bool {
			code, b := a.play("red-svc") // 管理员也不例外
			return code == 429 && strings.Contains(b, "项目 red")
		})
		if code, b := pam.play("blue-svc"); code != 200 {
			t.Errorf("别的项目不受影响：%d %s", code, b)
		}
	})
}

// 使用者自己的请求即使用到了副本，也看不到副本、部署和网关。
func TestUserRequestsHideReplicas(t *testing.T) { // 2-L1
	t.Parallel()
	c := newCluster(t, nil)
	a := c.admin
	a.ok("POST", "/users", api.UserInput{Name: "uma", Role: api.RoleUser, Password: "initial-password"}, nil)
	a.ok("POST", "/users", api.UserInput{Name: "vic", Role: api.RoleViewer, Password: "initial-password"}, nil)
	uma, vic := c.login("uma", "initial-password"), c.login("vic", "initial-password")
	for i, who := range []string{"uma", "vic"} {
		if _, err := c.s.db.Exec(t.Context(), `INSERT INTO request_logs (time, id, key_id, service, model, endpoint, gateway, deployment, replica_id, replica_index, attempts, status, code, stage, stages, ttft_ms, latency_ms, input_tokens, output_tokens, stream)
			VALUES (now(), $1, $2, 'svc', '', '/v1/chat/completions', 'gw-1', 'dep', 'dep-1', 1, 2, 502, 'replica_unreachable', 'connect', '{}', 0, 1, 0, 0, false)`, fmt.Sprint("r", i), wire.PersonKeyID(who)); err != nil {
			t.Fatal(err)
		}
	}
	for x, want := range map[*client]string{uma: "", vic: "gw-1dep1dep-12"} {
		var l api.RequestList
		x.ok("GET", "/requests", nil, &l)
		if len(l.Items) != 1 {
			t.Fatalf("各看各的：%+v", l.Items)
		}
		r := l.Items[0]
		if got := r.Gateway + r.Deployment + strings.TrimPrefix(fmt.Sprint(r.Replica), "0") + r.ReplicaId + strings.TrimPrefix(fmt.Sprint(r.Attempts), "0"); got != want || r.Code != "replica_unreachable" {
			t.Errorf("%s 看到 %q，应为 %q", r.User, got, want)
		}
	}
}

func TestProjectAdmin(t *testing.T) { // 2-L1
	t.Parallel()
	c, uma, pam, keys := team(t)
	a := c.admin
	member := func(name string) (m api.ProjectMember) {
		var p api.Project
		a.ok("GET", "/projects/red", nil, &p)
		if i := slices.IndexFunc(p.Members, func(m api.ProjectMember) bool { return m.User == name }); i >= 0 {
			m = p.Members[i]
		}
		return m
	}

	t.Run("只管得到自己的项目", func(t *testing.T) {
		var ps []api.Project
		if pam.ok("GET", "/projects", nil, &ps); len(ps) != 2 || len(ps[0].Members) != 0 || len(ps[1].Members) != 2 || ps[1].ApiKeys != 1 || ps[1].DeviceQuota != 0 {
			t.Errorf("%+v", ps)
		}
		var ks []api.ApiKey
		if pam.ok("GET", "/api-keys", nil, &ks); len(ks) != 1 || ks[0].Name != "red-key" {
			t.Errorf("只看得到自己管的项目的密钥：%+v", ks)
		}
		blue := "/api-keys/" + keys["blue"].ApiKey.Id
		pam.fails(http.StatusForbidden, "PUT", blue, api.ApiKeyInput{Name: "x", Version: 1})
		pam.fails(http.StatusForbidden, "DELETE", blue, nil)
		pam.fails(http.StatusForbidden, "PUT", "/projects/blue/members/uma", api.ProjectMemberInput{})
		pam.fails(http.StatusForbidden, "DELETE", "/projects/blue/members/pam", nil)
		pam.fails(http.StatusForbidden, "POST", "/api-keys", api.ApiKeyInput{Name: "x", Project: "blue"})
		pam.fails(http.StatusForbidden, "PUT", "/projects/red", api.ProjectInput{Name: "red", Version: 1, Limits: api.Limits{Rpm: 1}}) // 项目自己的上限只有管理员能改
		pam.fails(http.StatusForbidden, "GET", "/deployments", nil)
		uma.fails(http.StatusForbidden, "POST", "/api-keys", api.ApiKeyInput{Name: "x", Project: "red"})
		uma.fails(http.StatusForbidden, "PUT", "/projects/red/members/uma", api.ProjectMemberInput{Admin: true})
		uma.fails(http.StatusForbidden, "DELETE", "/api-keys/"+keys["red"].ApiKey.Id, nil)
	})

	t.Run("密钥上只能放本项目的服务", func(t *testing.T) {
		var k api.ApiKeyCreated
		pam.ok("POST", "/api-keys", api.ApiKeyInput{Name: "app", Services: []string{"red-svc"}}, &k) // 只管一个项目时不用写
		if k.ApiKey.Project != "red" || k.ApiKey.Owner != "pam" {
			t.Errorf("%+v", k.ApiKey)
		}
		pam.fails(http.StatusForbidden, "POST", "/api-keys", api.ApiKeyInput{Name: "x", Project: "red", Services: []string{"blue-svc"}}) // 他也在 blue 里，看得到
		path := "/api-keys/" + k.ApiKey.Id
		pam.fails(http.StatusForbidden, "PUT", path, api.ApiKeyInput{Name: "app", Version: 1, Services: []string{"blue-svc"}})
		a.ok("PUT", path, api.ApiKeyInput{Name: "app", Version: 1, Services: []string{"red-svc", "blue-svc"}}, nil)
		pam.ok("PUT", path, api.ApiKeyInput{Name: "app 2", Version: 2, Rpm: 5, Services: []string{"red-svc", "blue-svc"}}, nil) // 管理员放上去的可以留着
		pam.ok("DELETE", path, nil, nil)
		a.ok("PUT", "/users/pam", api.UserInput{Name: "pam", Role: api.RoleUser, Projects: []string{"red"}}, nil)
		pam.fails(http.StatusNotFound, "POST", "/api-keys", api.ApiKeyInput{Name: "x", Services: []string{"blue-svc"}}) // 看不到的，不透露有没有
	})

	t.Run("加人、改标记、移出", func(t *testing.T) {
		a.ok("POST", "/users", api.UserInput{Name: "ned", Role: api.RoleViewer, Password: "initial-password", Projects: []string{}}, nil)
		ned := c.login("ned", "initial-password")
		ned.fails(http.StatusNotFound, "GET", "/projects/red", nil)
		var p api.Project
		if pam.ok("PUT", "/projects/red/members/ned", api.ProjectMemberInput{}, &p); len(p.Members) != 3 {
			t.Errorf("%+v", p.Members)
		}
		ned.ok("GET", "/deployments/red-dep", nil, nil)
		ned.fails(http.StatusForbidden, "POST", "/api-keys", api.ApiKeyInput{Name: "x", Project: "red"})
		pam.ok("PUT", "/projects/red/members/ned", api.ProjectMemberInput{Admin: true}, nil)
		var k api.ApiKeyCreated
		ned.ok("POST", "/api-keys", api.ApiKeyInput{Name: "x"}, &k)
		ned.fails(http.StatusForbidden, "POST", "/deployments", api.DeploymentInput{Name: "x", Replicas: ptr(0), Spec: localSpec()}) // 不因此获得部署权限
		var me api.User
		if ned.ok("GET", "/me", nil, &me); !slices.Equal(me.AdminProjects, []string{"red"}) || me.Role != api.RoleViewer {
			t.Errorf("%+v", me)
		}
		pam.ok("DELETE", "/projects/red/members/ned", nil, nil)
		ned.fails(http.StatusNotFound, "GET", "/projects/red", nil)
		ned.fails(http.StatusForbidden, "DELETE", "/api-keys/"+k.ApiKey.Id, nil)
		pam.ok("PUT", "/projects/red/members/ned", api.ProjectMemberInput{}, nil)
		if m := member("ned"); m.Admin || m.FromGroup {
			t.Errorf("移出再加进来，要重新指定：%+v", m)
		}
		// 管理员在项目页或用户页把人去掉，标记也跟着没有。
		a.ok("PUT", "/projects/red/members/ned", api.ProjectMemberInput{Admin: true}, nil)
		a.ok("PUT", "/users/ned", map[string]any{"name": "ned", "role": "viewer", "projects": []string{}}, nil)
		a.ok("PUT", "/users/ned", api.UserInput{Name: "ned", Role: api.RoleViewer, Projects: []string{"red"}}, nil)
		if m := member("ned"); m.User == "" || m.Admin {
			t.Errorf("%+v", m)
		}
		a.ok("GET", "/projects/red", nil, &p)
		pam.ok("PUT", "/projects/red/members/ned", api.ProjectMemberInput{}, nil)
		a.fails(http.StatusConflict, "PUT", "/projects/red", api.ProjectInput{Name: "red", Version: p.Version, Members: []string{}}) // 打开编辑框之后名单变了
		pam.fails(http.StatusNotFound, "PUT", "/projects/red/members/nobody", api.ProjectMemberInput{})
		pam.fails(http.StatusNotFound, "DELETE", "/projects/red/members/admin", nil)
		a.fails(http.StatusNotFound, "PUT", "/projects/none/members/ned", api.ProjectMemberInput{})
		var es []api.Event
		a.ok("GET", "/events?object=project/red&limit=100", nil, &es)
		for _, reason := range []string{"MemberAdded", "MemberUpdated", "MemberRemoved"} {
			if !slices.ContainsFunc(es, func(e api.Event) bool { return e.Reason == reason && strings.Contains(e.Message, "ned") }) {
				t.Errorf("没有事件 %s", reason)
			}
		}
	})

	t.Run("不能把自己关在外面", func(_ *testing.T) {
		for _, in := range []api.ProjectMemberInput{{}, {Admin: true, Disabled: true}} {
			pam.fails(http.StatusBadRequest, "PUT", "/projects/red/members/pam", in)
		}
		pam.fails(http.StatusBadRequest, "DELETE", "/projects/red/members/pam", nil)
		pam.ok("PUT", "/projects/red/members/pam", api.ProjectMemberInput{Admin: true}, nil)
		pam.ok("PUT", "/projects/red/members/admin", api.ProjectMemberInput{}, nil)
		pam.fails(http.StatusBadRequest, "PUT", "/projects/red/members/admin", api.ProjectMemberInput{Disabled: true})
	})

	t.Run("在项目里停用", func(t *testing.T) {
		a.ok("PUT", "/projects/blue/members/uma", api.ProjectMemberInput{}, nil)
		eventually(t, 5*time.Second, "网关可以调用", func() bool { code, _ := uma.play("red-svc"); return code == 200 })
		pam.ok("PUT", "/projects/red/members/uma", api.ProjectMemberInput{Disabled: true}, nil)
		if code, b := uma.play("red-svc"); code != 404 {
			t.Errorf("%d %s", code, b)
		}
		uma.fails(http.StatusNotFound, "GET", "/services/red-svc", nil)
		uma.ok("GET", "/services/blue-svc", nil, nil)
		if code, b := uma.play("blue-svc"); code != 200 {
			t.Errorf("别的项目不受影响：%d %s", code, b)
		}
		if m := member("uma"); !m.Disabled {
			t.Errorf("%+v", m)
		}
		pam.ok("PUT", "/projects/red/members/uma", api.ProjectMemberInput{}, nil)
		if code, b := uma.play("red-svc"); code != 200 {
			t.Errorf("恢复后接着能用：%d %s", code, b)
		}
	})

	t.Run("服务账号也能当项目管理员", func(t *testing.T) {
		a.fails(http.StatusBadRequest, "POST", "/service-accounts", api.ServiceAccountInput{Name: "hr", Role: api.RoleViewer, Projects: []string{"red"}, AdminProjects: []string{"blue"}})
		a.fails(http.StatusBadRequest, "POST", "/service-accounts", api.ServiceAccountInput{Name: "hr", Role: api.RoleViewer, AllProjects: true, AdminProjects: []string{"blue"}})
		var x api.ServiceAccount
		if a.ok("POST", "/service-accounts", api.ServiceAccountInput{Name: "hr", Role: api.RoleViewer, Projects: []string{"red", "blue"}, AdminProjects: []string{"red"}}, &x); !slices.Equal(x.AdminProjects, []string{"red"}) {
			t.Errorf("%+v", x)
		}
		hr := c.program("hr")
		hr.ok("PUT", "/projects/red/members/ned", api.ProjectMemberInput{Admin: true}, nil)
		hr.fails(http.StatusForbidden, "PUT", "/projects/blue/members/ned", api.ProjectMemberInput{})
		hr.ok("POST", "/api-keys", api.ApiKeyInput{Name: "from-hr"}, nil)
		pam.fails(http.StatusNotFound, "PUT", "/projects/red/members/hr", api.ProjectMemberInput{}) // 服务账号只在服务账号里改
		if m := member("hr"); m.User != "" {
			t.Errorf("%+v", m)
		}
		a.ok("PUT", "/service-accounts/hr", api.ServiceAccountInput{Name: "hr", Role: api.RoleViewer, Projects: []string{"red"}}, nil)
		hr.fails(http.StatusForbidden, "POST", "/api-keys", api.ApiKeyInput{Name: "from-hr"})
	})
}

// 用默认角色进来的人加入默认项目；没设默认角色时不能登录；项目管理员和停用的标记，重新登录后还在。
func TestDefaultProjectsAndMarks(t *testing.T) { // 2-L1
	t.Parallel()
	c := newCluster(t, nil)
	d := newDirectory(t)
	a := c.admin
	c.trust(d.cert)
	people, asr := "ou=people,dc=example,dc=com", "cn=asr-team,ou=groups,dc=example,dc=com"
	groups := func(uid string, groups ...string) {
		dn := "uid=" + uid + "," + people
		d.mu.Lock()
		defer d.mu.Unlock()
		d.entries[dn], d.pass[dn] = map[string][]string{"objectClass": {"person"}, "uid": {uid}, "memberOf": groups, "entryUUID": {"uuid-" + uid}}, uid+"-password-1"
	}
	groups("lee", asr)
	groups("new")
	for _, p := range []string{"asr", "open"} {
		a.ok("POST", "/projects", api.ProjectInput{Name: p}, nil)
	}
	use := func(role api.IdentityDefaultRole, projects ...string) {
		c.settings(func(g *api.GlobalSettings) {
			g.Identity = api.Identity{Ldap: api.LdapSettings{Enabled: true, Url: d.addr, BaseDn: people}, DefaultRole: role, DefaultProjects: projects,
				GroupRules: []api.GroupRule{{Group: asr, Role: api.RoleUser, Projects: []string{"asr"}}}}
		})
	}
	me := func(uid string) (u api.User) {
		t.Helper()
		c.login(uid, uid+"-password-1").ok("GET", "/me", nil, &u)
		return u
	}
	use(api.NoDefaultRole)
	anon := &client{t: t, base: a.base, http: a.http}
	anon.fails(http.StatusForbidden, "POST", "/login", map[string]string{"username": "new", "password": "new-password-1"})
	use(api.DefaultUser)
	if u := me("new"); u.Role != api.RoleUser || len(u.Projects) != 0 {
		t.Errorf("没设默认项目：%+v", u)
	}
	use(api.DefaultUser, "open")
	if u := me("new"); u.Role != api.RoleUser || !slices.Equal(u.Projects, []string{"open"}) {
		t.Errorf("应加入默认项目：%+v", u)
	}
	if u := me("lee"); u.Role != api.RoleUser || !slices.Equal(u.Projects, []string{"asr"}) {
		t.Errorf("匹配到用户组的不加入默认项目：%+v", u)
	}
	if b := a.fails(http.StatusConflict, "DELETE", "/projects/open", nil); !strings.Contains(b, "默认角色") {
		t.Error(b)
	}

	a.ok("PUT", "/projects/asr/members/lee", api.ProjectMemberInput{Admin: true}, nil)
	a.ok("PUT", "/projects/open/members/new", api.ProjectMemberInput{Disabled: true}, nil)
	if u := me("lee"); !slices.Equal(u.AdminProjects, []string{"asr"}) {
		t.Errorf("重新登录后还是项目管理员：%+v", u)
	}
	if u := me("new"); len(u.Projects) != 0 {
		t.Errorf("重新登录后仍然停用：%+v", u)
	}
	if b := a.fails(http.StatusConflict, "DELETE", "/projects/asr/members/lee", nil); !strings.Contains(b, "用户组") {
		t.Error(b)
	}
	// 离开用户组后不再是项目管理员，回来也不会自动恢复；停用的回来仍然停用。
	a.ok("PUT", "/projects/asr/members/lee", api.ProjectMemberInput{Admin: true, Disabled: true}, nil)
	groups("lee")
	if u := me("lee"); !slices.Equal(u.Projects, []string{"open"}) {
		t.Errorf("%+v", u)
	}
	groups("lee", asr)
	if u := me("lee"); len(u.Projects) != 0 {
		t.Errorf("%+v", u)
	}
	var p api.Project
	if a.ok("GET", "/projects/asr", nil, &p); len(p.Members) != 1 || p.Members[0].Admin || !p.Members[0].Disabled || !p.Members[0].FromGroup {
		t.Errorf("%+v", p.Members)
	}
}

// 升级前体验页的记录分不出是谁，名字照旧。
func TestOldPlaygroundRows(t *testing.T) { // 2-L1
	t.Parallel()
	c := newCluster(t, nil)
	hist := "{0,0}"
	for _, id := range []string{oldPlaygroundID, wire.PersonKeyID("小王")} {
		if _, err := c.s.db.Exec(t.Context(), `INSERT INTO usage_minutes (minute, key_id, service, requests, input_tokens, output_tokens, errors, ttft_hist, latency_hist) VALUES (now(), $1, 'svc', 1, 1, 1, 0, $2, $2)`, id, hist); err != nil {
			t.Fatal(err)
		}
	}
	_, b := c.admin.do("GET", "/usage?user="+url.QueryEscape("小王"), nil)
	var rows []api.UsageRow
	if err := json.Unmarshal(b, &rows); err != nil || len(rows) != 1 || rows[0].User != "小王" || rows[0].KeyName != playgroundName {
		t.Errorf("%v %s", err, b)
	}
	if c.admin.ok("GET", "/usage?key="+oldPlaygroundID, nil, &rows); len(rows) != 1 || rows[0].User != "" || rows[0].KeyName != playgroundName {
		t.Errorf("%+v", rows)
	}
}

// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

func TestServiceAccounts(t *testing.T) { // 2-K5
	t.Parallel()
	c := newCluster(t, func(x *Config) { x.Recheck = 100 * time.Millisecond })
	a := c.admin
	c.fakeEngine()
	a.ok("POST", "/projects", api.ProjectInput{Name: "blue"}, nil)
	a.ok("POST", "/users", api.UserInput{Name: "vic", Role: api.RoleViewer, Password: "initial-password"}, nil)

	t.Run("建的时候要写清楚", func(t *testing.T) {
		for want, in := range map[string]api.ServiceAccountInput{
			"不能是管理员":        {Name: "ci", Role: api.RoleAdmin, AllProjects: true},
			"请写明它能管哪些项目":    {Name: "ci", Role: api.RoleOperator},
			"请只写一样":         {Name: "ci", Role: api.RoleOperator, AllProjects: true, Projects: []string{"blue"}},
			"名字只能包含":        {Name: "c i", Role: api.RoleOperator, AllProjects: true},
			`项目 "nope" 不存在`: {Name: "ci", Role: api.RoleOperator, Projects: []string{"nope"}},
			"已被一个用户或服务账号占用": {Name: "vic", Role: api.RoleOperator, AllProjects: true},
		} {
			if code, b := a.do("POST", "/service-accounts", in); code < 400 || code >= 500 || !strings.Contains(string(b), strings.ReplaceAll(want, `"`, `\"`)) {
				t.Errorf("应当说明“%s”，得到 %d %s", want, code, b)
			}
		}
		var xs []api.ServiceAccount
		if a.ok("GET", "/service-accounts", nil, &xs); len(xs) != 0 {
			t.Errorf("没建成的不该留下：%+v", xs)
		}
	})

	a.ok("POST", "/service-accounts", api.ServiceAccountInput{Name: "ci", Description: "发布流水线", Role: api.RoleOperator, Projects: []string{"blue"}}, nil)
	get := func() (x api.ServiceAccount) {
		var xs []api.ServiceAccount
		a.ok("GET", "/service-accounts", nil, &xs)
		return xs[slices.IndexFunc(xs, func(x api.ServiceAccount) bool { return x.Name == "ci" })]
	}
	token := func(days, want int) (k api.ServiceTokenCreated) {
		t.Helper()
		if want != http.StatusCreated {
			a.fails(want, "POST", "/service-accounts/ci/tokens", api.ServiceTokenInput{Days: days})
			return k
		}
		a.ok("POST", "/service-accounts/ci/tokens", api.ServiceTokenInput{Days: days}, &k)
		return k
	}
	as := func(k api.ServiceTokenCreated) *client { x := *a; x.token = k.Token; return &x }

	t.Run("只看得到自己的项目", func(t *testing.T) {
		ci := as(token(365, 201))
		ci.ok("POST", "/deployments", api.DeploymentInput{Name: "in-blue", Replicas: ptr(0), Spec: localSpec()}, nil) // 只有一个项目时不用写
		ci.fails(http.StatusForbidden, "POST", "/deployments", api.DeploymentInput{Name: "x", Project: "default", Replicas: ptr(0), Spec: localSpec()})
		a.ok("POST", "/deployments", api.DeploymentInput{Name: "in-default", Replicas: ptr(0), Spec: localSpec()}, nil)
		var ds []api.Deployment
		if ci.ok("GET", "/deployments", nil, &ds); len(ds) != 1 || ds[0].Name != "in-blue" || ds[0].Project != "blue" {
			t.Errorf("看到了别的项目的部署：%+v", ds)
		}
		ci.fails(http.StatusNotFound, "GET", "/deployments/in-default", nil)
		if b := ci.fails(http.StatusForbidden, "POST", "/playground/v1/chat/completions", map[string]any{}); !strings.Contains(b, "API 密钥") {
			t.Errorf("推理应当用 API 密钥：%s", b)
		}
		var logs []api.AuditLog
		if a.ok("GET", "/audit-logs?actor=ci&object=deployment/in-blue", nil, &logs); len(logs) != 1 || logs[0].Status != http.StatusCreated {
			t.Errorf("审计日志里应当是服务账号的名字：%+v", logs)
		}
		if x := get(); x.Tokens[0].LastUsedAt.IsZero() || time.Until(x.Tokens[0].ExpiresAt) > 366*24*time.Hour {
			t.Errorf("令牌的使用时间或有效期不对：%+v", x.Tokens)
		}
	})

	t.Run("能管全部项目的，包括以后新建的", func(t *testing.T) {
		a.ok("POST", "/service-accounts", api.ServiceAccountInput{Name: "bot", Role: api.RoleViewer, AllProjects: true}, nil)
		bot := c.program("bot")
		a.ok("POST", "/projects", api.ProjectInput{Name: "green"}, nil)
		var ps []api.Project
		if bot.ok("GET", "/projects", nil, &ps); len(ps) != 3 {
			t.Errorf("应当看到 3 个项目：%+v", ps)
		}
		var me api.User
		if bot.ok("GET", "/me", nil, &me); me.Source != api.UserService || me.Name != "bot" {
			t.Errorf("%+v", me)
		}
	})

	t.Run("最多两个令牌，换的时候两个都能用", func(t *testing.T) {
		token(0, http.StatusBadRequest)
		token(366, http.StatusBadRequest)
		old := get().Tokens[0].Id
		second := as(token(30, 201))
		token(30, http.StatusConflict)
		a.ok("DELETE", "/service-accounts/ci/tokens/"+old, nil, nil)
		a.fails(http.StatusNotFound, "DELETE", "/service-accounts/bot/tokens/"+get().Tokens[0].Id, nil) // 别的账号的吊销不了
		second.ok("GET", "/deployments", nil, nil)
		if _, err := c.s.db.Exec(t.Context(), `UPDATE service_tokens SET expires_at=now()-interval '1 second' WHERE user_name='ci'`); err != nil {
			t.Fatal(err)
		}
		if b := second.fails(http.StatusUnauthorized, "GET", "/deployments", nil); !strings.Contains(b, "已过期") {
			t.Errorf("应当说明原因：%s", b)
		}
		token(30, 201) // 过期的不占名额
		token(30, 201)
	})

	t.Run("不是人的账号", func(t *testing.T) {
		if code, _ := a.do("POST", "/login", map[string]string{"username": "ci", "password": ""}); code != http.StatusUnauthorized {
			t.Errorf("服务账号登录得到 %d", code)
		}
		var us []api.User
		a.ok("GET", "/users", nil, &us)
		if slices.ContainsFunc(us, func(u api.User) bool { return u.Name == "ci" }) {
			t.Error("用户列表里不该有服务账号")
		}
		a.fails(http.StatusNotFound, "PUT", "/users/ci", api.UserInput{Name: "ci", Role: api.RoleAdmin})
		a.fails(http.StatusNotFound, "DELETE", "/users/ci", nil)
		a.fails(http.StatusConflict, "POST", "/users", api.UserInput{Name: "ci", Role: api.RoleViewer, Password: "initial-password"})
		// 在项目页改成员，不影响服务账号。
		var p api.Project
		a.ok("GET", "/projects/blue", nil, &p)
		if len(p.Members) != 0 {
			t.Errorf("成员里不该有服务账号：%+v", p.Members)
		}
		a.fails(http.StatusBadRequest, "PUT", "/projects/blue", api.ProjectInput{Version: p.Version, Members: []string{"ci"}})
		a.ok("PUT", "/projects/blue", api.ProjectInput{Version: p.Version, Members: []string{"vic"}}, nil)
		if x := get(); !slices.Equal(x.Projects, []string{"blue"}) {
			t.Errorf("服务账号的项目被改掉了：%v", x.Projects)
		}
	})

	t.Run("停用、改权限马上生效", func(t *testing.T) {
		a.ok("DELETE", "/service-accounts/ci/tokens/"+get().Tokens[1].Id, nil, nil)
		x := as(token(30, 201))
		watch := func() (closed chan struct{}) { // 开着的事件流
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			req, _ := http.NewRequestWithContext(ctx, "GET", x.base+"/events?watch=true", nil)
			req.Header.Set("Authorization", "Bearer "+x.token)
			resp, err := x.http.Do(req)
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatal(resp, err)
			}
			closed = make(chan struct{})
			go func() {
				defer cancel()
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				close(closed)
			}()
			return closed
		}
		ended := func(what string, closed chan struct{}) {
			t.Helper()
			select {
			case <-closed:
			case <-time.After(3 * time.Second):
				t.Errorf("%s之后，开着的事件流没有断开", what)
			}
		}
		in := api.ServiceAccountInput{Name: "ci", Role: api.RoleViewer, Projects: []string{"blue"}}
		w := watch()
		time.Sleep(300 * time.Millisecond)
		select {
		case <-w:
			t.Fatal("什么都没改，事件流不该断开")
		default:
		}
		a.ok("PUT", "/service-accounts/ci", in, nil)
		x.fails(http.StatusForbidden, "DELETE", "/deployments/in-blue", nil)
		ended("改角色", w)
		in.Disabled, w = true, watch()
		a.ok("PUT", "/service-accounts/ci", in, nil)
		x.fails(http.StatusUnauthorized, "GET", "/deployments", nil)
		ended("停用", w)
		in.Disabled = false
		a.ok("PUT", "/service-accounts/ci", in, nil)
		x.ok("GET", "/deployments", nil, nil)
		w = watch()
		a.ok("DELETE", "/service-accounts/ci", nil, nil)
		x.fails(http.StatusUnauthorized, "GET", "/deployments", nil)
		ended("删除", w)
		a.fails(http.StatusNotFound, "PUT", "/service-accounts/ci", in)
	})
}

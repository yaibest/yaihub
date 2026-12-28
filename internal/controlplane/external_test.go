// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/simnode"
)

const vendorKey = "sk-vendor-supersecret"

// vendor 是一个假的外部来源，每个回答算 10 个输入、20 个输出。conns 数的是连进来的连接。
type vendor struct {
	url    string
	conns  atomic.Int32
	status atomic.Int32 // 0 是正常回答
	mu     sync.Mutex
	got    []http.Header
}

// vendor 启动一个假的外部来源，把它的证书当成内部 CA 写进全局设置。
func (c *cluster) vendor() *vendor {
	v := &vendor{}
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		v.got = append(v.got, r.Header)
		v.mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		if s := int(v.status.Load()); s != 0 {
			w.WriteHeader(s)
			return
		}
		_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`)
	}))
	s.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			v.conns.Add(1)
		}
	}
	s.StartTLS()
	c.t.Cleanup(func() { s.CloseClientConnections(); s.Close() })
	c.secret("vendor-ca", api.SecretCA, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})))
	c.setEnv(func(e *api.EnvSettings) { e.CaSecret = "vendor-ca" })
	v.url = s.URL
	return v
}

func (c *cluster) setEnv(edit func(*api.EnvSettings)) {
	c.t.Helper()
	var g api.GlobalSettings
	c.admin.ok("GET", "/settings", nil, &g)
	edit(&g.Env)
	c.admin.ok("PUT", "/settings", g, nil)
}

func (v *vendor) requests() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.got)
}

func (c *cluster) secret(name string, typ api.SecretType, value string) {
	c.t.Helper()
	c.admin.ok("PUT", "/secrets/"+name, api.SecretInput{Type: typ, Username: "u", Registry: "r.example", Value: value}, nil)
}

func outsideSpec(url string, projects ...string) api.ExternalProviderSpec {
	return api.ExternalProviderSpec{BaseUrl: url, Secret: "vendor", Format: api.ExternalOpenAI, Models: []string{"qwen4-max", "qwen4-plus"}, Projects: projects}
}

func (c *cluster) external(name string) (v api.ExternalProvider) {
	c.t.Helper()
	c.admin.ok("GET", "/external-providers/"+name, nil, &v)
	return v
}

// setExternal 改一个外部来源，返回状态码和说明。
func (c *cluster) setExternal(name string, edit func(*api.ExternalProviderSpec)) (int, string) {
	c.t.Helper()
	v := c.external(name)
	edit(&v.Spec)
	code, b := c.admin.do("PUT", "/external-providers/"+name, api.ExternalProviderInput{Name: name, Version: v.Version, Spec: v.Spec})
	return code, string(b)
}

func to(external, model string) api.ServiceTarget {
	return api.ServiceTarget{External: external, Model: model, Weight: 100}
}

// 外部来源只有管理员能写；写错的、没放行的，保存时就拒绝；还在用的不能删。
func TestExternalProviders(t *testing.T) { // 2-L7
	t.Parallel()
	c := newCluster(t, nil)
	a := c.admin
	for _, p := range []string{"red", "blue"} {
		a.ok("POST", "/projects", api.ProjectInput{Name: p}, nil)
	}
	c.secret("vendor", api.SecretToken, vendorKey)
	c.secret("login", api.SecretRegistry, vendorKey)
	a.ok("POST", "/users", api.UserInput{Name: "ops", Role: api.RoleOperator, Password: "initial-password", Projects: []string{"red"}}, nil)
	a.ok("POST", "/users", api.UserInput{Name: "bob", Role: api.RoleOperator, Password: "initial-password", Projects: []string{"blue"}}, nil)
	ops, bob := c.login("ops", "initial-password"), c.login("bob", "initial-password")
	const url = "https://dashscope.example/compatible-mode/v1"
	add := func(name string, sp api.ExternalProviderSpec) (int, string) {
		code, b := a.do("POST", "/external-providers", api.ExternalProviderInput{Name: name, Spec: sp})
		return code, string(b)
	}

	t.Run("写错", func(t *testing.T) {
		for want, edit := range map[string]func(*api.ExternalProviderSpec){
			"只支持 https":          func(s *api.ExternalProviderSpec) { s.BaseUrl = "http://dashscope.example/v1" },
			"https:// 开头":        func(s *api.ExternalProviderSpec) { s.BaseUrl = "dashscope.example" },
			"不能带账号":              func(s *api.ExternalProviderSpec) { s.BaseUrl = "https://user:pass@dashscope.example/v1" },
			"? 后面的参数":            func(s *api.ExternalProviderSpec) { s.BaseUrl = url + "?key=1" },
			"编码过的字符":             func(s *api.ExternalProviderSpec) { s.BaseUrl = "https://dashscope.example/a/../v1" },
			"openai 或 anthropic": func(s *api.ExternalProviderSpec) { s.Format = "gemini" },
			"请填写 secret":         func(s *api.ExternalProviderSpec) { s.Secret = "" },
			"nobody":             func(s *api.ExternalProviderSpec) { s.Secret = "nobody" },
			"需要 token 或 opaque":  func(s *api.ExternalProviderSpec) { s.Secret = "login" },
			"能用哪些模型":             func(s *api.ExternalProviderSpec) { s.Models = nil },
			"重复出现":               func(s *api.ExternalProviderSpec) { s.Models = []string{"a", "a"} },
			"不能包含空格":             func(s *api.ExternalProviderSpec) { s.Models = []string{"a b"} },
			"green":              func(s *api.ExternalProviderSpec) { s.Projects = []string{"green"} },
			"不在 models 里":        func(s *api.ExternalProviderSpec) { s.Prices = map[string]api.ServicePrice{"other": {Input: 1}} },
			"单价":                 func(s *api.ExternalProviderSpec) { s.Prices = map[string]api.ServicePrice{"qwen4-max": {Input: -1}} },
			"额度":                 func(s *api.ExternalProviderSpec) { s.MonthlyLimit.Requests = -1 },
		} {
			sp := outsideSpec(url, "red")
			edit(&sp)
			if code, b := add("bad", sp); code < 400 || code >= 500 || !strings.Contains(b, want) {
				t.Errorf("应说明 %s：%d %s", want, code, b)
			}
		}
		if code, b := add("Bad Name", outsideSpec(url)); code != http.StatusBadRequest {
			t.Error(code, b)
		}
	})
	if code, b := add("dashscope", outsideSpec(" "+url+"/ ", "red", "red")); code != http.StatusCreated {
		t.Fatal(code, b)
	}
	if v := c.external("dashscope"); v.Spec.BaseUrl != url || !slices.Equal(v.Spec.Projects, []string{"red"}) || v.State != api.ExternalAvailable || len(v.Services) != 0 {
		t.Fatalf("%+v", v)
	}
	if code, b := add("dashscope", outsideSpec(url)); code != http.StatusConflict {
		t.Error("同名的应当拒绝", code, b)
	}
	if code, b := add("idle", outsideSpec(url)); code != http.StatusCreated {
		t.Fatal(code, b)
	}

	t.Run("只有管理员能写，别的项目看不到", func(t *testing.T) {
		in := api.ExternalProviderInput{Name: "dashscope", Version: 1, Spec: outsideSpec("https://evil.example", "red")}
		ops.fails(http.StatusForbidden, "POST", "/external-providers", in)
		ops.fails(http.StatusForbidden, "PUT", "/external-providers/dashscope", in)
		ops.fails(http.StatusForbidden, "DELETE", "/external-providers/dashscope", nil)
		doc := "kind: ExternalProvider\nname: dashscope\nbaseUrl: https://evil.example\nsecret: vendor\nformat: openai\nmodels: [qwen4-max]\nprojects: [red]\n"
		if b := ops.fails(http.StatusForbidden, "POST", "/apply", api.ApplyInput{Yaml: doc, DryRun: true}); !strings.Contains(b, "只有管理员") {
			t.Error(b)
		}
		var vs []api.ExternalProvider
		if ops.ok("GET", "/external-providers", nil, &vs); len(vs) != 1 || vs[0].Name != "dashscope" {
			t.Errorf("%+v", vs)
		}
		if bob.ok("GET", "/external-providers", nil, &vs); len(vs) != 0 {
			t.Errorf("%+v", vs)
		}
		bob.fails(http.StatusNotFound, "GET", "/external-providers/dashscope", nil)
		if a.ok("GET", "/external-providers", nil, &vs); len(vs) != 2 {
			t.Errorf("%+v", vs)
		}
	})
	t.Run("服务只能用放行了的", func(t *testing.T) {
		save := func(who *client, project string, ts ...api.ServiceTarget) (int, string) {
			code, b := who.do("POST", "/services", api.ServiceInput{Name: project + "-chat", Project: project, Spec: api.ServiceSpec{Targets: ts}})
			return code, string(b)
		}
		for want, ts := range map[string]api.ServiceTarget{
			"没有模型 gpt":   to("dashscope", "gpt"),
			"写一个":        {External: "dashscope", Deployment: "demo", Model: "qwen4-max", Weight: 1},
			"哪个 model":   to("dashscope", ""),
			"没有适配器":      {External: "dashscope", Model: "qwen4-max", Adapter: "x", Weight: 1},
			"没有放行项目 red": to("idle", "qwen4-max"),
			"missing":    to("missing", "qwen4-max"),
			"只用在外部来源上":   {Deployment: "demo", OnOverload: true, Weight: 1},
		} {
			if code, b := save(ops, "red", ts); code < 400 || code >= 500 || !strings.Contains(b, want) {
				t.Errorf("应说明 %s：%d %s", want, code, b)
			}
		}
		if code, b := save(bob, "blue", to("dashscope", "qwen4-max")); code != http.StatusBadRequest || !strings.Contains(b, "没有放行项目 blue") {
			t.Error(code, b)
		}
		if code, b := save(ops, "red", to("dashscope", "qwen4-max"), to("dashscope", "qwen4-plus")); code != http.StatusCreated {
			t.Fatal(code, b)
		}
		if v := c.external("dashscope"); !slices.Equal(v.Services, []string{"red-chat"}) {
			t.Errorf("%+v", v)
		}
		var s api.Service
		if a.ok("GET", "/services/red-chat", nil, &s); !s.External || s.State != "available" || s.Kind != "chat" {
			t.Errorf("%+v", s)
		}
		if code, b := a.do("PUT", "/services/red-chat", api.ServiceInput{Name: "red-chat", Version: s.Version, Project: "blue", Spec: s.Spec}); code < 400 || code >= 500 {
			t.Error("移到没放行的项目应当拒绝", code, string(b))
		}
	})
	t.Run("还在用的改不掉，收回放行随时可以", func(t *testing.T) {
		if code, b := c.setExternal("dashscope", func(s *api.ExternalProviderSpec) { s.Models = []string{"qwen4-max"} }); code != http.StatusConflict || !strings.Contains(b, "red-chat 还在用模型 qwen4-plus") {
			t.Error(code, b)
		}
		if b := a.fails(http.StatusConflict, "DELETE", "/external-providers/dashscope", nil); !strings.Contains(b, "red-chat") {
			t.Error(b)
		}
		if b := a.fails(http.StatusConflict, "DELETE", "/secrets/vendor", nil); !strings.Contains(b, "外部来源 dashscope") {
			t.Error(b)
		}
		v := c.external("dashscope")
		a.fails(http.StatusBadRequest, "PUT", "/external-providers/dashscope", api.ExternalProviderInput{Name: "dashscope", Spec: v.Spec})
		a.fails(http.StatusConflict, "PUT", "/external-providers/dashscope", api.ExternalProviderInput{Name: "dashscope", Version: v.Version + 1, Spec: v.Spec})
		if code, b := c.setExternal("dashscope", func(*api.ExternalProviderSpec) {}); code != http.StatusOK || c.external("dashscope").Version != v.Version {
			t.Error("没有变化时不该多一个版本", code, b)
		}
		if code, b := c.setExternal("dashscope", func(s *api.ExternalProviderSpec) { s.Projects = []string{"blue"} }); code != http.StatusOK {
			t.Fatal(code, b)
		}
		var s api.Service
		if a.ok("GET", "/services/red-chat", nil, &s); s.State != "unavailable" {
			t.Errorf("没有放行以后服务用不了：%+v", s)
		}
		s.Spec.Targets = s.Spec.Targets[:1]
		ops.ok("PUT", "/services/red-chat", api.ServiceInput{Name: "red-chat", Version: s.Version, Spec: s.Spec}, nil) // 别的还能改
		var es []api.Event
		if a.ok("GET", "/events?object=external/dashscope", nil, &es); len(es) != 2 || es[0].Reason != "ExternalUpdated" || !strings.Contains(es[0].Message, "放行了项目 blue；不再放行项目 red") {
			t.Errorf("%+v", es)
		}
		if ops.ok("GET", "/events?object=external/dashscope", nil, &es); len(es) != 0 {
			t.Errorf("放行哪些项目，别人看不到：%+v", es)
		}
		var logs []api.AuditLog
		if a.ok("GET", "/audit-logs?limit=1000", nil, &logs); !slices.ContainsFunc(logs, func(l api.AuditLog) bool {
			return l.Object == "external/dashscope" && strings.Contains(l.Detail, "不再放行项目 red")
		}) {
			t.Error("审计里应当有放行的变化")
		}
	})
	t.Run("删掉项目就收回放行", func(t *testing.T) {
		a.ok("DELETE", "/projects/blue", nil, nil)
		a.ok("POST", "/projects", api.ProjectInput{Name: "blue"}, nil)
		if v := c.external("dashscope"); len(v.Spec.Projects) != 0 {
			t.Errorf("同名的新项目不该已经放行：%+v", v.Spec)
		}
	})
	t.Run("用 YAML 一次写好", func(t *testing.T) {
		doc := `kind: ExternalProvider
name: ark
baseUrl: https://ark.example/api/v3
secret: vendor
format: openai
models: [doubao]
projects: [red]
monthlyLimit: {tokens: 1000000}
prices: {doubao: {input: 0.8, cachedInput: 0.1, output: 2}}
---
kind: Service
name: burst
project: red
targets: [{external: ark, model: doubao, weight: 100}]
`
		var r api.ApplyResult
		a.ok("POST", "/apply", api.ApplyInput{Yaml: doc}, &r)
		if v := c.external("ark"); len(r.Items) != 2 || v.Spec.Prices["doubao"].Output != 2 || *v.Spec.Prices["doubao"].CachedInput != 0.1 || v.Spec.MonthlyLimit.Tokens != 1e6 || !slices.Equal(v.Services, []string{"burst"}) {
			t.Fatalf("%+v %+v", r, v)
		}
		if a.ok("POST", "/apply", api.ApplyInput{Yaml: doc}, &r); r.Items[0].Action != "unchanged" || r.Items[1].Action != "unchanged" {
			t.Errorf("%+v", r)
		}
		if a.ok("POST", "/apply", api.ApplyInput{Yaml: strings.Replace(doc, "tokens: 1000000", "tokens: 5", 1)}, &r); r.Items[0].Action != "update" || r.Items[1].Action != "unchanged" || c.external("ark").Spec.MonthlyLimit.Tokens != 5 {
			t.Errorf("%+v", r)
		}
	})
	t.Run("网关只拿到在用的", func(t *testing.T) {
		c.setEnv(func(e *api.EnvSettings) { e.HttpsProxy, e.NoProxy = "http://proxy.corp:3128", ".corp" })
		w, err := c.s.loadWorld(t.Context(), c.s.db)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := c.s.buildSnapshot(t.Context(), w)
		if err != nil {
			t.Fatal(err)
		}
		if es := snap.Externals; len(es) != 2 || es[0].Name != "ark" || es[1].Name != "dashscope" || es[0].Key != vendorKey || es[0].Limit.GetTokens() != 5 || es[0].Prices["doubao"] == nil {
			t.Errorf("%+v", es)
		}
		snap.Services = slices.DeleteFunc(snap.Services, func(v *pb.GwService) bool { return v.Name != "burst" })
		if keepExternals(snap); len(snap.Externals) != 1 || snap.Externals[0].Name != "ark" {
			t.Errorf("资源池的网关只拿到自己的服务用的：%+v", snap.Externals)
		}
		if e := snap.Egress; e.GetHttpsProxy() != "http://proxy.corp:3128" || e.GetNoProxy() != ".corp" {
			t.Errorf("代理应当用全局设置里的：%+v", e)
		}
		snap.Services = nil
		if keepExternals(snap); snap.Egress != nil {
			t.Error("没有外部来源的网关用不着代理和证书")
		}
	})
	a.ok("DELETE", "/services/burst", nil, nil)
	a.ok("DELETE", "/external-providers/ark", nil, nil)
	a.fails(http.StatusNotFound, "DELETE", "/external-providers/ark", nil)
	c.noLeaks(vendorKey)
}

// 从保存到发出去走一遍：真的网关，假的外部来源。
func TestExternalTraffic(t *testing.T) { // 2-L7
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	v := c.vendor()
	data := t.TempDir()
	c.startGateway()
	gw, _ := c.gatewayIn(data, "gw-2", c.addr)
	a := c.admin
	n := c.node(simnode.Config{Name: "gpu-01", Devices: 2, Engines: true})
	for _, p := range []string{"red", "blue"} {
		a.ok("POST", "/projects", api.ProjectInput{Name: p, DeviceQuota: 2}, nil)
	}
	a.ok("POST", "/deployments", api.DeploymentInput{Name: "own", Project: "red", Replicas: ptr(1), Spec: localSpec()}, nil)
	c.waitState("own", api.DepRunning)
	a.ok("POST", "/users", api.UserInput{Name: "uma", Role: api.RoleUser, Password: "initial-password", Projects: []string{"red"}}, nil)
	uma := c.login("uma", "initial-password")
	c.secret("vendor", api.SecretToken, vendorKey+"\n")
	sp := outsideSpec(v.url+"/v1", "red")
	sp.Prices = map[string]api.ServicePrice{"qwen4-max": {Input: 1000, Output: 2000}}
	a.ok("POST", "/external-providers", api.ExternalProviderInput{Name: "dashscope", Spec: sp}, nil)
	a.ok("POST", "/services", api.ServiceInput{Name: "burst", Project: "red", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{to("dashscope", "qwen4-max")}}}, nil)
	a.ok("POST", "/services", api.ServiceInput{Name: "safe", Project: "red", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "own", Weight: 100}},
		Fallback: []api.ServiceFallback{{External: "dashscope", Model: "qwen4-plus"}}}}, nil)
	key := func(name, project string) (k api.ApiKeyCreated) {
		a.ok("POST", "/api-keys", api.ApiKeyInput{Name: name, Project: project}, &k)
		return k
	}
	red := key("red", "red")
	until := func(what, model string, code int, text string) {
		t.Helper()
		got, b := 0, ""
		defer func() {
			if t.Failed() {
				t.Logf("%s：最后是 %d %s", what, got, b)
			}
		}()
		eventually(t, 10*time.Second, what, func() bool { got, b = c.chat(red.Key, model); return got == code && strings.Contains(b, text) })
	}

	t.Run("自己的好着，就不会连出去", func(t *testing.T) {
		until("自己的部署回答", "safe", 200, "")
		for range 20 {
			if code, b := c.chat(red.Key, "safe"); code != 200 {
				t.Fatal(code, b)
			}
		}
		if v.conns.Load() != 0 {
			t.Error("不该有连接")
		}
	})
	t.Run("发出去的带我们的凭据，用量和成本记在它头上", func(t *testing.T) {
		until("外部来源回答", "burst", 200, "chat.completion")
		v.mu.Lock()
		h := v.got[0]
		v.mu.Unlock()
		if h.Get("Authorization") != "Bearer "+vendorKey || strings.Contains(fmt.Sprint(h), red.Key) {
			t.Errorf("%+v", h)
		}
		var x api.ExternalProvider
		eventually(t, 5*time.Second, "记到账上", func() bool { x = c.external("dashscope"); return x.Used.Requests == int64(v.requests()) })
		if x.Used.Tokens != 30*x.Used.Requests || fmt.Sprintf("%.6f", x.Used.Cost) != fmt.Sprintf("%.6f", 0.05*float64(x.Used.Requests)) {
			t.Errorf("%+v", x.Used)
		}
		var rows []api.UsageRow
		a.ok("GET", "/usage?step=total&groupBy=target&service=burst", nil, &rows)
		if len(rows) != 1 || rows[0].Target != "external/dashscope" || rows[0].Requests != x.Used.Requests {
			t.Errorf("%+v", rows)
		}
	})
	t.Run("使用者看得到会发到外部，看不到发给谁", func(t *testing.T) {
		var ss []api.Service
		uma.ok("GET", "/services", nil, &ss)
		if len(ss) != 2 || !ss[0].External || !ss[1].External || len(ss[0].Spec.Targets)+len(ss[1].Spec.Fallback) != 0 {
			t.Errorf("%+v", ss)
		}
		if code, b := uma.play("burst"); code != http.StatusOK {
			t.Errorf("体验页也能用：%d %s", code, b)
		}
		if code, b := uma.do("GET", "/external-providers", nil); code != http.StatusForbidden {
			t.Errorf("%d %s", code, b)
		}
	})
	t.Run("别的项目的密钥用不了", func(t *testing.T) {
		blue, was := key("blue", "blue"), v.requests()
		eventually(t, 5*time.Second, "网关认得密钥", func() bool { return listModels(t, c.gw, blue.Key) == 200 })
		if code, b := c.chat(blue.Key, "burst"); code == 200 || v.requests() != was {
			t.Error(code, b)
		}
	})
	t.Run("只拿到网关的数据目录，读不出凭据", func(t *testing.T) {
		if code := listModels(t, "http://"+gw, red.Key); code != 200 {
			t.Fatal(code)
		}
		seen := 0
		err := filepath.WalkDir(data, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			b, err := os.ReadFile(p)
			seen++
			for _, s := range []string{vendorKey, red.Key, "dashscope", v.url} {
				if strings.Contains(string(b), s) {
					t.Errorf("%s 里有 %s", p, s)
				}
			}
			return err
		})
		if err != nil || seen == 0 {
			t.Error(err, seen)
		}
	})
	t.Run("对方出错，状态说得出来", func(t *testing.T) {
		v.status.Store(http.StatusUnauthorized)
		until("对方不认凭据", "burst", http.StatusBadGateway, "external_refused")
		eventually(t, 5*time.Second, "状态是出错", func() bool { return c.external("dashscope").State == api.ExternalFailing })
		var o api.Overview
		if a.ok("GET", "/overview", nil, &o); !slices.ContainsFunc(o.Attention, func(x api.Attention) bool {
			return x.Object == "external/dashscope" && strings.Contains(x.Message, "burst")
		}) {
			t.Errorf("总览里应当有：%+v", o.Attention)
		}
		v.status.Store(0)
		until("好了", "burst", 200, "chat.completion")
		eventually(t, 5*time.Second, "状态恢复", func() bool { return c.external("dashscope").State == api.ExternalAvailable })
	})
	t.Run("自己的坏了，用备用的外部来源", func(t *testing.T) {
		n.Kill()
		until("备用的回答", "safe", 200, "chat.completion")
		var s api.Service
		eventually(t, 10*time.Second, "服务显示正在用备用", func() bool {
			a.ok("GET", "/services/safe", nil, &s)
			return s.UsingFallback != nil && s.UsingFallback.Target == "external/dashscope"
		})
		var es []api.Event
		eventually(t, 5*time.Second, "有事件", func() bool {
			a.ok("GET", "/events?object=service/safe", nil, &es)
			return slices.ContainsFunc(es, func(e api.Event) bool {
				return e.Reason == "FallbackStarted" && strings.Contains(e.Message, "外部来源 dashscope，会发到公司外面")
			})
		})
	})
	t.Run("月上限用完就停", func(t *testing.T) {
		used := c.external("dashscope").Used.Requests
		if code, b := c.setExternal("dashscope", func(s *api.ExternalProviderSpec) { s.MonthlyLimit.Requests = used + 3 }); code != 200 {
			t.Fatal(code, b)
		}
		until("用完了", "burst", http.StatusServiceUnavailable, "external_limit")
		n := v.requests()
		for range 10 {
			if code, b := c.chat(red.Key, "burst"); code != 503 {
				t.Error(code, b)
			}
		}
		if v.requests() != n {
			t.Error("用完以后不该再发")
		}
		var x api.ExternalProvider
		eventually(t, 5*time.Second, "状态是用完", func() bool { x = c.external("dashscope"); return x.State == api.ExternalExhausted })
		if x.Used.Requests < used+3 || x.Used.Requests > used+5 { // 两个网关各有一份，会多出一点
			t.Errorf("%+v，上限 %d", x.Used, used+3)
		}
		var s api.Service
		if a.ok("GET", "/services/burst", nil, &s); s.State != "unavailable" {
			t.Errorf("%+v", s)
		}
		var es []api.Event
		eventually(t, 5*time.Second, "用完有事件", func() bool {
			a.ok("GET", "/events?object=external/dashscope", nil, &es)
			return slices.ContainsFunc(es, func(e api.Event) bool {
				return e.Reason == "QuotaNearLimit" && strings.Contains(e.Message, "已经用完，请求不再发给它")
			})
		})
		c.settings(func(g *api.GlobalSettings) { g.TimeZone = "UTC" }) // 按用量表重算，也一样
		if y := c.external("dashscope"); y.Used.Requests != x.Used.Requests || y.Used.Tokens != x.Used.Tokens || y.State != api.ExternalExhausted {
			t.Errorf("重算前 %+v，重算后 %+v", x.Used, y.Used)
		}
		if code, b := c.setExternal("dashscope", func(s *api.ExternalProviderSpec) { s.MonthlyLimit = api.ExternalLimit{} }); code != 200 {
			t.Fatal(code, b)
		}
		until("调大以后恢复", "burst", 200, "chat.completion")
	})
	t.Run("收回放行马上生效", func(t *testing.T) {
		if code, b := c.setExternal("dashscope", func(s *api.ExternalProviderSpec) { s.Projects = nil }); code != 200 {
			t.Fatal(code, b)
		}
		until("不能用了", "burst", http.StatusForbidden, "external_not_allowed")
		was := v.requests()
		for range 10 {
			_, _ = c.chat(red.Key, "burst")
		}
		if code, b := uma.play("burst"); code != http.StatusForbidden || v.requests() != was {
			t.Error(code, b)
		}
	})
	c.noLeaks(vendorKey)
	var es []api.Event
	a.ok("GET", "/events?limit=1000", nil, &es)
	if b, _ := json.Marshal(es); strings.Contains(string(b), wire.ExternalTarget("dashscope")+"，") {
		t.Errorf("事件里不该出现内部的写法：%s", b)
	}
}

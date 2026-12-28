// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

// vendor 是一个假的外部来源。conns 数的是连进来的连接，不只是请求：没放行时连接也不该有。
type vendor struct {
	url    string
	cert   string // PEM
	conns  atomic.Int32
	status atomic.Int32 // 0 是正常回答
	mu     sync.Mutex
	got    []*http.Request
	bodies []string
}

func newVendor(t *testing.T) *vendor {
	v := &vendor{}
	s := httptest.NewUnstartedServer(v)
	s.EnableHTTP2 = true
	s.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			v.conns.Add(1)
		}
	}
	s.StartTLS()
	t.Cleanup(func() { s.CloseClientConnections(); s.Close() })
	v.url, v.cert = s.URL, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))
	return v
}

func (v *vendor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	v.mu.Lock()
	v.got, v.bodies = append(v.got, r), append(v.bodies, string(b))
	v.mu.Unlock()
	w.Header().Set("OpenAI-Organization", "org-secret")
	w.Header().Set("Set-Cookie", "a=b")
	w.Header().Set("X-Request-Id", "theirs")
	w.Header().Set("Content-Type", "application/json")
	if s := int(v.status.Load()); s != 0 {
		w.Header().Set("Location", "https://elsewhere.example/v1")
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(s)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"theirs %d"}}`, s)
		return
	}
	var in struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(b, &in)
	switch {
	case in.Stream:
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":12,\"total_tokens\":42}}\n\ndata: [DONE]\n\n")
	case strings.HasSuffix(r.URL.Path, "/responses"):
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","output":[],"usage":{"input_tokens":3,"output_tokens":4,"total_tokens":7}}`)
	case strings.HasSuffix(r.URL.Path, "/messages"):
		_, _ = io.WriteString(w, `{"type":"message","content":[],"usage":{"input_tokens":5,"output_tokens":6}}`)
	default:
		_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`)
	}
}

// take 取出收到的请求，重新开始数。
func (v *vendor) take() (rs []*http.Request, bodies []string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	rs, bodies = v.got, v.bodies
	v.got, v.bodies = nil, nil
	return rs, bodies
}

// provider 往快照里加一个外部来源，项目 p 已经放行。
func (g *rig) provider(name string, v *vendor) *pb.GwExternal {
	e := &pb.GwExternal{Name: name, BaseUrl: v.url + "/compatible/v1", Key: "vendor-key", Format: "openai", Models: []string{"big"}, Projects: []string{"p"}}
	g.snap.Externals = append(g.snap.Externals, e)
	g.snap.Services[0].Project, g.snap.Keys[0].Project = "p", "p"
	if g.snap.Egress == nil {
		g.snap.Egress = &pb.GwEgress{}
	}
	g.snap.Egress.Ca += v.cert
	g.t.Cleanup(func() { g.p.cfg.Load().outside.CloseIdleConnections() })
	return e
}

// apply 改快照再换上。先等上一个请求收尾：它还在读旧的那一份。
func (g *rig) apply(edit func()) {
	wait(g.t, "请求处理完", func() bool { return g.active.Load() == 0 })
	edit()
	g.p.Apply(g.snap)
}

func out(name string, weight int32, busy bool) *pb.GwTarget {
	return &pb.GwTarget{Deployment: wire.ExternalTarget(name), Weight: weight, Adapter: "big", OnOverload: busy}
}

const chatPath = "/v1/chat/completions"

// 发出去的只有该发的：换了模型名，去掉可能是工号的字段，请求头是重新写的。
func TestExternalRequest(t *testing.T) { // 2-L7
	g, v := newRig(t), newVendor(t)
	e := g.provider("ali", v)
	g.snap.Services[0].Targets = []*pb.GwTarget{out("ali", 1, false)}
	g.p.Apply(g.snap)
	private := []opt{header("X-Employee", "zhangsan"), header("Cookie", "sid=1"), header("User-Agent", "corp-app/1"), header("X-Request-Id", "zhangsan-1"), header("X-Yaihub-End-User", "13800000000"), header("OpenAI-Organization", "corp"), header("Anthropic-Beta", "x"), header("Content-Type", "application/json; charset=utf-8; who=zhangsan")}
	who := `"user":"zhangsan","safety_identifier":"zhangsan","prompt_cache_key":"zhangsan","metadata":{"user_id":"zhangsan"},"\u0075ser":"zhangsan","User":"zhangsan"`

	c, body, h := g.do("POST", chatPath+"?who=zhangsan", `{`+who+`, "model":"svc","messages":[{"role":"user","content":"a, \"b\" }"}],"seed":12345678901234567890}`, private...)
	rs, bodies := v.take()
	if c != 200 || len(rs) != 1 {
		t.Fatal(c, body, len(rs))
	}
	if want := `{"model":"big","messages":[{"role":"user","content":"a, \"b\" }"}],"seed":12345678901234567890}`; bodies[0] != want {
		t.Errorf("发出去的是 %s", bodies[0])
	}
	if rs[0].URL.String() != "/compatible/v1/chat/completions" {
		t.Error(rs[0].URL)
	}
	sent := rs[0].Header.Clone()
	for k, want := range map[string]string{"Content-Type": "application/json", "Authorization": "Bearer vendor-key", "User-Agent": "yaihub", "Content-Length": fmt.Sprint(len(bodies[0]))} {
		if sent.Get(k) != want {
			t.Errorf("%s 是 %q", k, sent.Get(k))
		}
		sent.Del(k)
	}
	if len(sent) > 0 {
		t.Errorf("多带了请求头：%v", sent)
	}
	if h.Get(headerTarget) != "external/ali" || h.Get("OpenAI-Organization")+h.Get("Set-Cookie") != "" || h.Get("X-Request-Id") == "theirs" {
		t.Error(h)
	}
	if r := g.last(); r.Deployment != "external/ali" || r.ReplicaId != "" || r.InputTokens != 10 || r.OutputTokens != 20 {
		t.Errorf("%+v", r)
	}

	// 流式时补上用量选项，补的那一块不给调用方。
	if c, body, _ = g.do("POST", chatPath, `{"model":"svc","messages":[],"stream":true}`); c != 200 || strings.Contains(body, "prompt_tokens") || !strings.Contains(body, "[DONE]") {
		t.Error(c, body)
	}
	if _, bodies = v.take(); bodies[0] != `{"model":"big","messages":[],"stream":true,"stream_options":{"include_usage":true}}` {
		t.Error(bodies[0])
	}
	if r := g.last(); r.InputTokens != 30 || r.OutputTokens != 12 {
		t.Errorf("%+v", r)
	}

	// Responses：没写 store 的补上 false；写了 true 的照旧，之后能接着上一次的来。
	for in, want := range map[string]string{`"input":"x"`: `"input":"x","store":false`, `"store":null,"input":"x"`: `"store":false,"input":"x"`, `"store":true,"input":"x"`: `"store":true,"input":"x"`} {
		c, body, _ = g.do("POST", "/v1/responses", `{"model":"svc",`+in+`}`)
		if _, bodies = v.take(); c != 200 || bodies[0] != `{"model":"big",`+want+`}` {
			t.Error(c, bodies)
		}
	}
	var resp struct{ ID string }
	if _ = json.Unmarshal([]byte(body), &resp); !strings.HasPrefix(resp.ID, "resp_1_yh_") {
		t.Fatal(body)
	}
	c, body, _ = g.do("POST", "/v1/responses", `{"model":"svc","previous_response_id":"`+resp.ID+`"}`)
	if _, bodies = v.take(); c != 200 || !strings.Contains(bodies[0], `"previous_response_id":"resp_1"`) {
		t.Error(c, body, bodies)
	}

	// Anthropic 格式：接口版本照带，没写就用默认的。
	g.apply(func() { e.Format, e.BaseUrl = "anthropic", v.url+"/anthropic" })
	for _, version := range []string{"", "2024-01-01"} {
		opts := slices.Clone(private)
		if version != "" {
			opts = append(opts, header("Anthropic-Version", version))
		}
		c, body, _ = g.do("POST", "/v1/messages", `{"model":"svc","max_tokens":1,"messages":[],`+who+`}`, opts...)
		if rs, bodies = v.take(); c != 200 || bodies[0] != `{"model":"big","max_tokens":1,"messages":[]}` || rs[0].URL.Path != "/anthropic/v1/messages" {
			t.Fatal(c, body, bodies)
		}
		sent = rs[0].Header
		if sent.Get("X-Api-Key") != "vendor-key" || sent.Get("Anthropic-Version") != cmp.Or(version, "2023-06-01") || sent.Get("Authorization") != "" || len(sent) != 5 {
			t.Errorf("%v", sent)
		}
	}
	if c, body, _ = g.do("POST", chatPath, `{"model":"svc","messages":[]}`); c != 404 || code(body) != "endpoint_not_supported" {
		t.Error("格式不支持的接口", c, body)
	}
	if c, body, _ = g.do("GET", "/v1/messages?model=svc", ""); c != 404 {
		t.Error(c, body)
	}
}

// 服务或密钥的项目有一个没放行，连接都不会有。
func TestExternalApproval(t *testing.T) { // 2-L7
	g, v := newRig(t), newVendor(t)
	e := g.provider("ali", v)
	s, k := g.snap.Services[0], g.snap.Keys[0]
	s.Routing = routingLeastLoad // 按负载选副本时会去读引擎的指标，外部的不该读
	try := func(projects []string, service, key string, opts ...opt) (int, string) {
		g.apply(func() { e.Projects, s.Project, k.Project = projects, service, key })
		g.p.sampleLoad(t.Context())
		return g.chat(opts...)
	}
	s.Targets = []*pb.GwTarget{out("ali", 1, true)}
	for _, x := range [][]string{{"", "p", "p"}, {"p", "other", "p"}, {"p", "p", "other"}, {"other", "p", "other"}} {
		c, b := try([]string{x[0]}, x[1], x[2])
		if c != http.StatusForbidden || code(b) != "external_not_allowed" || !strings.Contains(b, "没有放行") {
			t.Error(x, c, b)
		}
	}
	as := auth(person("alice", "q"))
	if c, b := try([]string{"p"}, "q", "p", as); c != http.StatusForbidden {
		t.Error("体验页看服务的项目", c, b)
	}
	// 放行了也不发：压测，和外部来源不支持的接口。
	g.apply(func() { k.Benchmark = true })
	if c, b := try([]string{"p"}, "p", "p"); c != http.StatusBadRequest || !strings.Contains(b, "压测不会发到外部来源") {
		t.Error(c, b)
	}
	g.apply(func() { k.Benchmark = false })
	for _, path := range []string{"/v1/messages", "/v1/rerank", "/v1/images/generations"} {
		if c, b, _ := g.do("POST", path, `{"model":"svc","messages":[],"prompt":"a","max_tokens":1}`); c != http.StatusNotFound {
			t.Error(path, c, b)
		}
	}
	// 当备用时也一样，自己的部署都坏了也不发。
	g.apply(func() {
		s.Targets, s.Fallback = []*pb.GwTarget{{Deployment: "dep", Weight: 1}}, []*pb.GwTarget{out("ali", 0, true)}
	})
	g.replica("dep", dead)
	for _, x := range [][]string{{"", "p", "p"}, {"p", "p", "other"}} {
		if c, b := try([]string{x[0]}, x[1], x[2]); c < 500 || g.using() != "" {
			t.Error(x, c, b)
		}
		if c, b := g.chat(); c != 503 || !strings.Contains(b, "没有放行") {
			t.Error("应当说明为什么没有用备用", c, b)
		}
		g.apply(func() { g.p.bal = newBalancer() })
	}
	if n := v.conns.Load(); n != 0 {
		t.Fatalf("没放行，外部却收到 %d 个连接", n)
	}
	if c, b := try([]string{"q", "p"}, "p", "q"); c != 200 || v.conns.Load() == 0 {
		t.Error("两边都放行了", c, b)
	}

	// 只有这把密钥不能用外部来源，不算服务在用备用目标。
	g.apply(func() {
		g.p.bal, g.p.fallback = newBalancer(), newFallbackBook()
		s.Targets, s.Fallback = []*pb.GwTarget{out("ali", 1, false)}, []*pb.GwTarget{{Deployment: "spare"}}
	})
	g.engine("spare", engine.Config{})
	if c, b := try([]string{"p"}, "p", "other"); c != 200 || g.last().Deployment != "spare" || g.using() != "" {
		t.Error(c, b, g.last(), g.using())
	}
}

// 自己的部署只是忙不过来时，没写 onOverload 的外部模型一个请求也收不到。
func TestExternalOverload(t *testing.T) { // 2-L7
	for _, how := range []string{"备用", "分流"} {
		for _, busy := range []bool{false, true} {
			t.Run(fmt.Sprint(how, " onOverload=", busy), func(t *testing.T) {
				g, v, d := newRig(t), newVendor(t), newDesk()
				g.provider("ali", v)
				g.replica("dep", serve(t, d))
				g.deployment("dep").MaxInflight = 2
				s := g.snap.Services[0]
				s.MaxQueue, s.QueueTimeoutMs = ptr(int32(2)), 300
				if how == "备用" {
					s.Fallback = []*pb.GwTarget{out("ali", 0, busy)}
				} else {
					s.Targets = append(s.Targets, out("ali", 0, busy))
				}
				g.p.Apply(g.snap)
				var c crowd
				g.send(&c, t.Context(), 2, "own")
				wait(t, "占满", func() bool { return d.running() == 2 })
				if how == "分流" { // 先占满再给它权重，前面两个才一定去自己的部署
					s.Targets[1].Weight = 1000
					g.p.Apply(g.snap)
				}
				var more crowd
				g.send(&more, t.Context(), 20, "more")
				codes := more.codes()
				if rs, _ := v.take(); busy != (len(rs) > 0) || busy != (codes[200] > 0) || !busy && v.conns.Load() > 0 {
					t.Errorf("外部收到 %d 个，%v", len(rs), codes)
				}
				d.finish(10)
				if codes = c.codes(); codes[200] != 2 {
					t.Error(codes)
				}
			})
		}
	}
	t.Run("自己的部署坏了，不写也去", func(t *testing.T) {
		g, v := newRig(t), newVendor(t)
		g.provider("ali", v)
		g.replica("dep", dead)
		g.deployment("dep").MaxInflight = 1
		g.snap.Services[0].Fallback = []*pb.GwTarget{out("ali", 0, false)}
		g.p.Apply(g.snap)
		if c, to := g.target(); c != 200 || to != "external/ali" || g.using() != "external/ali" {
			t.Error(c, to, g.using())
		}
	})
}

// 外部来源不行时换下一个；它不认我们的凭据时，不能让调用方以为是自己的密钥错了。
func TestExternalFails(t *testing.T) { // 2-L7
	g, v := newRig(t), newVendor(t)
	g.provider("ali", v)
	g.engine("spare", engine.Config{})
	s := g.snap.Services[0]
	reset := func(fallback ...*pb.GwTarget) {
		g.apply(func() {
			g.p.bal = newBalancer()
			g.p.bal.now = g.p.now
			s.Targets, s.Fallback = []*pb.GwTarget{out("ali", 1, false)}, fallback
		})
	}
	for status, x := range map[int]struct {
		code    int
		name    string
		next    bool // 有别的目标时换过去
		ejected bool
	}{
		429: {429, "", true, false}, 503: {503, "", true, true}, 529: {529, "", true, true}, 401: {502, codeExternal, true, true}, 402: {502, codeExternal, true, true}, 403: {502, codeExternal, true, true},
		404: {502, codeExternal, true, false}, 302: {502, codeExternal, true, true}, 307: {502, codeExternal, true, true}, 400: {400, "", false, false}, 500: {500, "", false, false}, 502: {502, "", false, true},
	} {
		v.status.Store(int32(status))
		reset()
		c, b, h := g.do("POST", chatPath, `{"model":"svc","messages":[]}`)
		if c != x.code || code(b) != x.name || h.Get("Location") != "" {
			t.Errorf("%d：%d %s", status, c, b)
		}
		if x.name != "" && (!strings.Contains(b, "ali") || strings.Contains(b, "theirs")) {
			t.Errorf("%d：%s", status, b)
		}
		if status == 429 && h.Get("Retry-After") != "7" {
			t.Error(h)
		}
		if _, e := g.p.bal.stats(); (len(e) > 0) != x.ejected {
			t.Errorf("%d：摘除了 %v", status, e)
		}
		reset(&pb.GwTarget{Deployment: "spare"})
		if c, to := g.target(); x.next != (c == 200 && to == "spare") {
			t.Errorf("%d：有备用时 %d %s", status, c, to)
		}
	}
	// 摘除 10 秒后自己恢复，中间不会去探测。
	v.status.Store(503)
	reset(&pb.GwTarget{Deployment: "spare"})
	_, _ = g.target()
	v.status.Store(0)
	_, _ = v.take()
	_, _ = g.target()
	if rs, _ := v.take(); len(rs) != 0 {
		t.Error("摘除期间不该再发给它")
	}
	g.clock.Store(int64(ejectFor + time.Second))
	if c, to := g.target(); c != 200 || to != "external/ali" {
		t.Error(c, to)
	}
	g.clock.Store(0)

	// 连不上，和证书不对。
	g.apply(func() { g.snap.Externals[0].BaseUrl = "https://" + dead })
	reset()
	if c, b := g.chat(); c != 502 || code(b) != "replica_unreachable" || !strings.Contains(b, "外部来源 ali") {
		t.Error(c, b)
	}
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	for _, u := range []string{plain.URL, strings.Replace(plain.URL, "http", "https", 1), "http" + strings.TrimPrefix(v.url, "https")} {
		g.apply(func() { g.snap.Externals[0].BaseUrl = u })
		reset()
		if c, b := g.chat(); c != 502 {
			t.Error(u, c, b)
		}
	}
	// 找不到名字：控制面和网关之间的先后造成的，不能让网关崩掉。
	g.apply(func() { g.snap.Externals = nil })
	reset()
	if c, b := g.chat(); c != 503 || !strings.Contains(b, "已经删除") {
		t.Error(c, b)
	}
}

// 月上限和额度用同一本账，用完就停；有单独的单价时按它算。
func TestExternalLimit(t *testing.T) { // 2-L7
	g, v := newRig(t), newVendor(t)
	e := g.provider("ali", v)
	s := g.snap.Services[0]
	s.Targets = []*pb.GwTarget{out("ali", 1, true)}
	e.Limit = &pb.GwQuota{Monthly: true, Tokens: 100}
	e.Prices = map[string]*pb.GwPrice{"big": {Input: 1_000_000, Output: 2_000_000}}
	g.p.Apply(g.snap)
	g.p.quotas.receive(&pb.QuotaUpdate{Full: true})
	for range 4 { // 每个 30，第 4 个开始时用了 90
		if c, b := g.chat(); c != 200 {
			t.Fatal(c, b)
		}
		g.p.quotas.add(g.last())
	}
	if r := g.last(); r.Cost != wire.ToCost(10+2*20) {
		t.Errorf("成本 %d", r.Cost)
	}
	was := v.conns.Load()
	_, _ = v.take()
	c, b := g.chat()
	if rs, _ := v.take(); c != 503 || code(b) != "external_limit" || !strings.Contains(b, "这个月的token 额度 100 已用完") && !strings.Contains(b, "这个月的 token 额度 100 已用完") || len(rs) != 0 || v.conns.Load() != was {
		t.Error(c, b)
	}
	// 有备用的部署就用它，并且算“正在用备用目标”，直到上限放开。
	g.engine("spare", engine.Config{})
	g.apply(func() { s.Fallback = []*pb.GwTarget{{Deployment: "spare"}} })
	if c, to := g.target(); c != 200 || to != "spare" || g.using() != "spare" {
		t.Error(c, to, g.using())
	}
	g.clock.Store(int64(fallbackHold + time.Second))
	if g.using() != "spare" {
		t.Error("上限还没放开，不算恢复")
	}
	g.apply(func() { e.Limit = &pb.GwQuota{Monthly: true, Cost: wire.ToCost(1000)} })
	if g.using() != "" {
		t.Error("应当恢复了")
	}
	if c, to := g.target(); c != 200 || to != "external/ali" {
		t.Error(c, to)
	}

	// 服务没填单价，外部来源填了：成本额度用完的密钥不能再用它，自己的部署照样能用。
	g.apply(func() { g.snap.Keys[0].Quota = &pb.GwQuota{Monthly: true, Cost: 1} })
	if c, to := g.target(); c != 200 || to != "spare" || g.using() != "" {
		t.Error(c, to, g.using())
	}
	g.apply(func() { s.Fallback = nil })
	if c, b := g.chat(); c != 429 || code(b) != "insufficient_quota" || !strings.Contains(b, "成本额度") {
		t.Error(c, b)
	}
}

// 代理和内部 CA 用全局设置里的：改了马上生效，写着不走代理的就直连，发给副本的从来不走代理。
func TestExternalEgress(t *testing.T) { // 2-L7
	g, v := newRig(t), newVendor(t)
	e := g.provider("ali", v)
	g.engine("dep", engine.Config{})
	addr := strings.TrimPrefix(v.url, "https://")
	_, port, _ := net.SplitHostPort(addr)
	e.BaseUrl = "https://example.com:" + port + "/v1" // 本机地址从来不走代理。证书里有这个名字，代理把它接到假的外部来源
	var asked []string
	var mu sync.Mutex
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Method+" "+r.Host)
		mu.Unlock()
		up, err := net.Dial("tcp", addr)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = up.Close() }()
		down, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = down.Close() }()
		_, _ = io.WriteString(down, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(up, down); _ = up.Close() }()
		_, _ = io.Copy(down, up)
	}))
	t.Cleanup(proxy.Close)
	through := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := asked
		asked = nil
		return out
	}
	// 控制面每次发来的都是新的一份，不是改原来的。
	next := func(edit func(*pb.GatewaySnapshot)) {
		g.apply(func() { g.snap = proto.CloneOf(g.snap); edit(g.snap) })
	}
	next(func(s *pb.GatewaySnapshot) {
		s.Services[0].Targets, s.Egress.HttpsProxy = []*pb.GwTarget{out("ali", 1, false)}, proxy.URL
	})
	if c, to := g.target(); c != 200 || to != "external/ali" {
		t.Fatal(c, to)
	}
	if got := through(); !slices.Equal(got, []string{"CONNECT example.com:" + port}) {
		t.Errorf("应当经过代理，内容是加密的：%q", got)
	}
	used := g.p.cfg.Load().outside
	next(func(s *pb.GatewaySnapshot) { s.Services[0].StreamIdleMs = 1000 })
	if c, _ := g.target(); c != 200 || len(through()) != 0 || g.p.cfg.Load().outside != used {
		t.Error("设置没变，应当用已经连好的", c)
	}
	next(func(s *pb.GatewaySnapshot) { s.Egress.NoProxy, s.Externals[0].BaseUrl = ".corp,127.0.0.1", v.url+"/v1" })
	if c, _ := g.target(); c != 200 || len(through()) != 0 {
		t.Error("不走代理的应当直连", c)
	}
	next(func(s *pb.GatewaySnapshot) { s.Egress.Ca = "" })
	if c, b := g.chat(); c != 502 || len(through()) != 0 {
		t.Error("不信任的证书应当连不上", c, b)
	}
	next(func(s *pb.GatewaySnapshot) { s.Services[0].Targets = []*pb.GwTarget{{Deployment: "dep", Weight: 1}} })
	if c, to := g.target(); c != 200 || to != "dep" || len(through()) != 0 {
		t.Error("发给副本的不走代理", c, to)
	}
}

// 不主动探测：没有请求发给它时，外部收不到任何连接。
func TestExternalQuiet(t *testing.T) { // 2-L7
	g, v := newRig(t), newVendor(t)
	g.provider("ali", v)
	g.engine("dep", engine.Config{})
	s := g.snap.Services[0]
	s.Routing, s.Targets, s.Fallback = routingLeastLoad, append(s.Targets, out("ali", 0, true)), nil
	g.p.Apply(g.snap)
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	go g.p.watchLoad(ctx)
	for range 20 {
		if c, to := g.target(); c != 200 || to != "dep" {
			t.Fatal(c, to)
		}
	}
	<-ctx.Done()
	if n := v.conns.Load(); n != 0 {
		t.Errorf("外部收到 %d 个连接", n)
	}
	if x := g.p.bal.loads()["external/ali"]; x.replicas != 1 {
		t.Errorf("%+v", x)
	}
}

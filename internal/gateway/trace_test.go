// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

const (
	secretPrompt = "我的身份证号是一二三四"
	secretUser   = "13800000000"
)

// 每个请求一行 JSON，成功的、失败的、没有密钥的都有；没有提示词、回答、最终用户和密钥。
func TestAccessLog(t *testing.T) { // 2-K7
	g := newRig(t)
	g.engine("dep", engine.Config{Tokens: 3})
	var out syncBuffer
	g.p.access = newAccessLog("gw-1", &out)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go g.p.access.run(ctx)
	g.snap.Keys[0].Name, g.snap.Keys[0].Project = "报表", "bi"
	g.snap.Keys[0].EndUsers = pb.EndUsers_END_USERS_PLAIN
	g.snap.Keys = append(g.snap.Keys, &pb.GwKey{Id: "bench", Hash: wire.HashKey("yk-bench"), Benchmark: true})
	g.p.Apply(g.snap)
	chat := `{"model":"svc","messages":[{"role":"user","content":"` + secretPrompt + `"}],"user":"` + secretUser + `"`

	g.do("POST", chatPath, chat+`}`) // 默认关
	g.logs()
	if time.Sleep(20 * time.Millisecond); out.String() != "" {
		t.Fatal("没有打开也写了", out.String())
	}
	g.snap.AccessLog = true
	g.p.Apply(g.snap)
	for _, x := range []struct {
		body string
		o    []opt
	}{
		{chat + `}`, []opt{header(headerRequest, "one")}},
		{chat + `,"stream":true}`, []opt{header(headerRequest, "two"), header(headerEndUser, secretUser)}},
		{chat + `}`, []opt{header(headerRequest, "three"), auth("sk-wrong-key")}},
		{strings.Replace(chat, "svc", "nope", 1) + `}`, []opt{header(headerRequest, "four")}},
		{chat + `}`, []opt{header(headerRequest, "bench"), auth("yk-bench")}},
	} {
		g.do("POST", chatPath, x.body, x.o...)
	}
	g.do("GET", "/v1/models", "", header(headerRequest, "five"))
	g.do("GET", "/healthz", "")
	var lines []map[string]any
	wait(t, "五行日志", func() bool {
		lines = nil
		for l := range strings.Lines(out.String()) {
			var m map[string]any
			if err := json.Unmarshal([]byte(l), &m); err != nil {
				return false
			}
			lines = append(lines, m)
		}
		return len(lines) >= 5
	})
	if len(lines) != 5 {
		t.Fatal(out.String())
	}
	by := map[any]map[string]any{}
	for _, m := range lines {
		if m["log"] != "access" || m["gateway"] != "gw-1" {
			t.Error(m)
		}
		by[m["id"]] = m
	}
	for id, want := range map[string]map[string]any{
		"one":   {"status": 200., "key": "k1", "keyName": "报表", "project": "bi", "service": "svc", "deployment": "dep", "replica": 1., "attempts": 1., "endpoint": chatPath, "outputTokens": 3., "code": nil},
		"two":   {"status": 200., "stream": true, "outputTokens": 3.},
		"three": {"status": 401., "code": "invalid_api_key", "key": nil, "stage": "auth"},
		"four":  {"status": 404., "code": "model_not_found", "model": "nope", "service": nil},
		"five":  {"status": 200., "endpoint": "/v1/models"},
	} {
		for k, v := range want {
			if by[id][k] != v {
				t.Errorf("%s 的 %s 是 %v，应为 %v", id, k, by[id][k], v)
			}
		}
	}
	if by["two"]["ttftMs"] == nil || by["one"]["stages"].(map[string]any)["wait"] == nil {
		t.Error(by["two"], by["one"])
	}
	for _, s := range []string{secretPrompt, secretUser, userKey, "sk-wrong", "token-"} {
		if strings.Contains(out.String(), s) {
			t.Errorf("日志里有 %q：%s", s, out.String())
		}
	}
}

// stuck 是一个写不动的标准输出。
type stuck struct{ free chan struct{} }

func (s stuck) Write(b []byte) (int, error) { <-s.free; return len(b), nil }

// 标准输出写不动时，请求照常；多出来的只计数。
func TestAccessLogStuck(t *testing.T) { // 2-K7
	g := newRig(t)
	g.engine("dep", engine.Config{Tokens: 1})
	s := stuck{make(chan struct{})}
	a := newAccessLog("gw-1", s)
	a.lines = make(chan []byte, 5)
	g.p.access, g.snap.AccessLog = a, true
	g.p.Apply(g.snap)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { a.run(ctx); close(done) }()
	for range 50 {
		if c, body := g.chat(); c != 200 {
			t.Fatal(c, body)
		}
	}
	wait(t, "丢了一部分", func() bool { return testutil.ToFloat64(a.dropped) >= 40 })
	close(s.free)
	stop()
	<-done
}

// collector 是假的收集器。
type collector struct {
	addr   string
	mu     sync.Mutex
	spans  []traceSpan
	heads  []http.Header
	status int
	raw    bytes.Buffer
}

func newCollector(t *testing.T) *collector {
	c := &collector{status: 200}
	c.addr = serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.heads = append(c.heads, r.Header)
		if r.URL.Path != "/v1/traces" {
			t.Error(r.URL)
		}
		if c.status == 200 {
			c.raw.Write(b)
			var in struct {
				ResourceSpans []struct {
					ScopeSpans []struct{ Spans []traceSpan }
				}
			}
			if err := json.Unmarshal(b, &in); err != nil {
				t.Error(err)
			}
			c.spans = append(c.spans, in.ResourceSpans[0].ScopeSpans[0].Spans...)
		}
		w.WriteHeader(c.status)
		_, _ = io.WriteString(w, "{}")
	}))
	return c
}

// take 让网关马上发，返回收到的。
func (c *collector) take(g *rig) []traceSpan {
	g.t.Helper()
	wait(g.t, "请求处理完", func() bool { return g.active.Load() == 0 })
	var batch [][]traceSpan
	for len(g.p.tracer.queue) > 0 {
		batch = append(batch, <-g.p.tracer.queue)
	}
	if len(batch) > 0 {
		g.p.tracer.send(g.t.Context(), batch, 1)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.spans
	c.spans = nil
	return out
}

// tree 核对每一段都接得上、不超出上一段，返回每一段的名字，按开始的先后。
func tree(t *testing.T, spans []traceSpan) (root traceSpan, names []string) {
	t.Helper()
	by := map[string]traceSpan{}
	for _, s := range spans {
		if s.Kind == spanServer {
			root = s
		}
		by[s.ID] = s
	}
	n := func(s string) int64 { v, _ := strconv.ParseInt(s, 10, 64); return v }
	for _, s := range spans {
		if len(s.TraceID) != 32 || len(s.ID) != 16 || n(s.Start) == 0 || n(s.End) < n(s.Start) || s.TraceID != root.TraceID {
			t.Errorf("写得不对：%+v", s)
		}
		if s.ID == root.ID {
			continue
		}
		p, ok := by[s.Parent]
		if !ok || n(s.Start) < n(p.Start) || n(s.End) > n(p.End) {
			t.Errorf("%s 接不上 %s，或超出了它：%+v %+v", s.Name, p.Name, s, p)
		}
		name := s.Name
		if p.ID != root.ID {
			name = p.Name + "/" + name
		}
		names = append(names, name)
	}
	return root, names
}

func attrOf(s traceSpan, key string) string {
	for _, a := range s.Attributes {
		if a.Key == key {
			return a.Value.String + a.Value.Int
		}
	}
	return ""
}

const (
	callerTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	callerSpan  = "00f067aa0ba902b7"
)

// 调用方带了 traceparent 就接上，再传给引擎；每一步是一段，换副本重试的各有一段。
func TestTrace(t *testing.T) { // 2-K7
	g, c := newRig(t), newCollector(t)
	heads := make(chan http.Header, 10)
	var sick bool
	e := engine.New(engine.Config{Served: "dep", APIKey: engineKey, Tokens: 3, TTFT: 20 * time.Millisecond, TokenInterval: 5 * time.Millisecond})
	g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heads <- r.Header.Clone()
		if sick {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		e.ServeHTTP(w, r)
	})))
	ask := func(o ...opt) {
		t.Helper()
		if code, body, _ := g.do("POST", chatPath, `{"model":"svc","stream":true,"messages":[{"role":"user","content":"`+secretPrompt+`"}],"user":"`+secretUser+`"}`, o...); code != 200 && !sick {
			t.Fatal(code, body)
		}
	}
	on := []opt{header(headerTrace, "00-"+callerTrace+"-"+callerSpan+"-01"), header(headerTraceState, "vendor=1"), header(headerRequest, "one")}

	ask(on...) // 没有打开：原样转给引擎，不发
	if h := <-heads; h.Get(headerTrace) != "00-"+callerTrace+"-"+callerSpan+"-01" || len(c.take(g)) != 0 {
		t.Fatal(h)
	}
	g.snap.Tracing = &pb.GwTracing{Url: "http://" + c.addr + "/v1/traces", Authorization: "Basic abc"}
	g.snap.Keys[0].Name = "报表"
	g.p.Apply(g.snap)
	ask(on...)
	root, names := tree(t, c.take(g))
	if root.TraceID != callerTrace || root.Parent != callerSpan || root.State != "vendor=1" || root.Name != "POST "+chatPath || root.Status != nil {
		t.Errorf("%+v", root)
	}
	if want := []string{"auth", "route", "read", "route", "pick", "forward", "forward/connect", "forward/wait", "forward/generate"}; !slices.Equal(names, want) {
		t.Errorf("%v", names)
	}
	for k, v := range map[string]string{"yaihub.request.id": "one", "gen_ai.request.model": "svc", "yaihub.deployment": "dep", "yaihub.key.name": "报表", "http.response.status_code": "200", "gen_ai.usage.output_tokens": "3"} {
		if attrOf(root, k) != v {
			t.Errorf("%s 是 %q", k, attrOf(root, k))
		}
	}
	h := <-heads
	id, parent, sampled, ok := parseTrace(h)
	if !ok || !sampled || id != callerTrace || parent == callerSpan || !strings.Contains(c.raw.String(), `"spanId":"`+parent+`"`) || h.Get(headerTraceState) != "vendor=1" {
		t.Error("引擎收到的接不上“转发”那一段", h)
	}
	if c.heads[0].Get("Authorization") != "Basic abc" || c.heads[0].Get("Content-Type") != "application/json" {
		t.Error(c.heads[0])
	}
	for _, s := range []string{secretPrompt, secretUser, userKey, "token-"} {
		if strings.Contains(c.raw.String(), s) {
			t.Errorf("追踪里有 %q", s)
		}
	}

	// 副本连不上：写明错误代码，停在哪一步。
	r := g.replica("dep", dead)
	g.snap.Deployments[0].Replicas, sick = []*pb.GwReplica{r}, true
	g.p.Apply(g.snap)
	ask(on...)
	root, names = tree(t, c.take(g))
	if want := []string{"auth", "route", "read", "route", "pick", "forward", "forward/connect"}; !slices.Equal(names, want) || root.Status == nil || attrOf(root, "error.type") != "replica_unreachable" || attrOf(root, "yaihub.stage") != stageConnect {
		t.Errorf("%v %+v", names, root)
	}
}

// 换副本重试时，每次转发各有一段，写着是哪个副本。
func TestTraceRetry(t *testing.T) { // 2-K7
	g, c := newRig(t), newCollector(t)
	g.replica("dep", dead)
	g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })))
	g.snap.Services[0].Fallback = []*pb.GwTarget{{Deployment: "spare"}}
	g.snap.Tracing = &pb.GwTracing{Url: "http://" + c.addr + "/v1/traces", Percent: 100}
	g.engine("spare", engine.Config{Tokens: 1})
	if code, body := g.chat(); code != 200 {
		t.Fatal(code, body)
	}
	spans := c.take(g)
	_, names := tree(t, spans)
	var to []string
	for _, s := range spans {
		if s.Name == stageForward {
			to = append(to, attrOf(s, "yaihub.replica.id"))
		}
	}
	slices.Sort(to[:2])
	if !slices.Equal(to, []string{"dep-1", "dep-2", "spare-1"}) || slices.Contains(names, "wait") || slices.Contains(names, "connect") {
		t.Errorf("%v %v", to, names)
	}
}

// 排队是单独的一段。
func TestTraceQueue(t *testing.T) { // 2-K7
	g, c := newRig(t), newCollector(t)
	g.snap.Tracing = &pb.GwTracing{Url: "http://" + c.addr + "/v1/traces", Percent: 100}
	g.engine("dep", engine.Config{Tokens: 1, TTFT: 50 * time.Millisecond})
	g.snap.Deployments[0].MaxInflight = 1
	g.p.Apply(g.snap)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { g.chat() })
	}
	wg.Wait()
	n := 0
	for _, s := range c.take(g) {
		if s.Name == stageQueue {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d 个请求排了队", n)
	}
}

// 记不记：调用方带了的听它的，没带的按比例；没有密钥的、压测的不记；没抽中的告诉引擎也别记。
func TestTraceSampling(t *testing.T) { // 2-K7
	g, c := newRig(t), newCollector(t)
	heads := make(chan http.Header, 2000)
	e := engine.New(engine.Config{Served: "dep", APIKey: engineKey, Tokens: 1})
	g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { heads <- r.Header.Clone(); e.ServeHTTP(w, r) })))
	g.snap.Keys = append(g.snap.Keys, &pb.GwKey{Id: "bench", Hash: wire.HashKey("yk-bench"), Benchmark: true})
	count := func(percent float64, n int, o ...opt) int {
		t.Helper()
		g.snap.Tracing = &pb.GwTracing{Url: "http://" + c.addr + "/v1/traces", Percent: percent}
		g.p.Apply(g.snap)
		for range n {
			g.chat(o...)
		}
		roots := 0
		for _, s := range c.take(g) {
			if s.Kind == spanServer {
				roots++
			}
		}
		return roots
	}
	last := func() http.Header {
		var h http.Header
		for len(heads) > 0 {
			h = <-heads
		}
		return h
	}
	yes, no := header(headerTrace, "00-"+callerTrace+"-"+callerSpan+"-01"), header(headerTrace, "00-"+callerTrace+"-"+callerSpan+"-00")
	if n := count(0, 3, yes); n != 3 {
		t.Error("调用方要记的没有记", n)
	}
	last()
	if n, h := count(100, 3, no), last(); n != 0 || h.Get(headerTrace) != "00-"+callerTrace+"-"+callerSpan+"-00" {
		t.Error("调用方不要记的记了，或改了它的", n, h)
	}
	if n, h := count(0, 3, header(headerTraceState, "x=1")), last(); n != 0 || !strings.HasSuffix(h.Get(headerTrace), "-00") || h.Get(headerTraceState) != "" {
		t.Error(n, h)
	}
	if n := count(100, 3); n != 3 {
		t.Error(n)
	}
	if n := count(50, 400); n < 140 || n > 260 {
		t.Errorf("抽 50%%，400 个里记了 %d 个", n)
	}
	if n := count(100, 1, yes, auth("sk-wrong")) + count(100, 1, yes, auth("yk-bench")); n != 0 {
		t.Error("没有密钥的或压测的记了", n)
	}
	for _, bad := range []string{"", "x", "00-" + callerTrace + "-" + callerSpan, "00-" + strings.Repeat("0", 32) + "-" + callerSpan + "-01", "00-" + callerTrace + "-" + strings.Repeat("0", 16) + "-01", "ff-" + callerTrace + "-" + callerSpan + "-01",
		"00-" + strings.ToUpper(callerTrace) + "-" + callerSpan + "-01", "00-" + callerTrace + "-" + callerSpan + "-01-x", "00-" + callerTrace + "-" + callerSpan + "-zz"} {
		if _, _, _, ok := parseTrace(http.Header{headerTrace: {bad}}); ok {
			t.Errorf("%q 不合规", bad)
		}
	}
	if _, _, _, ok := parseTrace(http.Header{headerTrace: {"01-" + callerTrace + "-" + callerSpan + "-01-more"}}); !ok {
		t.Error("以后的版本后面可以多出内容")
	}
}

// 收集器坏了不影响请求，发不出去的计数；临时的错误会再试。
func TestTraceCollectorDown(t *testing.T) { // 2-K7
	g, c := newRig(t), newCollector(t)
	g.engine("dep", engine.Config{Tokens: 1})
	g.snap.Tracing = &pb.GwTracing{Url: "http://" + c.addr + "/v1/traces", Percent: 100}
	g.p.Apply(g.snap)
	set := func(s int) { c.mu.Lock(); c.status = s; c.mu.Unlock() }
	tr, result := g.p.tracer, func(k string) float64 { return testutil.ToFloat64(g.p.tracer.count.WithLabelValues(k)) }
	set(503)
	g.chat()
	time.AfterFunc(500*time.Millisecond, func() { set(200) })
	wait(t, "请求处理完", func() bool { return len(tr.queue) == 1 })
	if tr.send(t.Context(), [][]traceSpan{<-tr.queue}, traceTries); result(resultSent) != 1 || result(resultDropped) != 0 {
		t.Error("恢复以后没有发出去", result(resultSent), result(resultDropped))
	}
	set(400)
	g.chat()
	if c.take(g); result(resultDropped) != 1 {
		t.Error(result(resultDropped))
	}
	g.snap.Tracing.Url = "http://" + dead + "/v1/traces"
	g.p.Apply(g.snap)
	tr.queue = make(chan []traceSpan, 3)
	for range 10 {
		if code, body := g.chat(); code != 200 {
			t.Fatal(code, body)
		}
	}
	if c.take(g); result(resultDropped) != 11 {
		t.Error("连不上的和积压满了的都要计数", result(resultDropped))
	}
}

// 实时会话也接得上；外部来源收不到 traceparent。
func TestTraceSessionsAndExternal(t *testing.T) { // 2-K7
	g, c, v := newRig(t), newCollector(t), newVendor(t)
	g.engine("dep", engine.Config{Tokens: 1})
	g.snap.Tracing = &pb.GwTracing{Url: "http://" + c.addr + "/v1/traces", Percent: 100}
	g.p.Apply(g.snap)
	conn, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(g.url, "http")+"/v1/realtime?model=svc", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + userKey}}}) //nolint:bodyclose // 握手成功后由连接接管
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	if _, names := tree(t, c.take(g)); !slices.Contains(names, "forward/generate") {
		t.Error(names)
	}
	g.provider("ali", v)
	g.snap.Services[0].Targets = []*pb.GwTarget{out("ali", 1, false)}
	g.p.Apply(g.snap)
	if code, body, _ := g.do("POST", chatPath, `{"model":"svc","messages":[]}`, header(headerTraceState, "a=1")); code != 200 {
		t.Fatal(code, body)
	}
	rs, _ := v.take()
	if len(rs) != 1 || rs[0].Header.Get(headerTrace)+rs[0].Header.Get(headerTraceState) != "" {
		t.Error("编号发到了公司外面", rs)
	}
	if root, names := tree(t, c.take(g)); attrOf(root, "yaihub.deployment") != "external/ali" || !slices.Contains(names, "forward/wait") {
		t.Error(fmt.Sprint(names), root)
	}
}

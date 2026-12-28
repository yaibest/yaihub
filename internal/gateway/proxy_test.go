// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

const (
	userKey   = "yk-user"
	engineKey = "ek"
	tokenKey  = "0123456789abcdef"
)

var allPaths = []string{"/v1/chat/completions", "/v1/completions", "/v1/embeddings", "/v1/rerank", "/v1/audio/transcriptions", "/v1/audio/speech", "/v1/realtime", "/v1/images/generations", "/v1/images/edits"}

// rig 是一个网关加若干假副本。
type rig struct {
	t       *testing.T
	p       *Proxy
	url     string
	snap    *pb.GatewaySnapshot
	mu      sync.Mutex
	records []*pb.RequestRecord
	logged  []*pb.RequestLog
	clock   atomic.Int64 // 相对真实时间的偏移
	active  atomic.Int32
}

func newRig(t *testing.T) *rig {
	g := &rig{t: t, snap: &pb.GatewaySnapshot{
		Version: 1, TokenKey: []byte(tokenKey), GatewayCount: 1,
		Services: []*pb.GwService{{Name: "svc", Targets: []*pb.GwTarget{{Deployment: "dep", Weight: 100}}, CreatedUnix: 7}},
		Keys:     []*pb.GwKey{{Id: "k1", Hash: wire.HashKey(userKey)}},
	}}
	g.p = NewProxy(t.TempDir(), func(r *pb.RequestRecord) { g.mu.Lock(); g.records = append(g.records, r); g.mu.Unlock() })
	g.p.log = func(r *pb.RequestLog) { g.mu.Lock(); g.logged = append(g.logged, r); g.mu.Unlock() }
	now := func() time.Time { return time.Now().Add(time.Duration(g.clock.Load())) }
	g.p.now, g.p.bal.now = now, now
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.active.Add(1)
		defer g.active.Add(-1)
		g.p.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { s.CloseClientConnections(); s.Close(); g.p.transport.CloseIdleConnections() })
	g.url = s.URL
	return g
}

// replica 往部署里加一个副本。
func (g *rig) replica(dep, addr string) *pb.GwReplica {
	var d *pb.GwDeployment
	for _, x := range g.snap.Deployments {
		if x.Name == dep {
			d = x
		}
	}
	if d == nil {
		d = &pb.GwDeployment{Name: dep}
		g.snap.Deployments = append(g.snap.Deployments, d)
	}
	r := &pb.GwReplica{Id: fmt.Sprintf("%s-%d", dep, len(d.Replicas)+1), Index: int32(len(d.Replicas) + 1), Endpoints: []string{addr}, EngineKey: engineKey, State: "ready", Paths: allPaths}
	d.Replicas = append(d.Replicas, r)
	g.p.Apply(g.snap)
	return r
}

func serve(t *testing.T, h http.Handler) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(func() { s.CloseClientConnections(); s.Close() })
	return strings.TrimPrefix(s.URL, "http://")
}

func (g *rig) engine(dep string, c engine.Config) *engine.Engine {
	c.Served, c.APIKey = dep, engineKey
	e := engine.New(c)
	g.replica(dep, serve(g.t, e))
	return e
}

// dead 是一个连不上的地址。不能借一个空闲端口再放掉：可能被后面起的假引擎拿走，反而连得上。
const dead = "127.0.0.1:1"

type opt func(*http.Request)

func header(k, v string) opt { return func(r *http.Request) { r.Header.Set(k, v) } }
func auth(k string) opt      { return header("Authorization", "Bearer "+k) }

func (g *rig) open(ctx context.Context, method, path, body string, opts ...opt) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, g.url+path, strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+userKey)
	req.Header.Set("Content-Type", "application/json")
	for _, o := range opts {
		o(req)
	}
	return http.DefaultClient.Do(req)
}

func (g *rig) do(method, path, body string, opts ...opt) (int, string, http.Header) {
	g.t.Helper()
	r, err := g.open(g.t.Context(), method, path, body, opts...)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		b = append(b, "\n!"+err.Error()...)
	}
	return r.StatusCode, string(b), r.Header
}

func (g *rig) chat(opts ...opt) (int, string) {
	g.t.Helper()
	c, b, _ := g.do("POST", "/v1/chat/completions", `{"model":"svc","messages":[]}`, opts...)
	return c, b
}

func code(body string) string {
	var e struct {
		Error struct{ Code, Message string }
	}
	_ = json.Unmarshal([]byte(body), &e)
	if e.Error.Message == "" {
		return ""
	}
	return e.Error.Code
}

func wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("等不到：" + what)
}

// last 返回最后一条用量记录。记录在响应发完之后才写，所以先等请求处理完。
func (g *rig) last() *pb.RequestRecord {
	g.t.Helper()
	wait(g.t, "请求处理完", func() bool { return g.active.Load() == 0 })
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.records[len(g.records)-1]
}

func (g *rig) count() int { g.mu.Lock(); defer g.mu.Unlock(); return len(g.records) }

// 每个标准接口都能识别服务名、改写成部署名，并带上引擎密钥。
func TestEndpoints(t *testing.T) {
	g := newRig(t)
	var seen atomic.Pointer[http.Request]
	g.engine("dep", engine.Config{Tokens: 3, OnRequest: func(r *http.Request, _ []byte) { seen.Store(r) }})
	for _, p := range allPaths[:6] {
		body, opts := `{"model":"svc","input":"x","documents":["a"]}`, []opt{header("X-Request-Id", "r1"), header("Cookie", "a=b"), header("X-Api-Key", "x")}
		if p == "/v1/audio/transcriptions" {
			var boundary string
			body, boundary = form(t, [][2]string{{"file", "a.wav"}, {"model", "svc"}}, []byte("RIFF"))
			opts = append(opts, header("Content-Type", "multipart/form-data; boundary="+boundary))
		}
		c, b, h := g.do("POST", p, body, opts...)
		if c != 200 {
			t.Errorf("%s：%d %s", p, c, b)
			continue
		}
		in := seen.Load().Header
		if in.Get("Authorization") != "Bearer "+engineKey || in.Get("X-Request-Id") != "r1" {
			t.Errorf("%s：引擎收到的请求头不对：%v", p, in)
		}
		for _, k := range []string{"Cookie", "X-Api-Key"} {
			if in.Get(k) != "" {
				t.Errorf("%s 不应传给引擎", k)
			}
		}
		if h.Get(headerReplica) != "" {
			t.Error("普通密钥不应看到副本信息")
		}
	}
	if r := g.last(); r.KeyId != "k1" || r.Service != "svc" || r.Deployment != "dep" || r.ReplicaId != "dep-1" || r.Status != 200 || r.LatencyMs <= 0 || r.TtftMs != 0 { // 非流式没有首 token
		t.Errorf("%+v", r)
	}
	c, b, _ := g.do("GET", "/v1/models", "")
	if c != 200 || !strings.Contains(b, `"id":"svc","object":"model","created":7,"owned_by":"yaihub"`) {
		t.Errorf("%d %s", c, b)
	}
	if c, b, _ := g.do("GET", "/v1/models/svc", ""); c != 200 || !strings.Contains(b, `"id":"svc"`) {
		t.Errorf("%d %s", c, b)
	}
	if c, _, _ := g.do("GET", "/v1/models/nope", ""); c != 404 {
		t.Error(c)
	}
}

// 引擎的管理接口和任何绕过白名单的写法都到不了引擎。
func TestAllowList(t *testing.T) {
	g := newRig(t)
	var hits atomic.Int32
	r := g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1); w.WriteHeader(200) })))
	r.Paths = []string{"/v1/chat/completions", "/v1/score"}
	g.p.Apply(g.snap)
	host := strings.TrimPrefix(g.url, "http://")
	for _, p := range []string{"/flush_cache", "/reset_prefix_cache", "/load_lora_adapter", "/v1/load_lora_adapter", "/metrics", "/health", "/", "/v1/chat/completions/", "//v1/chat/completions", "/v1/x/../chat/completions", "/v1/%63hat/completions", "/v1/chat%2fcompletions", "/v1/chat/completions%2f..%2f..%2fflush_cache", "/v1/chat/completions;x", `/v1/chat/completions\..`, "/V1/chat/completions"} {
		c, err := net.Dial("tcp", host)
		if err != nil {
			t.Fatal(err)
		}
		body := `{"model":"svc"}`
		_, _ = fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\nConnection: close\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", p, userKey, len(body), body)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil || (resp.StatusCode != 404 && resp.StatusCode != 400) {
			t.Errorf("%s：%v %v", p, resp, err)
		}
		_ = c.Close()
	}
	if hits.Load() != 0 {
		t.Fatalf("有 %d 个请求到了引擎", hits.Load())
	}
	// 标准接口但引擎版本没有声明。
	if c, b, _ := g.do("POST", "/v1/embeddings", `{"model":"svc"}`); c != 404 || code(b) != "endpoint_not_supported" {
		t.Errorf("%d %s", c, b)
	}
	// 引擎版本声明过的非标准接口。
	if c, _, _ := g.do("POST", "/v1/score", `{"model":"svc"}`); c != 200 || hits.Load() != 1 {
		t.Error(c)
	}
	if c, _, _ := g.do("DELETE", "/v1/chat/completions", ""); c != 405 {
		t.Error(c)
	}
}

func TestAuth(t *testing.T) {
	g := newRig(t)
	g.engine("dep", engine.Config{})
	g.engine("dep2", engine.Config{})
	g.snap.Services = append(g.snap.Services, &pb.GwService{Name: "svc2", Targets: []*pb.GwTarget{{Deployment: "dep2", Weight: 1}}})
	g.snap.Keys = append(g.snap.Keys, &pb.GwKey{Id: "limited", Hash: wire.HashKey("yk-l"), Services: []string{"svc2"}}, &pb.GwKey{Id: "old", Hash: wire.HashKey("yk-old"), ExpiresUnix: time.Now().Add(time.Minute).Unix()})
	g.p.Apply(g.snap)
	for want, o := range map[string]opt{"missing_api_key": header("Authorization", ""), "invalid_api_key": auth("yk-x")} {
		if c, b := g.chat(o); c != 401 || code(b) != want {
			t.Errorf("%d %s", c, b)
		}
	}
	if c, b := g.chat(auth("yk-l")); c != 404 || code(b) != "model_not_found" {
		t.Errorf("限定服务：%d %s", c, b)
	}
	if _, b, _ := g.do("GET", "/v1/models", "", auth("yk-l")); strings.Contains(b, `"svc"`) || !strings.Contains(b, `"svc2"`) {
		t.Error(b)
	}
	if c, _ := g.chat(auth("yk-old")); c != 200 {
		t.Error("还没过期")
	}
	g.clock.Store(int64(2 * time.Minute))
	if c, b := g.chat(auth("yk-old")); c != 401 || code(b) != "expired_api_key" {
		t.Errorf("%d %s", c, b)
	}
	r, err := http.Get(g.url + "/healthz")
	if err != nil || r.StatusCode != 200 {
		t.Error("健康检查不需要密钥")
	}
	_ = r.Body.Close()
}

// person 是体验页里某个人的身份证明。不给项目时能用全部项目的服务。
func person(name string, projects ...string) string {
	return wire.SignPerson([]byte(tokenKey), wire.Person{Name: name, Projects: projects, Expires: time.Now().Add(time.Minute).Unix()})
}

// 体验页的请求算在本人头上：只能用自己项目的服务，记录里是本人，遵守服务所属项目的上限。
func TestPerson(t *testing.T) {
	g := newRig(t)
	g.engine("dep", engine.Config{Tokens: 3})
	g.snap.Services[0].Project = "p"
	g.snap.Services = append(g.snap.Services, &pb.GwService{Name: "别处", Project: "q", Targets: g.snap.Services[0].Targets})
	g.snap.Projects = []*pb.GwProject{{Name: "p", Rpm: 2, MaxSessions: 1}, {Name: "q"}}
	g.p.Apply(g.snap)
	wang := auth(person("小王", "p"))
	c, b, h := g.do("POST", "/v1/completions", `{"model":"svc"}`, wang)
	if c != 200 || h.Get(headerReplica) != "dep/1" || h.Get("X-Ratelimit-Limit-Requests") != "2" || g.last().KeyId != "playground/小王" {
		t.Errorf("%d %s %v %v", c, b, h, g.last())
	}
	if c, b, _ := g.do("POST", "/v1/completions", `{"model":"别处"}`, wang); c != 404 || !strings.Contains(b, "不在它所属的项目") {
		t.Errorf("%d %s", c, b)
	}
	if _, b, _ := g.do("GET", "/v1/models", "", wang); !strings.Contains(b, `"svc"`) || strings.Contains(b, "别处") {
		t.Error(b)
	}
	if c, b := g.chat(auth(person("管理员"))); c != 200 {
		t.Errorf("%d %s", c, b)
	}
	if c, b := g.chat(auth(person("管理员"))); c != 429 || !strings.Contains(b, "项目 p") {
		t.Errorf("项目的上限对体验页也有效：%d %s", c, b)
	}
	if c, b, _ := g.do("POST", "/v1/completions", `{"model":"别处"}`, auth(person("管理员"))); c != 200 {
		t.Errorf("%d %s", c, b)
	}
	none := wire.SignPerson([]byte(tokenKey), wire.Person{Name: "新人", Projects: []string{}, Expires: time.Now().Add(time.Minute).Unix()})
	if c, b := g.chat(auth(none)); c != 404 {
		t.Errorf("没有加入项目的人什么都不能用：%d %s", c, b)
	}
	forged := wire.SignPerson([]byte("别的密钥"), wire.Person{Name: "小王", Expires: time.Now().Add(time.Minute).Unix()})
	if c, b := g.chat(auth(forged)); c != 401 || code(b) != "invalid_person" {
		t.Errorf("%d %s", c, b)
	}
	g.clock.Store(int64(2 * time.Minute))
	if c, b := g.chat(wang); c != 401 || code(b) != "invalid_person" {
		t.Errorf("过期后应失效：%d %s", c, b)
	}
}

// 体验页的实时会话也占项目的会话数。
func TestPersonSession(t *testing.T) {
	g := newRig(t)
	g.engine("dep", engine.Config{})
	g.snap.Services[0].Project = "p"
	g.snap.Projects = []*pb.GwProject{{Name: "p", MaxSessions: 1}}
	g.p.Apply(g.snap)
	ws, r, err := g.dialWS("?model=svc", withKey(person("小王", "p")))
	if err != nil || r.Header.Get(headerReplica) != "dep/1" {
		t.Fatal(err, r)
	}
	if _, r, err := g.dialWS("?model=svc", withKey(person("小李", "p"))); err == nil || r.StatusCode != 429 {
		t.Fatal(err, r)
	}
	_ = ws.CloseNow()
	wait(t, "名额放掉", func() bool {
		ws, _, err := g.dialWS("?model=svc", withKey(person("小李", "p")))
		if err == nil {
			_ = ws.CloseNow()
		}
		return err == nil
	})
}

func TestNotReady(t *testing.T) {
	p := NewProxy(t.TempDir(), nil)
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), "POST", "/v1/completions", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer x")
	p.ServeHTTP(w, r)
	if w.Code != 503 || code(w.Body.String()) != "not_ready" {
		t.Fatal(w.Code, w.Body)
	}
}

func TestWeights(t *testing.T) {
	b := newBalancer()
	mk := func(name, state string) *pb.GwDeployment {
		return &pb.GwDeployment{Name: name, Replicas: []*pb.GwReplica{{Id: name, Endpoints: []string{"x:1"}, State: state, Paths: []string{"/p"}}}}
	}
	b.update([]*pb.GwDeployment{mk("a", "ready"), mk("b", "ready"), mk("c", "ready"), mk("d", "draining")}, fleet{all: 1})
	got := map[string]int{}
	for range 10000 {
		l, err := b.pick(choice{targets: []target{{deployment: "a", weight: 90}, {deployment: "b", weight: 10}, {deployment: "c", weight: 0}, {deployment: "d", weight: 500}, {deployment: "没有", weight: 9}}, path: "/p"})
		if err != nil {
			t.Fatal(err)
		}
		got[l.deployment]++
		l.release()
	}
	if got["b"] < 800 || got["b"] > 1200 || got["c"]+got["d"] > 0 {
		t.Fatal(got)
	}
}

func TestLeastInflight(t *testing.T) {
	g := newRig(t)
	es := []*engine.Engine{g.engine("dep", engine.Config{TTFT: time.Hour}), g.engine("dep", engine.Config{TTFT: time.Hour}), g.engine("dep", engine.Config{TTFT: time.Hour})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for i := range 9 {
		go func() {
			if r, err := g.open(ctx, "POST", "/v1/completions", `{"model":"svc"}`); err == nil {
				_ = r.Body.Close()
			}
		}()
		wait(t, "请求到达", func() bool { return es[0].Running()+es[1].Running()+es[2].Running() == i+1 })
	}
	for i, e := range es {
		if e.Running() != 3 {
			t.Errorf("副本 %d 有 %d 个在途请求", i+1, e.Running())
		}
	}
	in, _ := g.p.bal.stats()
	if in["dep-1"] != 3 || in["dep-2"] != 3 {
		t.Error(in)
	}
	// 调用方断开，引擎立刻停止生成。
	start := time.Now()
	cancel()
	wait(t, "引擎停止生成", func() bool { return es[0].Running()+es[1].Running()+es[2].Running() == 0 })
	if d := time.Since(start); d > time.Second {
		t.Errorf("用了 %s", d)
	}
	wait(t, "记录用量", func() bool { return g.count() == 9 })
	if g.last().Status != statusClientClosed {
		t.Error(g.last())
	}
	if in, ejected := g.p.bal.stats(); len(in)+len(ejected) != 0 {
		t.Errorf("调用方断开不应影响副本：%v %v", in, ejected)
	}
}

// 连接失败和 503 换副本重试；摘除 10 秒后放一个探测请求，成功即恢复。
func TestEjectAndRetry(t *testing.T) {
	for _, kind := range []string{"连接失败", "503"} {
		t.Run(kind, func(t *testing.T) {
			g := newRig(t)
			var bad *engine.Engine
			if kind == "503" {
				bad = g.engine("dep", engine.Config{})
				bad.SetBusy(true)
			} else {
				g.replica("dep", dead)
			}
			g.engine("dep", engine.Config{})
			for range 20 {
				if c, b := g.chat(); c != 200 {
					t.Fatalf("%d %s", c, b)
				}
			}
			if _, ejected := g.p.bal.stats(); len(ejected) != 1 || ejected[0] != "dep-1" {
				t.Fatal(ejected)
			}
			if kind != "503" {
				return
			}
			targets := []target{{deployment: "dep", weight: 1}}
			g.clock.Store(int64(ejectFor + time.Second))
			probe, err := g.p.bal.pick(choice{targets: targets, path: "/v1/completions", only: "dep-1"})
			if err != nil || !probe.probe {
				t.Fatal("到期后应放一个探测请求")
			}
			if _, err := g.p.bal.pick(choice{targets: targets, path: "/v1/completions", only: "dep-1"}); err == nil {
				t.Fatal("同一时间只放一个探测请求")
			}
			probe.release()
			bad.SetBusy(false)
			wait(t, "恢复", func() bool { g.chat(); _, e := g.p.bal.stats(); return len(e) == 0 })
		})
	}
}

func TestRetryLimits(t *testing.T) {
	var hits atomic.Int32
	status := atomic.Int32{}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		if s := status.Load(); s > 0 {
			w.WriteHeader(int(s))
			_, _ = io.WriteString(w, "原样")
			return
		}
		panic(http.ErrAbortHandler) // 收下请求后断开
	})
	for _, c := range []struct {
		status, hits, want int
		code               string
	}{{503, 3, 503, ""}, {400, 1, 400, ""}, {500, 1, 500, ""}, {502, 1, 502, ""}, {0, 1, 502, "replica_disconnected"}} {
		g := newRig(t)
		for range 5 {
			g.replica("dep", serve(t, h))
		}
		hits.Store(0)
		status.Store(int32(c.status))
		got, b := g.chat()
		if got != c.want || int(hits.Load()) != c.hits || code(b) != c.code || (c.code == "" && b != "原样") {
			t.Errorf("%d：得到 %d，转发 %d 次，%s", c.status, got, hits.Load(), b)
		}
	}
	g := newRig(t)
	for range 5 {
		g.replica("dep", dead)
	}
	if c, b := g.chat(); c != 502 || code(b) != "replica_unreachable" {
		t.Errorf("%d %s", c, b)
	}
	if _, e := g.p.bal.stats(); len(e) != 3 {
		t.Errorf("最多重试 2 次，摘除了 %v", e)
	}
	g.chat()
	if c, b := g.chat(); c != 503 || code(b) != "no_available_replica" {
		t.Errorf("%d %s", c, b)
	}
}

// 主部署不可用时，重试能落到同一服务的另一个部署上，模型名随之改变。
func TestRetryOtherDeployment(t *testing.T) {
	g := newRig(t)
	g.replica("dep", dead)
	g.engine("dep2", engine.Config{})
	g.snap.Services[0].Targets = []*pb.GwTarget{{Deployment: "dep", Weight: 99}, {Deployment: "dep2", Weight: 1}}
	g.p.Apply(g.snap)
	if c, b := g.chat(); c != 200 || g.last().Deployment != "dep2" {
		t.Fatalf("%d %s", c, b)
	}
}

func TestDrainAndRemove(t *testing.T) {
	g := newRig(t)
	g.engine("dep", engine.Config{Tokens: 20, TokenInterval: 20 * time.Millisecond})
	r, err := g.open(t.Context(), "POST", "/v1/chat/completions", `{"model":"svc","stream":true}`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	g.snap.Deployments[0].Replicas[0].State = "draining"
	g.p.Apply(g.snap)
	if c, _ := g.chat(); c != 503 {
		t.Error("排空中的副本不应收到新请求")
	}
	g.snap.Deployments = nil
	g.p.Apply(g.snap)
	if in, _ := g.p.bal.stats(); in["dep-1"] != 1 {
		t.Error("仍要上报进行中的请求")
	}
	b, err := io.ReadAll(r.Body)
	if err != nil || !strings.HasSuffix(string(b), evDone) {
		t.Errorf("进行中的请求应正常结束：%v", err)
	}
	wait(t, "清理", func() bool { in, _ := g.p.bal.stats(); return len(in) == 0 })
	if len(g.p.bal.replicas) != 0 {
		t.Error("用完的副本应清掉")
	}
}

var volatile = regexp.MustCompile(`"(id|created)":("[^"]*"|\d+)`)

// 调用方看到的流与直连引擎逐字节相同，网关仍能得到用量。
func TestStreamIdentical(t *testing.T) {
	g := newRig(t)
	e := engine.New(engine.Config{Served: "dep", APIKey: engineKey, Tokens: 5})
	addr := serve(t, e)
	g.replica("dep", addr)
	for _, path := range allPaths[:2] {
		for _, options := range []string{``, `,"stream_options":{"include_usage":false}`, `,"stream_options":{"include_usage":true}`} {
			body := func(m string) string { return `{"model":"` + m + `","stream":true` + options + `}` }
			req, _ := http.NewRequestWithContext(t.Context(), "POST", "http://"+addr+path, strings.NewReader(body("dep")))
			req.Header.Set("Authorization", "Bearer "+engineKey)
			r, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			direct, _ := io.ReadAll(r.Body)
			_ = r.Body.Close()
			_, via, h := g.do("POST", path, body("svc"))
			norm := func(s string) string { return volatile.ReplaceAllString(s, `"$1":0`) }
			if norm(via) != norm(string(direct)) {
				t.Errorf("%s %s\n%s\n应为\n%s", path, options, via, direct)
			}
			if strings.Contains(via, `"usage"`) != strings.Contains(options, "true") || h.Get("Content-Type") != r.Header.Get("Content-Type") {
				t.Error(via, h)
			}
			wait(t, "记录", func() bool { return g.count() > 0 })
			if x := g.last(); x.OutputTokens != 5 || x.InputTokens < 1 || !x.Stream || x.TtftMs <= 0 || x.TtftMs >= x.LatencyMs {
				t.Errorf("%+v", x)
			}
		}
	}
}

// 流式内容逐块到达，不被攒着。
func TestStreamNotBuffered(t *testing.T) {
	g := newRig(t)
	next := make(chan struct{})
	g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for range 3 {
			_, _ = io.WriteString(w, evHead)
			w.(http.Flusher).Flush()
			<-next
		}
	})))
	r, err := g.open(t.Context(), "POST", "/v1/completions", `{"model":"svc","stream":true}`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	b := make([]byte, len(evHead))
	for range 3 {
		if _, err := io.ReadFull(r.Body, b); err != nil || string(b) != evHead {
			t.Fatal(err)
		}
		next <- struct{}{}
	}
}

func TestTimeouts(t *testing.T) {
	g := newRig(t)
	s := g.snap.Services[0]
	s.StreamIdleMs, s.RequestTimeoutMs = 300, 600
	e := g.engine("dep", engine.Config{Tokens: 50, TokenInterval: 20 * time.Millisecond})
	// 流式：总时长约 1 秒，超过两个时限，但一直有内容，不应断开。
	if c, b, _ := g.do("POST", "/v1/chat/completions", `{"model":"svc","stream":true}`); c != 200 || !strings.HasSuffix(b, evDone) {
		t.Fatalf("%d %s", c, b)
	}
	if c, b, _ := g.do("POST", "/v1/chat/completions", `{"model":"svc"}`); c != 504 || code(b) != "request_timeout" {
		t.Errorf("%d %s", c, b)
	}
	wait(t, "引擎停止", func() bool { return e.Running() == 0 })
	r, err := g.open(t.Context(), "POST", "/v1/chat/completions", `{"model":"svc","stream":true}`)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadFull(r.Body, make([]byte, 100))
	e.SetHang(true)
	b, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err == nil || !strings.Contains(string(b), "stream_idle_timeout") {
		t.Errorf("应收到错误事件并异常断开：%v %s", err, b)
	}
	wait(t, "记录", func() bool { return g.last().Status == 504 })
	if c, b, _ := g.do("POST", "/v1/chat/completions", `{"model":"svc","stream":true}`); c != 504 || code(b) != "stream_idle_timeout" {
		t.Errorf("首块也受间隔限制：%d %s", c, b)
	}
	if _, ejected := g.p.bal.stats(); len(ejected) != 0 {
		t.Error("超时不等于副本不可用")
	}
}

// 返回到一半断开：不重试，把错误传给调用方。
func TestBrokenStream(t *testing.T) {
	g := newRig(t)
	var hits atomic.Int32
	for range 2 {
		g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, evHead)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		})))
	}
	c, b, _ := g.do("POST", "/v1/completions", `{"model":"svc","stream":true}`)
	if c != 200 || !strings.HasPrefix(b, evHead) || !strings.Contains(b, "replica_disconnected") || !strings.Contains(b, "\n!") || hits.Load() != 1 {
		t.Errorf("%d %d %s", c, hits.Load(), b)
	}
	if g.last().Status != 502 {
		t.Error(g.last())
	}
}

func TestMaxInflight(t *testing.T) {
	g := newRig(t)
	g.snap.Keys[0].MaxInflight, g.snap.GatewayCount = 4, 2
	e := g.engine("dep", engine.Config{TTFT: time.Hour})
	ctx, cancel := context.WithCancel(t.Context())
	for i := range 2 {
		go func() {
			if r, err := g.open(ctx, "POST", "/v1/completions", `{"model":"svc"}`); err == nil {
				_ = r.Body.Close()
			}
		}()
		wait(t, "到达", func() bool { return e.Running() == i+1 })
	}
	c, b, h := g.do("POST", "/v1/completions", `{"model":"svc"}`)
	if c != 429 || code(b) != "max_inflight_exceeded" || h.Get("Retry-After") == "" || !strings.Contains(b, "上限 4") {
		t.Errorf("%d %s", c, b)
	}
	if c, _, _ := g.do("GET", "/v1/models", ""); c != 200 {
		t.Error("列出服务不占名额")
	}
	cancel()
	wait(t, "释放", func() bool { return g.held() == 0 })
}

func TestBadRequests(t *testing.T) {
	g := newRig(t)
	g.engine("dep", engine.Config{})
	for _, c := range []struct {
		body, contentType string
		status            int
	}{
		{`{"model":`, "application/json", 400}, {`{"x":1}`, "application/json", 400}, {`{"model":"没有"}`, "application/json", 404},
		{`x`, "text/plain", 415}, {`x`, "multipart/form-data; boundary=b", 400}, {`{"model":"svc"}`, "", 200},
	} {
		got, b, _ := g.do("POST", "/v1/completions", c.body, header("Content-Type", c.contentType))
		if got != c.status || (got != 200 && code(b) == "") {
			t.Errorf("%q：%d %s", c.body, got, b)
		}
	}
	if c, b, _ := g.do("POST", "/v1/completions", `{"model":"svc","prompt":"`+strings.Repeat("x", maxJSONBody)+`"}`); c != 413 {
		t.Errorf("%d %.200s", c, b)
	}
}

func (g *rig) ws(query string, opts ...opt) (*websocket.Conn, *http.Response, error) {
	req, _ := http.NewRequestWithContext(g.t.Context(), "GET", "/", nil)
	auth(userKey)(req)
	for _, o := range opts {
		o(req)
	}
	return websocket.Dial(g.t.Context(), g.url+"/v1/realtime"+query, &websocket.DialOptions{HTTPHeader: req.Header, Subprotocols: []string{"realtime"}})
}

func TestWebSocket(t *testing.T) {
	g := newRig(t)
	g.replica("dep", dead) // 建连时也会换副本
	e := g.engine("dep", engine.Config{})
	c, _, err := g.ws("?model=svc")
	if err != nil {
		t.Fatal(err)
	}
	if c.Subprotocol() != "realtime" {
		t.Error("子协议应透传")
	}
	if in, _ := g.p.bal.stats(); in["dep-2"] != 1 {
		t.Error("应计入在途请求", in)
	}
	audio := bytes.Repeat([]byte{1, 2, 3}, 40000)
	_ = c.Write(t.Context(), websocket.MessageBinary, audio)
	_ = c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"session.update","model":"svc"}`))
	_ = c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"input_audio_buffer.append","audio":"AAAA"}`))
	_ = c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"input_audio_buffer.commit","final":true}`))
	c.SetReadLimit(-1)
	for i, want := range []string{"session.created", "", "transcription.delta", "transcription.done"} {
		k, b, err := c.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 && (k != websocket.MessageBinary || !bytes.Equal(b, audio)) || !strings.Contains(string(b), want) {
			t.Errorf("第 %d 条：%.200s", i+1, b)
		}
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	wait(t, "引擎侧断开", func() bool { return e.Running() == 0 })
	wait(t, "释放", func() bool { in, _ := g.p.bal.stats(); return len(in) == 0 })
	wait(t, "记录", func() bool { return g.count() == 1 })

	for q, want := range map[string]int{"": 400, "?model=x": 404} {
		if _, r, err := g.ws(q); err == nil || r.StatusCode != want {
			t.Errorf("%q：%v", q, r)
		}
	}
	if _, r, err := g.ws("?model=svc", auth("x")); err == nil || r.StatusCode != 401 {
		t.Error(r)
	}
}

// 引擎用什么关闭码，调用方就收到什么。
func TestWebSocketClose(t *testing.T) {
	g := newRig(t)
	g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := websocket.Accept(w, r, nil); err == nil {
			_ = c.Close(4001, "会话到期")
		}
	})))
	c, _, err := g.ws("?model=svc")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Read(t.Context()); websocket.CloseStatus(err) != 4001 {
		t.Fatal(err)
	}
	h := newRig(t)
	h.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) })))
	if _, r, err := h.ws("?model=svc"); err == nil || r.StatusCode != 403 {
		t.Error("握手被拒绝应原样返回", r)
	}
}

// 各种长度的帧都要原样通过，只有会话设置被改写。
func TestPumpFrames(t *testing.T) {
	key := []byte{1, 2, 3, 4}
	frame := func(op byte, s string) []byte {
		f := textFrame([]byte(s), [4]byte(key))
		f[0] = op
		return f
	}
	var in, want bytes.Buffer
	add := func(op byte, a, b string) { in.Write(frame(op, a)); want.Write(frame(op, b)) }
	for _, n := range []int{0, 1, 125, 126, 16<<10 - 6, 16 << 10, 65535, 65536, 200_000} {
		s := strings.Repeat("x", n)
		add(0x82, s, s) // 二进制
		add(0x81, s, s) // 文本
	}
	in.Write(frame(0x01, `{"type":"session.`)) // 分片拼成一帧，中间可以夹着控制帧
	in.Write(frame(0x89, "ping"))
	in.Write(frame(0x00, `update","model"`))
	in.Write(frame(0x80, `:"svc"}`))
	want.Write(frame(0x89, "ping"))
	want.Write(frame(0x81, `{"type":"session.update","model":"deployment-long-name"}`))
	for _, op := range []byte{0x02, 0x00, 0x80} { // 二进制的分片原样通过
		add(op, `"svc"`, `"svc"`)
	}
	add(0x89, "ping", "ping")
	pad := strings.Repeat("y", 120)
	add(0x81, `{"type":"session.update","p":"`+pad+`","model":"svc"}`, `{"type":"session.update","p":"`+pad+`","model":"deployment-long-name"}`)
	add(0x81, `{"type":"session.update","model":"其他"}`, `{"type":"session.update","model":"其他"}`)
	add(0x81, `{"type":"x","text":"session.update","model":"svc"}`, `{"type":"x","text":"session.update","model":"svc"}`)
	var out bytes.Buffer
	err := pumpFrames(&out, bufio.NewReader(&in), func(b []byte) ([]byte, error) { return rewriteSession(b, "svc", "deployment-long-name"), nil }, func() {})
	if err != io.EOF || !bytes.Equal(out.Bytes(), want.Bytes()) {
		t.Fatal(err, out.Len(), want.Len())
	}
}

// 太长的和没有掩码的文本消息要断开；声明很长但没发来的，不预先占内存。
func TestPumpFramesRefuses(t *testing.T) {
	same := func(b []byte) ([]byte, error) { return b, nil }
	long := append([]byte{0x81, 0xff}, binary.BigEndian.AppendUint64(nil, wsMaxText+1)...)
	var refused *wsRefused
	if err := pumpFrames(io.Discard, bufio.NewReader(bytes.NewReader(append(long, 1, 2, 3, 4))), same, func() {}); !errors.As(err, &refused) || refused.code != wsTooLarge {
		t.Error("过长的消息", err)
	}
	if err := pumpFrames(io.Discard, bufio.NewReader(strings.NewReader("\x81\x02hi")), same, func() {}); err == nil || err == io.EOF {
		t.Error("没有掩码", err)
	}
}

// held 返回限流器里还没归还的在途名额。
func (g *rig) held() (n int64) {
	g.p.limits.mu.Lock()
	defer g.p.limits.mu.Unlock()
	for _, c := range g.p.limits.counters {
		n += c.own.inflight
	}
	return n
}

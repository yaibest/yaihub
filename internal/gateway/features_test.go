// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

// ---------- 限流 ----------

func TestLimits(t *testing.T) {
	g := newRig(t)
	g.engine("dep", engine.Config{Tokens: 10})
	at := time.Now().Truncate(time.Minute).Add(70 * time.Second) // 固定在一分钟的中间
	g.p.limits.now = func() time.Time { return at.Add(time.Duration(g.clock.Load())) }
	k := g.snap.Keys[0]
	k.Rpm, k.Project = 3, "p"
	g.snap.Projects = []*pb.GwProject{{Name: "p", Tpm: 30}}
	g.p.Apply(g.snap)
	const body = `{"model":"svc","messages":[]}`
	c, b, h := g.do("POST", "/v1/chat/completions", body)
	if c != 200 || h.Get("X-Ratelimit-Limit-Requests") != "3" || h.Get("X-Ratelimit-Remaining-Requests") != "2" || h.Get("X-Ratelimit-Limit-Tokens") != "30" || !strings.HasSuffix(h.Get("X-Ratelimit-Reset-Requests"), "s") {
		t.Fatalf("%d %s %v", c, b, h)
	}
	// 每个请求 11 个 token，三个之后超过 30。
	g.do("POST", "/v1/chat/completions", body)
	g.do("POST", "/v1/chat/completions", body)
	if c, b, h = g.do("POST", "/v1/chat/completions", body); c != 429 || code(b) != "rate_limit_exceeded" || h.Get("Retry-After") == "" || !strings.Contains(b, "这个 API 密钥") {
		t.Fatalf("%d %s", c, b)
	}
	k.Rpm = 0
	g.p.Apply(g.snap)
	if c, b, _ = g.do("POST", "/v1/chat/completions", body); c != 429 || !strings.Contains(b, "项目 p") {
		t.Fatalf("%d %s", c, b)
	}
	g.clock.Store(int64(time.Minute))
	if c, b := g.chat(); c != 200 {
		t.Fatalf("下一分钟应恢复：%d %s", c, b)
	}
}

// 没有控制面的共享计数时，每个网关用平分的份额。
func TestLimitsOffline(t *testing.T) {
	l := newLimiter()
	q := []quota{{subject: "key/a", rpm: 10}}
	got := 0
	for range 20 {
		if tk, _, e := l.enter(t.Context(), q, takeRequest, fleet{all: 2}); e == nil {
			got++
			tk.done(0)
			tk.done(0)
		}
	}
	if got != 5 {
		t.Fatal(got)
	}
	// 连上之后按总数算。
	s := &pb.GatewayStats{}
	if !l.report(s) || !s.LimitsFull || s.Limits[0].Requests != 5 {
		t.Fatal(s)
	}
	l.receive(&pb.LimitShare{Seq: s.LimitsSeq, Others: []*pb.LimitCount{{Subject: "key/a", Minute: time.Now().Unix() / 60, Requests: 4}}})
	go func() { // 假控制面：收到上报就应答
		for {
			select {
			case <-t.Context().Done():
				return
			case <-l.kick:
				s := &pb.GatewayStats{}
				if l.report(s) {
					l.receive(&pb.LimitShare{Seq: s.LimitsSeq})
				}
			}
		}
	}()
	if _, _, e := l.enter(t.Context(), q, takeRequest, fleet{all: 2}); e != nil {
		t.Fatal("还剩 1 个：", e)
	}
	if _, _, e := l.enter(t.Context(), q, takeRequest, fleet{all: 2}); e == nil {
		t.Fatal("5+4+1 已到上限")
	}
	l.disconnected()
	if _, _, e := l.enter(t.Context(), q, takeRequest, fleet{all: 2}); e == nil {
		t.Fatal("断开后本地已超过 5")
	}
}

// ---------- 实时会话 ----------

func (g *rig) dialWS(query string, opts *websocket.DialOptions) (*websocket.Conn, *http.Response, error) {
	return websocket.Dial(g.t.Context(), "ws"+strings.TrimPrefix(g.url, "http")+"/v1/realtime"+query, opts)
}

func withKey(k string) *websocket.DialOptions {
	return &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + k}}}
}

func TestSessionBalanceAndLimit(t *testing.T) {
	g := newRig(t)
	g.engine("dep", engine.Config{})
	g.engine("dep", engine.Config{})
	for _, r := range g.snap.Deployments[0].Replicas {
		r.MaxSessions = 2
	}
	g.p.Apply(g.snap)
	var open []*websocket.Conn
	for i := range 4 {
		c, _, err := g.dialWS("?model=svc", withKey(userKey))
		if err != nil {
			t.Fatal(i, err)
		}
		defer func() { _ = c.CloseNow() }()
		open = append(open, c)
		reps, svcs := map[string]int32{}, map[string]int32{}
		wait(t, "会话登记", func() bool { reps, svcs = g.p.sessions.counts(); return int(svcs["svc"]) == i+1 })
		if d := reps["dep-1"] - reps["dep-2"]; d > 1 || d < -1 {
			t.Fatal("没有平均分配", reps)
		}
	}
	start := time.Now()
	_, resp, err := g.dialWS("?model=svc", withKey(userKey))
	if err == nil || resp == nil || resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatal(resp, err)
	}
	if b, _ := io.ReadAll(resp.Body); code(string(b)) != "sessions_full" || time.Since(start) > 2*time.Second {
		t.Fatal(string(b), time.Since(start))
	}
	_ = open[0].Close(websocket.StatusNormalClosure, "")
	wait(t, "空出名额", func() bool {
		c, _, err := g.dialWS("?model=svc", withKey(userKey))
		if err == nil {
			_ = c.CloseNow()
		}
		return err == nil
	})
}

func TestDrainSessions(t *testing.T) {
	g := newRig(t)
	g.engine("dep", engine.Config{})
	c, _, err := g.dialWS("?model=svc", withKey(userKey))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	if _, _, err := c.Read(t.Context()); err != nil { // session.created
		t.Fatal(err)
	}
	r := g.snap.Deployments[0].Replicas[0]
	end := time.Now().Add(3500 * time.Millisecond)
	r.State, r.DrainDeadlineUnixMs = "draining", end.UnixMilli()
	g.p.Apply(g.snap)
	if _, _, err := g.dialWS("?model=svc", withKey(userKey)); err == nil {
		t.Fatal("排空中的副本不应接新会话")
	}
	big := bytes.Repeat([]byte("x"), 100_000) // 排空期间照常工作，长消息也完整
	c.SetReadLimit(1 << 20)
	if err := c.Write(t.Context(), websocket.MessageBinary, big); err != nil {
		t.Fatal(err)
	}
	if _, b, err := c.Read(t.Context()); err != nil || !bytes.Equal(b, big) {
		t.Fatal(len(b), err)
	}
	_, _, err = c.Read(t.Context())
	var ce websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != websocket.StatusGoingAway || ce.Reason != drainReason {
		t.Fatal(err)
	}
	if left := time.Until(end); left < 0 {
		t.Fatal("关闭通知晚于期限", left)
	}
	wait(t, "会话结束", func() bool { return g.active.Load() == 0 })
}

// 排空中的副本提前从快照消失时马上通知；没有排空的副本消失不影响会话。
func TestVanishedReplica(t *testing.T) {
	for _, draining := range []bool{true, false} {
		g := newRig(t)
		g.engine("dep", engine.Config{})
		c, _, err := g.dialWS("?model=svc", withKey(userKey))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.CloseNow() }()
		_, _, _ = c.Read(t.Context())
		if draining {
			r := g.snap.Deployments[0].Replicas[0]
			r.State, r.DrainDeadlineUnixMs = "draining", time.Now().Add(time.Hour).UnixMilli()
			g.p.Apply(g.snap)
		}
		g.snap.Deployments[0].Replicas = nil
		g.p.Apply(g.snap)
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		_, _, err = c.Read(ctx)
		cancel()
		if got := websocket.CloseStatus(err) == websocket.StatusGoingAway; got != draining {
			t.Errorf("排空=%v：%v", draining, err)
		}
	}
}

func TestFrameBoundary(t *testing.T) {
	var all []byte
	ends := map[int]bool{}
	for _, n := range []int{0, 1, 125, 126, 300, 70000} {
		f := []byte{0x82}
		switch {
		case n < 126:
			f = append(f, byte(n))
		case n < 65536:
			f = binary.BigEndian.AppendUint16(append(f, 126), uint16(n))
		default:
			f = binary.BigEndian.AppendUint64(append(f, 127), uint64(n))
		}
		all = append(append(all, f...), make([]byte, n)...)
		ends[len(all)] = true
	}
	for _, step := range []int{1, 2, 3, 7, 1000, len(all)} {
		var f frames
		seen := 0
		for at := 0; at < len(all); at += step {
			b := all[at:min(len(all), at+step)]
			if last := f.feed(b); last >= 0 {
				if !ends[at+last] {
					t.Fatal("边界不对", step, at+last)
				}
				seen++
			}
			if f.whole() != ends[at+len(b)] {
				t.Fatal(step, at)
			}
		}
		if seen == 0 || !f.whole() {
			t.Fatal(step, seen)
		}
	}
}

// ---------- 短期令牌 ----------

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestClientSecrets(t *testing.T) {
	var logs syncBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)

	g := newRig(t)
	var seen atomic.Pointer[http.Request]
	g.engine("dep", engine.Config{OnRequest: func(r *http.Request, _ []byte) { seen.Store(r) }})
	g.snap.TokenKey = []byte("0123456789abcdef")
	g.snap.Services = append(g.snap.Services, &pb.GwService{Name: "other", Targets: g.snap.Services[0].Targets})
	g.p.Apply(g.snap)
	issue := func(body string, opts ...opt) (int, string, int64) {
		c, b, _ := g.do("POST", pathClientSecrets, body, opts...)
		var o struct {
			Value   string `json:"value"`
			Expires int64  `json:"expires_at"`
		}
		_ = json.Unmarshal([]byte(b), &o)
		if o.Value == "" {
			return c, b, 0
		}
		return c, o.Value, o.Expires
	}
	c, tok, exp := issue(`{"session":{"type":"realtime","model":"svc"}}`)
	if left := exp - time.Now().Unix(); c != 200 || left < 290 || left > 300 {
		t.Fatal(c, tok, left)
	}
	for body, want := range map[string]int{`{}`: 400, `{"session":{"model":"没有"}}`: 404, `{"model":"svc","expires_after":{"seconds":1801}}`: 400, `x`: 400} {
		if c, b, _ := issue(body); c != want {
			t.Errorf("%s：%d %s", body, c, b)
		}
	}
	if c, _, _ := issue(`{"model":"svc"}`, auth(person("小王"))); c != 403 {
		t.Error("体验页的身份证明不能换令牌", c)
	}
	try := func(query string, protocols ...string) (string, int) {
		c, r, err := g.dialWS(query, &websocket.DialOptions{Subprotocols: protocols})
		if err != nil {
			if r == nil {
				t.Fatal(err)
			}
			return "", r.StatusCode
		}
		defer func() { _ = c.CloseNow() }()
		if _, _, err := c.Read(t.Context()); err != nil {
			t.Fatal(err)
		}
		return c.Subprotocol(), 101
	}
	if _, s := try("?model=svc&token=" + tok); s != 101 {
		t.Fatal(s)
	}
	if q := seen.Load().URL.Query(); q.Has("token") || q.Get("model") != "dep" {
		t.Fatal("令牌传给了引擎", q)
	}
	if p, s := try("", "realtime", tokenProtocol+tok); s != 101 || p != "realtime" {
		t.Fatal(p, s)
	}
	if h := seen.Load().Header.Get(headerProtocol); h != "realtime" || seen.Load().URL.Query().Get("model") != "dep" {
		t.Fatal(h, seen.Load().URL)
	}
	if p, s := try("", tokenProtocol+tok); s != 101 || p == "" {
		t.Fatal("只给令牌时也要选一个子协议，否则浏览器会断开", p, s)
	}
	flip := []byte(tok)
	flip[8] ^= 1
	forged := issueToken([]byte("wrong"), claims{Key: "k1", Service: "svc", Expires: exp})
	for name, q := range map[string]string{"篡改": "?token=" + string(flip), "伪造": "?token=" + forged, "API 密钥": "?token=" + userKey, "空": ""} {
		if _, s := try(q); s != 401 {
			t.Errorf("%s：%d", name, s)
		}
	}
	if _, s := try("?model=other&token=" + tok); s != 403 {
		t.Error("换服务应被拒绝", s)
	}
	if c, _, _ := g.do("POST", "/v1/chat/completions?token="+tok, `{"model":"svc"}`, header("Authorization", "")); c != 401 {
		t.Error("短期令牌只能用于实时会话", c)
	}
	g.clock.Store(int64(6 * time.Minute))
	if _, s := try("?token=" + tok); s != 401 {
		t.Error("过期应被拒绝", s)
	}
	g.clock.Store(0)
	g.snap.Keys[0].Services = []string{"other"}
	g.p.Apply(g.snap)
	if _, s := try("?token=" + tok); s != 404 {
		t.Error("密钥不能再用这个服务", s)
	}
	g.snap.Keys = nil
	g.p.Apply(g.snap)
	if _, s := try("?token=" + tok); s != 401 {
		t.Error("吊销密钥后令牌应失效", s)
	}
	// 连不上副本是最容易把地址写进日志的情况。
	g.snap.Keys = []*pb.GwKey{{Id: "k1", Hash: wire.HashKey(userKey)}}
	g.snap.Deployments = nil
	g.replica("dep", dead)
	if _, s := try("?token=" + tok); s != 502 {
		t.Error(s)
	}
	if l := logs.String(); l == "" || strings.Contains(l, tok) || strings.Contains(l, "token=") {
		t.Error("日志里有令牌，或没有日志", l)
	}
	if strings.Contains(tok, base64.RawURLEncoding.EncodeToString([]byte(userKey))) {
		t.Error("令牌里有密钥")
	}
}

// ---------- 音色 ----------

func TestVoices(t *testing.T) {
	g := newRig(t)
	api := &pb.GwVoiceApi{Path: "/v1/audio/voices", List: "uploaded_voices", NameField: "name", AudioField: "audio_sample", ConsentField: "consent", TextField: "ref_text"}
	var current atomic.Pointer[engine.Engine]
	fresh := func() *engine.Engine {
		e := engine.New(engine.Config{Served: "dep", APIKey: engineKey})
		current.Store(e)
		return e
	}
	e := fresh()
	r := g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { current.Load().ServeHTTP(w, r) })))
	r.VoiceApi = api
	g.snap.Voices = []*pb.GwVoice{{Id: "ab12", Name: "小明"}, {Id: "cd34", Name: "limited", Services: []string{"other"}}}
	g.p.Apply(g.snap)
	var fetched atomic.Int32
	down := atomic.Bool{}
	g.p.voices.fetch = func(_ context.Context, id string) (*pb.VoiceContent, error) {
		if down.Load() {
			return nil, errNotConnected
		}
		fetched.Add(1)
		return &pb.VoiceContent{Audio: []byte("RIFF....WAVE" + id), ContentType: "audio/wav", Consent: "本人同意", Text: "你好"}, nil
	}
	say := func(voice string) (int, string) {
		c, b, _ := g.do("POST", "/v1/audio/speech", `{"model":"svc","input":"x","voice":`+strconv.Quote(voice)+`}`)
		return c, b
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if c, b := say("小明"); c != 200 {
				t.Errorf("%d %s", c, b)
			}
		})
	}
	wg.Wait()
	if fetched.Load() != 1 || !slices.Equal(e.Voices(), []string{"yh-ab12"}) {
		t.Fatal(fetched.Load(), e.Voices())
	}
	if g.last().Voice != "ab12" {
		t.Error("用量里没有音色")
	}
	if c, _ := say("default"); c != 200 || g.last().Voice != "" {
		t.Error("引擎自带的音色应直接通过")
	}
	if c, _ := say("没有"); c != 400 {
		t.Error("不认识的音色由引擎拒绝", c)
	}
	if c, b := say("limited"); c != 403 || code(b) != "voice_not_allowed" {
		t.Error(c, b)
	}
	// 副本重启后音色没了：自动补上，调用方看不到错误。
	e = fresh()
	if c, b := say("小明"); c != 200 || fetched.Load() != 2 || len(e.Voices()) != 1 {
		t.Fatal(c, b, fetched.Load())
	}
	// 换一个网关（或网关重启）：先看引擎里有没有，不重复上传。
	g.p.voices.mu.Lock()
	clear(g.p.voices.spots)
	g.p.voices.mu.Unlock()
	down.Store(true) // 控制面不可用时，已注册的照常能用
	if c, b := say("小明"); c != 200 {
		t.Fatal(c, b)
	}
	fresh()
	if c, _ := say("小明"); c != 400 && c != 503 {
		t.Error(c)
	}
	down.Store(false)
	if c, _ := say("小明"); c != 200 {
		t.Error(c)
	}
	// 平台删除后，两轮清理之内从引擎删掉。
	g.snap.Voices = nil
	g.p.Apply(g.snap)
	g.p.sweepVoices(t.Context())
	g.p.sweepVoices(t.Context())
	if v := current.Load().Voices(); len(v) != 0 {
		t.Error("没有清掉", v)
	}
	r.VoiceApi = nil
	g.snap.Voices = []*pb.GwVoice{{Id: "ab12", Name: "小明"}}
	g.p.Apply(g.snap)
	if c, b := say("小明"); c != 400 || code(b) != "voice_not_supported" {
		t.Error(c, b)
	}
}

// 一个副本有几个对外成员时，每个成员只认自己的引擎密钥：转发、登记音色和清理音色都要用对。
func TestMemberKeys(t *testing.T) {
	g := newRig(t)
	a, b := engine.New(engine.Config{Served: "dep", APIKey: "ek-a"}), engine.New(engine.Config{Served: "dep", APIKey: "ek-b"})
	r := g.replica("dep", serve(t, a))
	r.Endpoints, r.EngineKey, r.EngineKeys = append(r.Endpoints, serve(t, b)), "ek-a", []string{"ek-a", "ek-b"}
	r.VoiceApi = &pb.GwVoiceApi{Path: "/v1/audio/voices", List: "uploaded_voices", NameField: "name", AudioField: "audio_sample", ConsentField: "consent", TextField: "ref_text"}
	g.snap.Voices = []*pb.GwVoice{{Id: "ab12", Name: "小明"}}
	g.p.Apply(g.snap)
	g.p.voices.fetch = func(context.Context, string) (*pb.VoiceContent, error) {
		return &pb.VoiceContent{Audio: []byte("RIFF....WAVE"), ContentType: "audio/wav", Consent: "本人同意", Text: "你好"}, nil
	}
	for i := range 4 {
		if c, body, _ := g.do("POST", "/v1/audio/speech", `{"model":"svc","input":"x","voice":"小明"}`); c != 200 {
			t.Fatalf("第 %d 个请求：%d %s", i+1, c, body)
		}
	}
	if len(a.Voices()) != 1 || len(b.Voices()) != 1 {
		t.Fatal("两个成员都应该登记过音色", a.Voices(), b.Voices())
	}
	g.snap.Voices = nil
	g.p.Apply(g.snap)
	g.p.sweepVoices(t.Context())
	g.p.sweepVoices(t.Context())
	if len(a.Voices()) != 0 || len(b.Voices()) != 0 {
		t.Fatal("两个成员上的音色都应该清掉", a.Voices(), b.Voices())
	}
}

// ---------- 按负载选副本 ----------

func percentile(d []time.Duration, p float64) time.Duration {
	slices.Sort(d)
	return d[int(p*float64(len(d)-1))]
}

// mix 是一种长短混合的负载：long 是长请求的比例，tokens 是它的长度。短请求约 100 token。
type mix struct {
	long   float64
	tokens int
}

// ttfts 用假引擎跑一遍负载，返回全部请求的首 token 延迟。两种方式的请求顺序和到达时间完全相同。
func (m mix) ttfts(t *testing.T, roundRobin bool) []time.Duration {
	const replicas, requests = 4, 400
	random := rand.New(rand.NewPCG(1, 2))
	g := newRig(t)
	for i := range replicas {
		dep := "dep"
		if roundRobin { // 每个副本单独成为一个服务，由下面的循环轮流选
			dep = "dep" + strconv.Itoa(i)
			g.snap.Services = append(g.snap.Services, &pb.GwService{Name: "svc" + strconv.Itoa(i), Targets: []*pb.GwTarget{{Deployment: dep, Weight: 1}}})
		}
		g.engine(dep, engine.Config{Tokens: 2, TokenInterval: 5 * time.Millisecond, PrefillPerToken: 20 * time.Microsecond})
	}
	for _, d := range g.snap.Deployments {
		for _, r := range d.Replicas {
			r.Metrics = &pb.GwMetrics{Path: "/metrics", Waiting: "vllm:num_requests_waiting", Running: "vllm:num_requests_running"}
		}
	}
	for _, s := range g.snap.Services {
		s.Routing = routingLeastLoad
	}
	g.p.Apply(g.snap)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go g.p.watchLoad(ctx)
	wait(t, "读到指标", func() bool {
		g.p.bal.mu.Lock()
		defer g.p.bal.mu.Unlock()
		for _, r := range g.p.bal.replicas {
			if r.sampled.IsZero() {
				return false
			}
		}
		return true
	})
	var mu sync.Mutex
	var out []time.Duration
	var wg sync.WaitGroup
	for i := range requests {
		n := 100
		if random.Float64() < m.long {
			n = m.tokens
		}
		service := "svc"
		if roundRobin {
			service += strconv.Itoa(i % replicas)
		}
		body := `{"model":"` + service + `","stream":true,"messages":"` + strings.Repeat("x", 4*n) + `"}`
		wg.Go(func() {
			start := time.Now()
			r, err := g.open(t.Context(), "POST", "/v1/chat/completions", body)
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = r.Body.Read(make([]byte, 1))
			mu.Lock()
			out = append(out, time.Since(start))
			mu.Unlock()
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
		})
		time.Sleep(time.Duration(random.ExpFloat64() * float64(10*time.Millisecond)))
	}
	wg.Wait()
	return out
}

// 长短请求混合时，按负载选副本的 P95 首 token 延迟优于轮询。
// 长请求少于 5% 时，P95 反映短请求有没有被长请求挡住，差别最明显；比例更高时 P95 至少是长请求自己的处理时间。
// 设置 YAIHUB_LOAD_MIXES=1 时跑全部配比，只打印结果。
func TestLeastLoadBeatsRoundRobin(t *testing.T) {
	show := func(m mix) (rr, ll time.Duration) {
		a, b := m.ttfts(t, true), m.ttfts(t, false)
		rr, ll = percentile(a, 0.95), percentile(b, 0.95)
		t.Logf("长请求 %.0f%% × %d token：P50 %v / %v，P95 %v / %v，P99 %v / %v（轮询 / 按负载）", m.long*100, m.tokens,
			percentile(a, 0.5), percentile(b, 0.5), rr, ll, percentile(a, 0.99), percentile(b, 0.99))
		return rr, ll
	}
	if os.Getenv("YAIHUB_LOAD_MIXES") != "" {
		for _, m := range []mix{{0.02, 20000}, {0.03, 20000}, {0.05, 10000}, {0.1, 10000}, {0.2, 5000}} {
			show(m)
		}
		return
	}
	if rr, ll := show(mix{0.03, 20000}); ll > rr*3/4 {
		t.Fatalf("P95 应明显优于轮询：%v / %v", rr, ll)
	}
}

func TestLoadScore(t *testing.T) {
	b := newBalancer()
	now := time.Now()
	b.now = func() time.Time { return now }
	mk := func(id string) *pb.GwReplica {
		return &pb.GwReplica{Id: id, Endpoints: []string{id + ":1"}, State: "ready", Paths: []string{"/p"}}
	}
	b.update([]*pb.GwDeployment{{Name: "d", Replicas: []*pb.GwReplica{mk("a"), mk("b")}}}, fleet{all: 1})
	c := choice{targets: []target{{deployment: "d", weight: 1}}, path: "/p", byLoad: true, estimate: 10}
	b.replicas["a"].sampled, b.replicas["b"].sampled = now, now
	big := c
	big.only, big.estimate = "a", 100_000
	if _, err := b.pick(big); err != nil {
		t.Fatal(err)
	}
	for range 5 { // a 只有 1 个请求但很长，新请求都去 b
		if l, _ := b.pick(c); l.replicaID != "b" {
			t.Fatal(l.replicaID)
		}
	}
	now = now.Add(metricsFresh + time.Second) // 指标过期，退回最少在途
	if l, _ := b.pick(c); l.replicaID != "a" {
		t.Fatal(l.replicaID)
	}
	b.replicas["a"].sampled, b.replicas["b"].sampled = now, now
	b.replicas["b"].waiting = 1000 // 其他网关在 b 上排了很多
	b.replicas["a"].tokens = 0
	if l, _ := b.pick(c); l.replicaID != "a" {
		t.Fatal(l.replicaID)
	}
	if v, ok := sample(`vllm:num_requests_waiting{engine="0",m="a}b"} 3.0 1700000`, "vllm:num_requests_waiting"); !ok || v != 3 {
		t.Fatal(v, ok)
	}
	if _, ok := sample(`vllm:num_requests_waiting_by_reason{} 3`, "vllm:num_requests_waiting"); ok {
		t.Fatal("名字只是前缀相同")
	}
	img := []byte(`{"x":"data:image/png;base64,` + strings.Repeat("A", 4_000_000) + `"}`)
	if n := estimateTokens(img); n > 2000 {
		t.Fatal("图片不应按长度算", n)
	}
}

// ---------- Responses、Messages ----------

func TestResponsesSticky(t *testing.T) {
	g := newRig(t)
	for range 3 {
		g.engine("dep", engine.Config{Tokens: 3, ResponseStore: true})
	}
	for _, r := range g.snap.Deployments[0].Replicas {
		r.Paths = []string{pathResponses}
	}
	g.p.Apply(g.snap)
	// 第二个网关只有同样的快照，没有任何共享状态。
	second := NewProxy(t.TempDir(), func(*pb.RequestRecord) {})
	second.Apply(g.snap)
	s2 := httptest.NewServer(second)
	defer s2.Close()
	type response struct {
		ID       string `json:"id"`
		Previous string `json:"previous_response_id"`
		Output   []struct{ Content []struct{ Text string } }
	}
	first := g.url
	ask := func(url, body string) (int, response, string) {
		g.url = url
		defer func() { g.url = first }()
		c, b, _ := g.do("POST", pathResponses, body)
		var r response
		if strings.Contains(body, `"stream":true`) {
			for line := range strings.SplitSeq(b, "\n") {
				var ev struct {
					Type     string
					Response response
				}
				if d, ok := strings.CutPrefix(line, "data: "); ok && json.Unmarshal([]byte(d), &ev) == nil && ev.Type == "response.completed" {
					r = ev.Response
				}
			}
		} else {
			_ = json.Unmarshal([]byte(b), &r)
		}
		return c, r, b
	}
	for _, stream := range []string{"", `,"stream":true`} {
		for range 6 {
			_, a, b := ask(first, `{"model":"svc","input":"hi"`+stream+`}`)
			where := g.last()
			if !strings.Contains(a.ID, responseTag+where.ReplicaId) {
				t.Fatal(a.ID, b)
			}
			if where.InputTokens == 0 || where.OutputTokens != 3 {
				t.Fatal("用量不对", where)
			}
			c, r, b := ask(s2.URL, `{"model":"svc","previous_response_id":"`+a.ID+`","input":"go on"`+stream+`}`)
			if c != 200 || r.Previous != a.ID || !strings.Contains(b, "接着前面 2 条") {
				t.Fatal(c, r, b)
			}
			c, r, b = ask(first, `{"model":"svc","previous_response_id":"`+r.ID+`","input":"more"`+stream+`}`)
			if c != 200 || !strings.Contains(b, "接着前面 4 条") || g.last().ReplicaId != where.ReplicaId {
				t.Fatal(c, r, b)
			}
		}
	}
	_, a, _ := ask(first, `{"model":"svc","input":"hi"}`)
	_, id := splitResponse(a.ID)
	rs := g.snap.Deployments[0].Replicas
	i := slices.IndexFunc(rs, func(r *pb.GwReplica) bool { return r.Id == id })
	rs[i].State = "draining"
	g.p.Apply(g.snap)
	if c, _, b := ask(first, `{"model":"svc","previous_response_id":"`+a.ID+`","input":"x"}`); c != 200 {
		t.Fatal("排空中的副本仍要接续", c, b)
	}
	g.snap.Deployments[0].Replicas = slices.Delete(slices.Clone(rs), i, i+1)
	g.p.Apply(g.snap)
	if c, _, b := ask(first, `{"model":"svc","previous_response_id":"`+a.ID+`","input":"x"}`); c != 404 || code(b) != "previous_response_not_found" {
		t.Fatal(c, b)
	}
}

func TestMessages(t *testing.T) {
	g := newRig(t)
	g.engine("dep", engine.Config{Tokens: 5})
	g.snap.Deployments[0].Replicas[0].Paths = []string{"/v1/messages", "/v1/messages/count_tokens"}
	g.p.Apply(g.snap)
	for _, stream := range []bool{false, true} {
		c, b, _ := g.do("POST", "/v1/messages?beta=true", `{"model":"svc","max_tokens":4,"stream":`+strconv.FormatBool(stream)+`,"messages":[{"role":"user","content":"hello"}]}`, header("Authorization", ""), header("X-Api-Key", userKey))
		if r := g.last(); c != 200 || r.InputTokens == 0 || r.OutputTokens != 4 || r.Stream != stream {
			t.Fatal(c, b, r)
		}
	}
	if c, b, _ := g.do("POST", "/v1/messages/count_tokens", `{"model":"svc","messages":[{"role":"user","content":"数一数这句话有几个 token"}]}`); c != 200 || !strings.Contains(b, "input_tokens") {
		t.Fatal(c, b)
	}
	if r := g.last(); r.InputTokens != 0 || r.OutputTokens != 0 {
		t.Fatal("只数 token 的请求不占 token 额度", r)
	}
	var e struct {
		Type  string
		Error struct{ Type, Message string }
	}
	c, b, _ := g.do("POST", "/v1/messages", `{"model":"没有"}`)
	if _ = json.Unmarshal([]byte(b), &e); c != 404 || e.Type != "error" || e.Error.Type != "not_found_error" {
		t.Fatal(c, b)
	}
}

func TestCacheUsageAndSchemaUsage(t *testing.T) {
	f := sseFilter{}
	f.feed([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3,\"cache_read_input_tokens\":100,\"cache_creation_input_tokens\":10,\"output_tokens\":1}}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":9}}\n\n"))
	if f.tokens != (tokens{in: 113, out: 9, cached: 100}) {
		t.Fatal(f.tokens)
	}
	var e edges
	e.write([]byte(`{"usage":{"input_tokens":5,"output_tokens":6},"tools":[{"parameters":{"properties":{"usage":{"type":"string"}}}}]}`))
	if e.tokens() != (tokens{in: 5, out: 6}) {
		t.Fatal(e.tokens())
	}
}

// ---------- LoRA ----------

func TestAdapters(t *testing.T) {
	g := newRig(t)
	var model atomic.Value
	g.engine("dep", engine.Config{Adapters: []string{"law"}, OnRequest: func(_ *http.Request, b []byte) {
		var m struct{ Model string }
		_ = json.Unmarshal(b, &m)
		model.Store(m.Model)
	}})
	g.engine("dep", engine.Config{}) // 旧修订的副本，没有适配器
	g.snap.Deployments[0].Replicas[0].AdapterModels = map[string]string{"law": "law"}
	g.snap.Services = append(g.snap.Services, &pb.GwService{Name: "lawyer", Targets: []*pb.GwTarget{{Deployment: "dep", Weight: 1, Adapter: "law"}}})
	g.p.Apply(g.snap)
	for range 10 {
		c, b, _ := g.do("POST", "/v1/chat/completions", `{"model":"lawyer","messages":[]}`)
		if c != 200 || model.Load() != "law" || g.last().ReplicaId != "dep-1" {
			t.Fatal(c, b, model.Load())
		}
	}
	if c, _ := g.chat(); c != 200 {
		t.Fatal(c)
	}
}

// ---------- 压测 ----------

func TestBenchmarkKey(t *testing.T) {
	g := newRig(t)
	g.engine("dep", engine.Config{})
	bench := g.engine("dep", engine.Config{})
	r := g.snap.Deployments[0].Replicas[1]
	r.State = stateBenchmark
	g.snap.TokenKey = []byte("k")
	g.snap.Keys = append(g.snap.Keys,
		&pb.GwKey{Id: "benchmark-1", Hash: wire.HashKey("yk-b1"), Services: []string{"dep"}, Benchmark: true, BenchmarkReplica: "dep-2", Rpm: 1},
		&pb.GwKey{Id: "benchmark-2", Hash: wire.HashKey("yk-b2"), Services: []string{"svc"}, Benchmark: true, Rpm: 1})
	g.p.Apply(g.snap)
	for range 20 {
		if c, _ := g.chat(); c != 200 || g.last().ReplicaId != "dep-1" {
			t.Fatal("普通请求不应到压测副本")
		}
	}
	n := g.count()
	pinned := func() (int, string, http.Header) {
		return g.do("POST", "/v1/chat/completions", `{"model":"dep","messages":[]}`, auth("yk-b1"))
	}
	for range 5 { // 不限流
		if c, b, _ := pinned(); c != 200 {
			t.Fatal(c, b)
		}
		if c, b := g.chat(auth("yk-b2")); c != 200 {
			t.Fatal(c, b)
		}
	}
	bench.SetBusy(true)
	for range 3 { // 错误原样返回：不重试、不摘除
		if c, b, _ := pinned(); c != 503 || !strings.Contains(b, "overloaded") {
			t.Fatal(c, b)
		}
	}
	bench.SetBusy(false)
	if c, b, _ := pinned(); c != 200 {
		t.Fatal(c, b)
	}
	if c, b, _ := g.do("POST", pathClientSecrets, `{"model":"svc"}`, auth("yk-b2")); c != 403 {
		t.Error("压测密钥不能换令牌", c, b)
	}
	r.State = "ready"
	g.p.Apply(g.snap)
	if c, b, _ := pinned(); c != 503 || code(b) != "benchmark_replica_unavailable" {
		t.Error("没有摘出的副本不能压", c, b)
	}
	wait(t, "请求结束", func() bool { return g.active.Load() == 0 })
	if g.count() != n {
		t.Error("压测不应计入用量")
	}
}

// ---------- 控制面切换 ----------

// runConfig 准备连接假控制面要用的文件。
func runConfig(t *testing.T, ca *pki.CA) Config {
	t.Helper()
	dir := t.TempDir()
	for name, b := range map[string][]byte{"ca.crt": ca.PEM, "token": []byte("gt-1\n")} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return Config{ID: "gw1", CAFile: filepath.Join(dir, "ca.crt"), TokenFile: filepath.Join(dir, "token"), DataDir: filepath.Join(dir, "data")}
}

func TestServerFailover(t *testing.T) {
	ca, err := pki.LoadOrCreate(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := runConfig(t, ca)
	a, b := &control{send: make(chan *pb.GatewayUpdate, 8)}, &control{send: make(chan *pb.GatewayUpdate, 8)}
	addrA, stopA := a.start(t, ca, "127.0.0.1:0")
	addrB, stopB := b.start(t, ca, "127.0.0.1:0")
	defer stopB()
	down := dead
	// 启动参数里第一个地址不通；B 的地址只出现在快照里。
	cfg.Server = "https://" + down + ",https://" + addrA
	snap := func(name string) *pb.GatewaySnapshot {
		return &pb.GatewaySnapshot{Services: []*pb.GwService{{Name: name}}, Servers: []string{"https://" + addrA, "https://" + addrB}, Keys: []*pb.GwKey{{Id: "k", Hash: wire.HashKey(userKey)}}}
	}
	push := func(c *control, name string, epoch, token uint64) {
		c.send <- &pb.GatewayUpdate{Kind: &pb.GatewayUpdate_Snapshot{Snapshot: snap(name)}, Epoch: epoch, FencingToken: token}
	}
	models := func(url string) string {
		req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://"+url+"/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+userKey)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			return err.Error()
		}
		defer func() { _ = r.Body.Close() }()
		x, _ := io.ReadAll(r.Body)
		return string(x)
	}
	has := func(url, name string) func() bool {
		return func() bool { return strings.Contains(models(url), `"`+name+`"`) }
	}
	push(a, "from-a", 1, 5)
	url, stop := start(t, cfg)
	wait(t, "跳过不通的地址连上 A", has(url, "from-a"))
	push(b, "from-b", 1, 6)
	began := time.Now()
	stopA()
	wait(t, "切换到 B", has(url, "from-b"))
	t.Logf("切换用了 %v", time.Since(began))
	// B 变成旧主：令牌更小的快照不执行，连接断开。
	b.mu.Lock()
	b.hello = nil
	b.mu.Unlock()
	push(b, "stale", 1, 4)
	wait(t, "断开后重连", b.get(func() bool { return b.hello != nil }))
	if has(url, "stale")() {
		t.Fatal("执行了旧主的快照")
	}
	stop()
	// 网关重启后仍然记得。
	url, stop = start(t, cfg)
	b.mu.Lock()
	b.hello = nil
	b.mu.Unlock()
	wait(t, "重启后连上 B", b.get(func() bool { return b.hello != nil }))
	push(b, "stale", 1, 5)
	b.mu.Lock()
	b.hello = nil
	b.mu.Unlock()
	wait(t, "再次断开重连", b.get(func() bool { return b.hello != nil }))
	if has(url, "stale")() || !has(url, "from-b")() {
		t.Fatal("重启后接受了旧主", models(url))
	}
	push(b, "restored", 2, 1) // 从备份恢复：纪元变了，重新记
	wait(t, "接受新纪元", has(url, "restored"))
	push(b, "legacy", 0, 0)
	wait(t, "旧版控制面不检查", has(url, "legacy"))
	stop()
}

func TestNextServer(t *testing.T) {
	all := []string{"a", "b", "c"}
	got := ""
	at := ""
	for i := range 5 {
		at = following(all, at, i > 0)
		got += at
	}
	if got != "abcab" || following(all, "gone", true) != "a" || following(nil, "", true) != "" {
		t.Fatal(got)
	}
}

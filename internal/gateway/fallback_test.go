// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

// spare 给服务 svc 设备用目标。
func (g *rig) spare(deployments ...string) {
	g.snap.Services[0].Fallback = nil
	for _, d := range deployments {
		g.snap.Services[0].Fallback = append(g.snap.Services[0].Fallback, &pb.GwTarget{Deployment: d})
	}
	g.p.Apply(g.snap)
}

// target 发一个请求，返回状态码和响应头里写的目标。
func (g *rig) target(opts ...opt) (int, string) {
	g.t.Helper()
	c, _, h := g.do("POST", "/v1/chat/completions", `{"model":"svc","messages":[]}`, opts...)
	return c, h.Get(headerTarget)
}

// using 是正在用的备用目标，没有时为空。
func (g *rig) using() string {
	for _, u := range g.p.fallbacks() {
		if u.Service == "svc" {
			return u.Target
		}
	}
	return ""
}

func TestFallback(t *testing.T) { // 2-L6
	t.Run("没有可用的副本就转，恢复后马上回来", func(t *testing.T) {
		g := newRig(t)
		g.engine("dep", engine.Config{})
		g.engine("spare", engine.Config{})
		g.engine("off", engine.Config{}) // 权重是 0，不给流量，也不是备用
		g.snap.Services[0].Targets = append(g.snap.Services[0].Targets, &pb.GwTarget{Deployment: "off"})
		g.spare("gone", "spare")
		if c, to := g.target(); c != 200 || to != "dep" || g.using() != "" {
			t.Fatal(c, to, g.using())
		}
		rs := g.snap.Deployments[0].Replicas
		g.snap.Deployments[0].Replicas = nil
		g.p.Apply(g.snap)
		if c, to := g.target(); c != 200 || to != "spare" || g.last().Deployment != "spare" || g.using() != "spare" {
			t.Fatal(c, to, g.last(), g.using())
		}
		g.snap.Deployments[0].Replicas = rs
		g.p.Apply(g.snap)
		if c, to := g.target(); c != 200 || to != "dep" {
			t.Fatal("应当马上回来", c, to)
		}
		if g.using() != "spare" {
			t.Error("刚恢复，还不算结束")
		}
		g.clock.Store(int64(fallbackHold))
		if g.using() != "" {
			t.Error("应当结束了")
		}
	})
	t.Run("连不上和忙，先试别的副本", func(t *testing.T) {
		for _, kind := range []string{"连不上", "503"} {
			g := newRig(t)
			var busy []*engine.Engine
			for range 5 {
				if kind == "503" {
					busy = append(busy, g.engine("dep", engine.Config{}))
					busy[len(busy)-1].SetBusy(true)
				} else {
					g.replica("dep", dead)
				}
			}
			g.engine("spare", engine.Config{})
			g.spare("spare")
			if c, to := g.target(); c != 200 || to != "spare" {
				t.Fatal(kind, c, to)
			}
			if _, e := g.p.bal.stats(); len(e) != 3 {
				t.Errorf("%s：先试 3 个副本再转，摘除了 %v", kind, e)
			}
			for range 3 { // 剩下的两个也摘掉以后，直接转
				if c, to := g.target(); c != 200 || to != "spare" {
					t.Fatal(kind, c, to)
				}
			}
			if kind != "503" {
				continue
			}
			for _, e := range busy {
				e.SetBusy(false)
			}
			g.clock.Store(int64(ejectFor + time.Second))
			if c, to := g.target(); c != 200 || to != "dep" {
				t.Error("摘除到期后先试原来的", c, to)
			}
			g.clock.Store(int64(ejectFor + fallbackHold + 2*time.Second))
			if g.using() != "" {
				t.Error("应当结束了")
			}
		}
	})
	t.Run("发出去以后断开、请求有错、额度用完都不转", func(t *testing.T) {
		g := newRig(t)
		status := 0
		g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if status == 0 {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(status)
		})))
		var spare atomic.Int32
		g.replica("spare", serve(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { spare.Add(1) })))
		g.spare("spare")
		for _, s := range []int{400, 500, 502, 0} { // 502 会摘除副本，所以每次都清一下
			status = s
			want := s
			if s == 0 {
				want = 502
			}
			if c, _ := g.chat(); c != want || spare.Load() != 0 {
				t.Errorf("%d：得到 %d，备用收到 %d 个", s, c, spare.Load())
			}
			g.p.bal = newBalancer()
			g.p.Apply(g.snap)
		}
		g.snap.Deployments[0].Replicas = nil
		g.snap.Keys[0].Quota = &pb.GwQuota{Monthly: true, Requests: 1}
		g.p.Apply(g.snap)
		g.p.quotas.receive(&pb.QuotaUpdate{Full: true, Used: []*pb.QuotaUsed{{Subject: "key/k1", Day: today(g.p.quotas), Month: &pb.QuotaAmount{Requests: 1}}}})
		if c, b := g.chat(); c != 429 || spare.Load() != 0 {
			t.Error(c, b)
		}
	})
	t.Run("只转给支持这个接口的", func(t *testing.T) {
		g := newRig(t)
		chat := []string{"/v1/chat/completions"}
		g.engine("dep", engine.Config{})
		g.engine("spare", engine.Config{})
		g.engine("more", engine.Config{})
		g.snap.Deployments[0].Replicas[0].Paths, g.snap.Deployments[1].Replicas[0].Paths = chat, chat
		g.spare("spare", "more")
		const embed = `{"model":"svc","input":"x"}`
		if c, b, _ := g.do("POST", "/v1/embeddings", embed); c != 404 || code(b) != "endpoint_not_supported" {
			t.Error("主目标好好的，只是不支持，那是请求写错了", c, b)
		}
		g.snap.Deployments[0].Replicas = nil
		g.p.Apply(g.snap)
		if c, b, h := g.do("POST", "/v1/embeddings", embed); c != 200 || h.Get(headerTarget) != "more" {
			t.Error("应跳过不支持的", c, b)
		}
		g.spare("spare")
		if c, b, _ := g.do("POST", "/v1/embeddings", embed); c != 503 || code(b) != "no_available_replica" {
			t.Error(c, b)
		}
	})
	t.Run("引擎不认自己写的目标", func(t *testing.T) {
		g := newRig(t)
		g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Header().Set(headerTarget, "假的") })))
		if _, to := g.target(); to != "dep" {
			t.Error(to)
		}
	})
	t.Run("适配器", func(t *testing.T) {
		g := newRig(t)
		var model string
		g.replica("spare", serve(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			var b struct{ Model string }
			_ = json.NewDecoder(r.Body).Decode(&b)
			model = b.Model
		}))).AdapterModels = map[string]string{"fin": "spare-fin"}
		g.snap.Services[0].Fallback = []*pb.GwTarget{{Deployment: "spare", Adapter: "没有"}, {Deployment: "spare", Adapter: "fin"}}
		g.p.Apply(g.snap)
		if c, _ := g.target(); c != 200 || model != "spare-fin" {
			t.Error(c, model)
		}
	})
}

// frozen 是机器断电以后的连接：写出去的没有人确认，也收不到任何东西，系统过一阵才断开它。
type frozen struct {
	net.Conn
	off *atomic.Bool
}

func (c frozen) Write(b []byte) (int, error) {
	if c.off.Load() {
		time.AfterFunc(6*time.Second, func() { _ = c.Close() }) // 真的是 unackedLimit，这里短一点
		return len(b), nil
	}
	return c.Conn.Write(b)
}

// 引擎进程退出：连接马上被拒绝，1 秒内转过去；机器断电：连接没有回应，等到超时，10 秒内转过去。
func TestFallbackSpeed(t *testing.T) { // 2-L6
	t.Parallel()
	for kind, limit := range map[string]time.Duration{"进程退出": time.Second, "机器断电": 10 * time.Second} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			g := newRig(t)
			var off atomic.Bool
			var addrs []string
			var servers []*http.Server
			for range 3 {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				s := &http.Server{Handler: engine.New(engine.Config{Served: "dep", APIKey: engineKey}), ReadHeaderTimeout: time.Minute}
				go func() { _ = s.Serve(ln) }()
				t.Cleanup(func() { _ = s.Close() })
				g.replica("dep", ln.Addr().String())
				addrs, servers = append(addrs, ln.Addr().String()), append(servers, s)
			}
			g.engine("spare", engine.Config{})
			g.spare("spare")
			dial := g.p.transport.DialContext
			g.p.transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if !slices.Contains(addrs, addr) {
					return dial(ctx, network, addr)
				}
				if off.Load() { // 没有回应，直到拨号超时
					time.Sleep(dialTimeout)
					return nil, &net.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
				}
				c, err := dial(ctx, network, addr)
				return frozen{c, &off}, err
			}
			// 每 10 毫秒来一个请求。停掉以后，除了已经交给副本的，一个都不能失败。
			var mu sync.Mutex
			var wg sync.WaitGroup
			var moved time.Duration
			spare, lost := 0, 0
			begin, cut := time.Now(), time.Duration(0)
			ask := func() {
				c, b, h := g.do("POST", "/v1/chat/completions", `{"model":"svc","messages":[]}`)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case c != 200:
					if lost++; code(b) != codeDisconnected {
						t.Error(c, b)
					}
				case h.Get(headerTarget) == "spare":
					if spare++; moved == 0 {
						moved = time.Since(begin) - cut
					}
				}
			}
			for at := time.Duration(0); at < 300*time.Millisecond+limit; at += 10 * time.Millisecond {
				if at == 300*time.Millisecond {
					mu.Lock()
					cut = time.Since(begin)
					mu.Unlock()
					if kind == "机器断电" {
						off.Store(true)
					} else {
						for _, s := range servers {
							_ = s.Close()
						}
					}
				}
				wg.Go(ask)
				time.Sleep(time.Until(begin.Add(at)))
			}
			wg.Wait()
			t.Logf("%s：%v 后转到备用；备用处理了 %d 个请求，断开那一刻已经交给副本的 %d 个失败", kind, moved, spare, lost)
			if spare == 0 || moved > limit || lost > 10 {
				t.Error("转得太慢，或失败太多")
			}
		})
	}
}

// 实时会话满了转给另一个部署；接在后面的响应回到原来的副本，哪怕它是备用目标的。
func TestFallbackSessions(t *testing.T) { // 2-L6
	g := newRig(t)
	g.engine("dep", engine.Config{})
	g.engine("spare", engine.Config{})
	g.snap.Deployments[0].Replicas[0].MaxSessions = 1
	g.snap.Deployments[1].Replicas[0].MaxSessions = 1
	g.spare("spare")
	for i, want := range []string{"dep", "spare"} {
		c, r, err := g.dialWS("?model=svc", withKey(userKey))
		if err != nil || r.Header.Get(headerTarget) != want {
			t.Fatal(i, err, r)
		}
		defer func(c *websocket.Conn) { _ = c.CloseNow() }(c)
		wait(t, "会话登记", func() bool { _, s := g.p.sessions.counts(); return int(s["svc"]) == i+1 })
	}
	if u := g.p.fallbacks(); len(u) != 1 || u[0].Target != "spare" || !u[0].Busy {
		t.Error("要写明是接不下了", u)
	}
	g.clock.Store(int64(busyHold - time.Second))
	if g.using() == "" {
		t.Error("忙的时候要等久一点才算结束")
	}
	g.clock.Store(int64(busyHold + time.Second))
	if g.using() != "" {
		t.Error("应当结束了")
	}
	_, r, err := g.dialWS("?model=svc", withKey(userKey))
	if err == nil || r == nil || r.StatusCode != 429 {
		t.Error("备用也满了", err)
	}
}

func TestFallbackPrevious(t *testing.T) { // 2-L6
	g := newRig(t)
	for _, d := range []string{"dep", "spare"} {
		g.engine(d, engine.Config{Tokens: 3, ResponseStore: true})
	}
	for _, d := range g.snap.Deployments {
		d.Replicas[0].Paths = []string{pathResponses}
	}
	g.spare("spare")
	rs := g.snap.Deployments[0].Replicas
	g.snap.Deployments[0].Replicas = nil
	g.p.Apply(g.snap)
	ask := func(previous string) (int, string, string, string) {
		c, b, h := g.do("POST", pathResponses, `{"model":"svc","input":"hi"`+previous+`}`)
		var r struct{ ID string }
		_ = json.Unmarshal([]byte(b), &r)
		return c, r.ID, h.Get(headerTarget), b
	}
	_, id, to, _ := ask("")
	if to != "spare" {
		t.Fatal(to)
	}
	g.snap.Deployments[0].Replicas = rs
	g.p.Apply(g.snap)
	if c, _, to, b := ask(`,"previous_response_id":"` + id + `"`); c != 200 || to != "spare" || !strings.Contains(b, "接着前面 2 条") {
		t.Error("历史在备用那边，要回到它", c, to, b)
	}
	if _, _, to, _ := ask(""); to != "dep" {
		t.Error(to)
	}
	g.snap.Deployments[1].Replicas = nil
	g.p.Apply(g.snap)
	if c, _, _, b := ask(`,"previous_response_id":"` + id + `"`); c != 404 || code(b) != "previous_response_not_found" {
		t.Error("历史没了，不能换一个副本接着答", c, b)
	}
}

// 用上传的音色时，先要向副本注册。连不上同样要换副本、换备用目标。
func TestFallbackVoice(t *testing.T) { // 2-L6
	g := newRig(t)
	api := &pb.GwVoiceApi{Path: "/v1/audio/voices", List: "uploaded_voices", NameField: "name", AudioField: "audio_sample", ConsentField: "consent", TextField: "ref_text"}
	g.replica("dep", dead).VoiceApi = api
	g.engine("plain", engine.Config{}) // 不支持上传的音色，要跳过
	spare := g.engine("spare", engine.Config{})
	g.snap.Deployments[2].Replicas[0].VoiceApi = api
	g.snap.Voices = []*pb.GwVoice{{Id: "ab12", Name: "小明"}}
	g.p.voices.fetch = func(context.Context, string) (*pb.VoiceContent, error) {
		return &pb.VoiceContent{Audio: []byte("RIFF....WAVE"), ContentType: "audio/wav", Consent: "本人同意", Text: "你好"}, nil
	}
	g.spare("plain", "spare")
	c, b, h := g.do("POST", "/v1/audio/speech", `{"model":"svc","input":"x","voice":"小明"}`)
	if c != 200 || h.Get(headerTarget) != "spare" || len(spare.Voices()) != 1 {
		t.Error(c, b, h.Get(headerTarget), spare.Voices())
	}
}

// 出错的副本要有请求去试才知道好没好。一直没有请求时，不能一直说正在用备用。
func TestFallbackQuiet(t *testing.T) { // 2-L6
	g := newRig(t)
	g.replica("dep", dead)
	g.engine("spare", engine.Config{})
	g.spare("spare")
	if c, _ := g.target(); c != 200 {
		t.Fatal(c)
	}
	for at, want := range map[time.Duration]string{ejectFor + time.Second: "spare", quietHold - time.Second: "spare"} {
		if g.clock.Store(int64(at)); g.using() != want {
			t.Error(at, g.using())
		}
	}
	if g.clock.Store(int64(quietHold + time.Second)); g.using() != "" {
		t.Error("应当结束了")
	}
	g.clock.Store(0)
	g.target()
	g.spare() // 去掉了备用目标
	if g.using() != "" {
		t.Error("没有备用目标了")
	}
}

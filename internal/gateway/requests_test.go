// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/encoding/prototext"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

// logs 等请求处理完，返回并清空请求记录。
func (g *rig) logs() []*pb.RequestLog {
	g.t.Helper()
	wait(g.t, "请求处理完", func() bool { return g.active.Load() == 0 })
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.logged
	g.logged = nil
	return out
}

// 响应头、错误信息、网关日志、请求记录、转给引擎的请求，都是同一个编号。
func TestRequestID(t *testing.T) { // 2-K2
	var logs syncBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	g := newRig(t)
	seen := make(chan string, 10)
	g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		seen <- r.Header.Get(headerRequest)
		w.Header().Set(headerRequest, "engine-own-id") // 引擎自己的编号不能盖掉网关的
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {}\n\n")
		_ = http.NewResponseController(w).Flush()
		if r.Header.Get("X-Break") != "" {
			panic(http.ErrAbortHandler)
		}
	})))
	for _, c := range []struct {
		name, given string
		keep        bool
	}{
		{"没有给", "", false}, {"合规", "Order-7_a.b:c", true}, {"正好 128 个字符", strings.Repeat("a", 128), true},
		{"太长", strings.Repeat("a", 129), false}, {"有空格", "a b", false}, {"有中文", "编号", false}, {"像日志注入", `a" level=ERROR`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, breaks := range []string{"", "1"} {
				_, body, h := g.do("POST", "/v1/chat/completions", `{"model":"svc","messages":[],"stream":true}`, header(headerRequest, c.given), header("X-Break", breaks))
				id := h.Get(headerRequest)
				if len(h.Values(headerRequest)) != 1 || id == "" || (id == c.given) != c.keep || !requestIDs.MatchString(id) {
					t.Fatal("响应头里的编号不对", h.Values(headerRequest))
				}
				if got := <-seen; got != id {
					t.Fatalf("转给引擎的编号是 %q，响应头是 %q", got, id)
				}
				rs := g.logs()
				if breaks == "" {
					if len(rs) != 0 {
						t.Fatal("成功而且不慢的请求不该记", rs)
					}
					continue
				}
				if !strings.Contains(body, "请求编号 "+id) || !strings.Contains(logs.String(), "request="+id+" ") {
					t.Fatal("错误信息或网关日志里没有编号", body, logs.String())
				}
				if len(rs) != 1 || rs[0].Id != id || rs[0].Code != codeDisconnected || rs[0].Stage != stageGenerate || rs[0].Status != 502 {
					t.Fatal(rs)
				}
			}
		})
	}
	// 网关自己的错误，两种格式里都有。
	for path, want := range map[string]string{"/v1/chat/completions": "", "/v1/messages": `"request_id":"r-9"`} {
		_, body, h := g.do("POST", path, `{"model":"none","messages":[]}`, header(headerRequest, "r-9"))
		if h.Get(headerRequest) != "r-9" || !strings.Contains(body, "（请求编号 r-9）") || !strings.Contains(body, want) {
			t.Error(path, h, body)
		}
	}
}

func TestRequestLog(t *testing.T) { // 2-K2
	const secret = "不能记下来的提示词"
	g := newRig(t)
	e := g.engine("dep", engine.Config{TTFT: 30 * time.Millisecond, TokenInterval: time.Millisecond})
	g.snap.Services = append(g.snap.Services, &pb.GwService{Name: "picky", Targets: []*pb.GwTarget{{Deployment: "picky", Weight: 1}}},
		&pb.GwService{Name: "empty", Targets: []*pb.GwTarget{{Deployment: "none", Weight: 1}}},
		&pb.GwService{Name: "lost", Targets: []*pb.GwTarget{{Deployment: "gone", Weight: 1}}},
		&pb.GwService{Name: "short", RequestTimeoutMs: 50, StreamIdleMs: 50, Targets: []*pb.GwTarget{{Deployment: "stuck", Weight: 1}}})
	g.snap.Keys = append(g.snap.Keys, &pb.GwKey{Id: "k2", Hash: wire.HashKey("yk-limited"), Rpm: 1}, &pb.GwKey{Id: "k3", Hash: wire.HashKey("yk-old"), ExpiresUnix: 1},
		&pb.GwKey{Id: "bench", Hash: wire.HashKey("yk-bench"), Benchmark: true})
	g.replica("gone", dead)
	g.replica("picky", serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.Copy(w, r.Body) // 引擎的错误信息里常常带着请求的内容
	})))
	g.engine("stuck", engine.Config{TTFT: time.Hour})
	g.snap.SlowFirstTokenMs, g.snap.SlowRequestMs = 10_000, 10_000
	g.p.Apply(g.snap)
	body := func(model, more string) string {
		return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]%s}`, model, secret, more)
	}
	ask := func(body string, opts ...opt) *pb.RequestLog {
		t.Helper()
		_, _, _ = g.do("POST", "/v1/chat/completions", body, opts...)
		rs := g.logs()
		if len(rs) != 1 {
			t.Fatal("应该正好记一条", rs)
		}
		if s := prototext.Format(rs[0]); strings.Contains(s, "提示词") || strings.Contains(s, `\350\257\215`) {
			t.Fatal("记录里有请求的内容", s)
		}
		return rs[0]
	}
	_, _, _ = g.do("POST", "/v1/chat/completions", body("svc", ""), auth("yk-limited"))
	if rs := g.logs(); len(rs) != 0 {
		t.Fatal("成功而且不慢的请求不该记", rs)
	}
	for _, c := range []struct {
		name, body   string
		opts         []opt
		status       int32
		code, stage  string
		key, service string
		model, dep   string
	}{
		{"没有密钥", body("svc", ""), []opt{header("Authorization", "")}, 401, "missing_api_key", stageAuth, "", "", "", ""},
		{"密钥过期", body("svc", ""), []opt{auth("yk-old")}, 401, "expired_api_key", stageAuth, "", "", "", ""},
		{"限流", body("svc", ""), []opt{auth("yk-limited")}, 429, "rate_limit_exceeded", stageLimit, "k2", "", "", ""},
		{"请求体不对", `{"model":` + secret, nil, 400, "invalid_request", stageRead, "k1", "", "", ""},
		{"没有这个服务", `{"model":"no\u0000pe","messages":[]}`, nil, 404, "model_not_found", stageRoute, "k1", "", "nope", ""},
		{"没有副本", body("empty", ""), nil, 503, "no_available_replica", stagePick, "k1", "empty", "", ""},
		{"连不上副本", body("lost", ""), nil, 502, "replica_unreachable", stageConnect, "k1", "lost", "", "gone"},
		{"引擎拒绝", body("picky", ""), nil, 400, codeReplica, stageWait, "k1", "picky", "", "picky"},
		{"引擎卡住", body("short", ""), nil, 504, "request_timeout", stageWait, "k1", "short", "", "stuck"},
		{"流式卡住", body("short", `,"stream":true`), nil, 504, "stream_idle_timeout", stageWait, "k1", "short", "", "stuck"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := ask(c.body, c.opts...)
			if r.Status != c.status || r.Code != c.code || r.Stage != c.stage || r.KeyId != c.key || r.Service != c.service || r.Model != c.model || r.Deployment != c.dep || r.Endpoint != "/v1/chat/completions" {
				t.Fatal(r)
			}
			if _, ok := r.Stages[c.stage]; !ok || r.LatencyMs <= 0 || (c.dep != "") != (r.Attempts == 1 && r.ReplicaIndex == 1 && r.ReplicaId != "") {
				t.Fatal("没有写明每一步用了多久，或由谁处理", r)
			}
		})
	}
	t.Run("慢", func(t *testing.T) {
		g.snap.SlowFirstTokenMs, g.snap.SlowRequestMs = 20, 0
		g.p.Apply(g.snap)
		if _, _, _ = g.do("POST", "/v1/chat/completions", body("svc", "")); len(g.logs()) != 0 {
			t.Fatal("非流式的不看首 token")
		}
		r := ask(body("svc", `,"stream":true`))
		if r.Status != 200 || r.Code != "" || r.Stage != stageWait || r.TtftMs < 20 || r.Stages[stageWait] < 20 || r.OutputTokens == 0 || !r.Stream {
			t.Fatal(r)
		}
		g.snap.SlowFirstTokenMs, g.snap.SlowRequestMs = 0, 20
		g.p.Apply(g.snap)
		if _, _, _ = g.do("POST", "/v1/chat/completions", body("svc", `,"stream":true`)); len(g.logs()) != 0 {
			t.Fatal("流式的不看总时间")
		}
		if r := ask(body("svc", "")); r.Stage != stageWait || r.TtftMs != 0 || r.Stream || r.LatencyMs < 20 {
			t.Fatal(r)
		}
		if _, _, _ = g.do("POST", "/v1/chat/completions", body("svc", ""), auth("yk-bench")); len(g.logs()) != 0 {
			t.Fatal("压测的请求不记")
		}
	})
	t.Run("换副本后成功", func(t *testing.T) {
		g.snap.SlowFirstTokenMs, g.snap.SlowRequestMs = 0, 1
		g.p.Apply(g.snap)
		e.SetBusy(true)
		g.engine("dep", engine.Config{TTFT: 5 * time.Millisecond})
		for range 10 {
			if r := ask(body("svc", "")); r.Attempts == 2 {
				if r.ReplicaIndex != 2 || r.Status != 200 {
					t.Fatal("应该写最后处理它的副本", r)
				}
				return
			}
		}
		t.Fatal("没有遇到要重试的请求")
	})
	t.Run("调用方断开", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		g.snap.Services[4].RequestTimeoutMs = 0
		g.p.Apply(g.snap)
		if r, err := g.open(ctx, "POST", "/v1/chat/completions", body("short", "")); err == nil {
			_ = r.Body.Close()
			t.Fatal("应该等到断开")
		}
		if rs := g.logs(); len(rs) != 1 || rs[0].Status != statusClientClosed || rs[0].Code != codeClientClosed || rs[0].Stage != stageWait {
			t.Fatal(rs)
		}
	})
}

// 实时会话正常结束不记；副本没有说再见就断开，要记下来。
func TestSessionLog(t *testing.T) { // 2-K2
	g := newRig(t)
	drop := make(chan struct{})
	g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		select {
		case <-drop:
			_ = c.CloseNow()
		case <-c.CloseRead(context.WithoutCancel(r.Context())).Done():
		}
	})))
	c, resp, err := g.dialWS("?model=svc", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + userKey}, headerRequest: {"ws-1"}}})
	if err != nil || resp.Header.Get(headerRequest) != "ws-1" {
		t.Fatal(resp, err)
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	if rs := g.logs(); len(rs) != 0 {
		t.Fatal(rs)
	}
	c, _, err = g.dialWS("?model=svc", withKey(userKey)) // 调用方直接断线，也不是副本的错
	if err != nil {
		t.Fatal(err)
	}
	_ = c.CloseNow()
	if rs := g.logs(); len(rs) != 0 {
		t.Fatal(rs)
	}
	c, _, err = g.dialWS("?model=svc", withKey(userKey))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	close(drop)
	_, _, _ = c.Read(t.Context())
	if rs := g.logs(); len(rs) != 1 || rs[0].Status != 101 || rs[0].Code != codeDisconnected || rs[0].Stage != stageGenerate || rs[0].ReplicaIndex != 1 {
		t.Fatal(rs)
	}
}

// 有人一直刷错误、同时有很多长回答时，别人失败的请求照样记得下来。
func TestLogCaps(t *testing.T) { // 2-K2
	dir := t.TempDir()
	r, err := newRecorder(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(60_000, 0)
	r.now = func() time.Time { return now }
	failedBy := func(key string) *pb.RequestLog { return &pb.RequestLog{KeyId: key, Status: 429, Code: "x", Id: key} }
	for range 5000 {
		r.log(failedBy("noisy"))
		r.log(failedBy("")) // 密钥不对的
	}
	for i := range 3000 {
		r.log(&pb.RequestLog{KeyId: fmt.Sprintf("long-%d", i%30), Status: 200})
	}
	r.log(failedBy("victim"))
	now = now.Add(time.Minute)
	r.log(failedBy("noisy")) // 下一分钟重新计数
	r.flush(true)
	var got []*pb.RequestLog
	omitted := map[string][2]int64{}
	bs := 0
	for b := r.next(); b != nil; b = r.next() {
		bs++
		got = append(got, b.Requests...)
		for _, o := range b.Omitted {
			if o.Minute != 1000 {
				t.Error(o)
			}
			x := omitted[o.KeyId]
			omitted[o.KeyId] = [2]int64{x[0] + o.Failed, x[1] + o.Slow}
		}
	}
	n := map[string]int{}
	for _, x := range got {
		n[x.KeyId]++
	}
	if len(got) != 100+100+1000+1+1 || n["noisy"] != 101 || n[""] != 100 || n["victim"] != 1 || bs != 1 {
		t.Fatal(len(got), n, bs)
	}
	slow := int64(0)
	for k, x := range omitted {
		if strings.HasPrefix(k, "long-") {
			slow += x[1]
		}
	}
	if omitted["noisy"] != [2]int64{4900, 0} || omitted[""] != [2]int64{4900, 0} || slow != 2000 {
		t.Fatal(omitted)
	}

	t.Run("磁盘写不进去时不丢", func(t *testing.T) {
		r.dir = dir + "/none"
		for range 150 {
			r.log(failedBy("disk"))
		}
		r.flush(true)
		r.log(failedBy("disk"))
		if err := os.MkdirAll(r.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		r.flush(true)
		for b := r.next(); b != nil; b = r.next() {
			if len(b.Requests) == 100 {
				sum := int64(0)
				for _, o := range b.Omitted {
					sum += o.Failed
				}
				if sum != 51 {
					t.Fatal(b.Omitted)
				}
				return
			}
		}
		t.Fatal("没有写下来")
	})
	t.Run("积压太多时把空间留给用量", func(t *testing.T) {
		now = now.Add(time.Minute)
		r.bytes = maxSpoolBytes / 2
		r.log(failedBy("late"))
		if len(r.logs.requests) != 0 || len(r.logs.omitted) != 1 {
			t.Fatal(r.logs)
		}
	})
}

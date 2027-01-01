// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

// gauge 数一个副本同时在处理几个请求，记下每个请求从到达到第一个字节用了多久。
type gauge struct {
	next http.Handler
	mu   sync.Mutex
	now  int
	most int
	ttft []time.Duration
}

type firstWrite struct {
	http.ResponseWriter
	once func()
}

func (w firstWrite) Write(b []byte) (int, error) { w.once(); return w.ResponseWriter.Write(b) }
func (w firstWrite) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w firstWrite) Flush()                      { w.ResponseWriter.(http.Flusher).Flush() }

func (g *gauge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	at := time.Now()
	g.mu.Lock()
	g.now++
	g.most = max(g.most, g.now)
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.now--; g.mu.Unlock() }()
	g.next.ServeHTTP(firstWrite{w, sync.OnceFunc(func() { g.mu.Lock(); g.ttft = append(g.ttft, time.Since(at)); g.mu.Unlock() })}, r)
}

func (g *gauge) take() (most int, ttft []time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	most, ttft = g.most, g.ttft
	g.most, g.ttft = g.now, nil
	return most, ttft
}

func (g *gauge) running() int { g.mu.Lock(); defer g.mu.Unlock(); return g.now }

// desk 是一个听指挥的副本：请求到了就停住，放一个才完成一个。
type desk struct {
	gauge
	mu    sync.Mutex
	order []string // 按到达的次序记下请求里的 user
	let   chan struct{}
}

func newDesk() *desk {
	d := &desk{let: make(chan struct{}, 1000)}
	d.next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, who, _ := strings.Cut(string(b), `"user":"`)
		who, _, _ = strings.Cut(who, `"`)
		d.mu.Lock()
		d.order = append(d.order, who)
		d.mu.Unlock()
		select {
		case <-d.let:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	})
	return d
}

func (d *desk) seen() []string { d.mu.Lock(); defer d.mu.Unlock(); return slices.Clone(d.order) }

func (d *desk) finish(n int) {
	for range n {
		d.let <- struct{}{}
	}
}

// crowd 是发出去、还没等到结果的请求。
type crowd struct {
	wg   sync.WaitGroup
	mu   sync.Mutex
	code map[int]int
	body []string
}

func (c *crowd) codes() map[int]int { c.wg.Wait(); return c.code }

func (g *rig) send(c *crowd, ctx context.Context, n int, user string, opts ...opt) { //nolint:revive // 测试
	if c.code == nil {
		c.code = map[int]int{}
	}
	for range n {
		c.wg.Go(func() {
			r, err := g.open(ctx, "POST", "/v1/chat/completions", `{"model":"svc","messages":[],"user":"`+user+`"}`, opts...)
			status, b := 0, []byte(nil)
			if err == nil {
				b, _ = io.ReadAll(r.Body)
				_ = r.Body.Close()
				status = r.StatusCode
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			c.code[status]++
			c.body = append(c.body, string(b))
		})
	}
}

func (g *rig) queued() int64 { return g.p.bal.waiting(nil)["svc"] }

func (g *rig) deployment(name string) *pb.GwDeployment {
	for _, d := range g.snap.Deployments {
		if d.Name == name {
			return d
		}
	}
	g.t.Fatal("没有部署 " + name)
	return nil
}

func ptr[T any](v T) *T { return &v }

// 容量 100 个并发，来 400 个：处理 100 个，排 100 个，其他的马上知道现在忙。
func TestOverload(t *testing.T) { // 2-M1
	g := newRig(t)
	e := &gauge{next: engine.New(engine.Config{Served: "dep", APIKey: engineKey, TTFT: 200 * time.Millisecond, TokenInterval: 20 * time.Millisecond, Tokens: 10, MaxRunning: 100})}
	g.replica("dep", serve(t, e))
	burst := func(n int) (codes map[int]int, most int, p95 time.Duration, refused []time.Duration) {
		e.take()
		codes = map[int]int{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				at := time.Now()
				r, err := g.open(t.Context(), "POST", "/v1/chat/completions", `{"model":"svc","messages":[],"stream":true}`)
				if err != nil {
					t.Error(err)
					return
				}
				b, _ := io.ReadAll(r.Body)
				_ = r.Body.Close()
				took := time.Since(at)
				mu.Lock()
				defer mu.Unlock()
				if codes[r.StatusCode]++; r.StatusCode == 503 {
					refused = append(refused, took)
					if code(string(b)) != "overloaded" || r.Header.Get("Retry-After") == "" {
						t.Errorf("%s %v", b, r.Header)
					}
				} else if !strings.Contains(string(b), "[DONE]") {
					t.Errorf("%s", b)
				}
			})
		}
		wg.Wait()
		m, d := e.take()
		return codes, m, percentile(d, 0.95), refused
	}
	_, _, usual, _ := burst(100)
	codes, most, p95, _ := burst(400)
	t.Logf("平时首 token p95 %v；没有上限时来 400 个：%v，同时处理 %d，首 token p95 %v", usual, codes, most, p95)
	if codes[200] != 400 || most < 350 || p95 < 2*usual {
		t.Error("没有设上限时应全部转发，引擎自己排队")
	}
	g.deployment("dep").MaxInflight = 100
	g.p.Apply(g.snap)
	codes, most, p95, refused := burst(400)
	t.Logf("上限 100 时来 400 个：%v，同时处理 %d，首 token p95 %v，拒绝用了 p95 %v", codes, most, p95, percentile(refused, 0.95))
	if codes[200] != 200 || codes[503] != 200 || most != 100 {
		t.Errorf("应处理 100 个、排队 100 个、拒绝 200 个：%v，同时处理 %d", codes, most)
	}
	if p95 > 2*usual {
		t.Errorf("被接受的请求变慢了：%v，平时 %v", p95, usual)
	}
	if n := g.queued(); n != 0 || len(g.p.bal.lanes) != 0 {
		t.Errorf("队没有清空：%d", n)
	}
}

// 队满马上拒绝，等太久也拒绝；调用方断开就让出位置。
func TestQueue(t *testing.T) { // 2-M1
	g := newRig(t)
	g.snap.Keys[0].Project = "p"
	d := newDesk()
	g.replica("dep", serve(t, d))
	g.deployment("dep").MaxInflight = 2
	svc := g.snap.Services[0]
	svc.MaxQueue, svc.QueueTimeoutMs = ptr(int32(3)), 60_000
	g.p.Apply(g.snap)
	var in, line, gone crowd
	ctx, cancel := context.WithCancel(t.Context())
	g.send(&in, t.Context(), 2, "a")
	wait(t, "两个在处理", func() bool { return d.running() == 2 })
	g.send(&line, t.Context(), 2, "b")
	g.send(&gone, ctx, 1, "c")
	wait(t, "三个在排队", func() bool { return g.queued() == 3 })
	for range 20 {
		at := time.Now()
		c, b := g.chat()
		if took := time.Since(at); c != 503 || code(b) != "overloaded" || !strings.Contains(b, "排队的也满了") || took > 100*time.Millisecond {
			t.Fatalf("%d %s %v", c, b, took)
		}
	}
	wait(t, "记下用量", func() bool { return g.count() == 20 })
	if r := g.records[19]; !r.Rejected || r.Status != 503 || r.ReplicaId != "" {
		t.Errorf("%+v", r)
	}
	if s := g.p.overload.services(g.p.now()); !slices.Equal(s, []string{"svc"}) {
		t.Error(s)
	}
	cancel()
	wait(t, "断开的让出位置", func() bool { return g.queued() == 2 })
	g.send(&line, t.Context(), 1, "d")
	wait(t, "后来的补上", func() bool { return g.queued() == 3 })
	for i := range 3 { // 一次放一个，到达的顺序才等于出队的顺序
		d.finish(1)
		wait(t, "下一个补上", func() bool { return len(d.seen()) == 3+i })
	}
	d.finish(2)
	if in.codes()[200] != 2 || line.codes()[200] != 3 || !slices.Equal(d.seen()[2:], []string{"b", "b", "d"}) {
		t.Error(in.code, line.code, d.seen())
	}
	if m, _ := d.take(); m != 2 {
		t.Errorf("同时处理了 %d 个", m)
	}
	if n := g.p.limits.counters["project/p"]; n != nil && n.own.inflight != 0 {
		t.Error("在途数没有归还")
	}

	// 等太久。
	svc.QueueTimeoutMs = 150
	g.p.Apply(g.snap)
	g.send(&in, t.Context(), 2, "a")
	wait(t, "两个在处理", func() bool { return d.running() == 2 })
	at := time.Now()
	c, b := g.chat()
	if took := time.Since(at); c != 503 || code(b) != "overloaded" || !strings.Contains(b, "还没有轮到") || took < 150*time.Millisecond || took > time.Second {
		t.Errorf("%d %s %v", c, b, took)
	}
	wait(t, "记录卡在排队", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return slices.ContainsFunc(g.logged, func(l *pb.RequestLog) bool { return l.Stage == stageQueue && l.Code == "overloaded" })
	})
	// 不排队。
	svc.MaxQueue = ptr(int32(0))
	g.p.Apply(g.snap)
	if c, b := g.chat(); c != 503 || !strings.Contains(b, "不排队") {
		t.Errorf("%d %s", c, b)
	}
	// 上限改大，立刻生效；改成不限，排着的都放行。
	svc.MaxQueue, svc.QueueTimeoutMs = nil, 0
	g.p.Apply(g.snap)
	g.send(&line, t.Context(), 2, "e")
	wait(t, "默认排队数等于上限", func() bool { return g.queued() == 2 })
	if c, _ := g.chat(); c != 503 {
		t.Error("默认最多 2 个在排队")
	}
	g.deployment("dep").MaxInflight = 3
	g.p.Apply(g.snap)
	wait(t, "多放一个", func() bool { return d.running() == 3 && g.queued() == 1 })
	g.deployment("dep").MaxInflight = 0
	g.p.Apply(g.snap)
	wait(t, "全部放行", func() bool { return d.running() == 4 && g.queued() == 0 })
	d.finish(4)
	in.wg.Wait()
	line.wg.Wait()
	g.clock.Add(int64(time.Hour))
	if s := g.p.overload.services(g.p.now()); len(s) != 0 {
		t.Error("过了一分钟应该算恢复：", s)
	}
}

// 流式请求排队的时间不算“太久没有新内容”。
func TestQueueIdle(t *testing.T) { // 2-M1
	g := newRig(t)
	g.engine("dep", engine.Config{TTFT: 250 * time.Millisecond, Tokens: 1})
	g.deployment("dep").MaxInflight = 1
	g.snap.Services[0].StreamIdleMs = 400
	g.snap.Services[0].MaxQueue = ptr(int32(10))
	g.p.Apply(g.snap)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if c, b, _ := g.do("POST", "/v1/chat/completions", `{"model":"svc","messages":[],"stream":true}`); c != 200 || !strings.Contains(b, "[DONE]") {
				t.Errorf("%d %s", c, b)
			}
		})
	}
	wg.Wait()
}

func (g *rig) keys(priority ...int32) {
	for i, p := range priority {
		name := fmt.Sprintf("yk-%d", i)
		g.snap.Keys = append(g.snap.Keys, &pb.GwKey{Id: name, Hash: wire.HashKey(name), Priority: p})
	}
	g.p.Apply(g.snap)
}

// 同一级里按密钥轮流；几级之间按 8 : 4 : 1。
func TestQueueFair(t *testing.T) { // 2-M2
	g := newRig(t)
	d := newDesk()
	g.replica("dep", serve(t, d))
	g.deployment("dep").MaxInflight = 1
	g.snap.Services[0].MaxQueue = ptr(int32(1000))
	g.keys(0, 1, 0, -1)
	var c crowd
	g.send(&c, t.Context(), 1, "first")
	wait(t, "一个在处理", func() bool { return d.running() == 1 })
	g.send(&c, t.Context(), 50, "bulk")
	wait(t, "排满", func() bool { return g.queued() == 50 })
	g.send(&c, t.Context(), 1, "one", auth("yk-0"))
	wait(t, "另一个密钥也来了", func() bool { return g.queued() == 51 })
	d.finish(3)
	wait(t, "处理了三个", func() bool { return len(d.seen()) == 4 })
	if s := d.seen(); !slices.Contains(s[:3], "one") {
		t.Errorf("另一个密钥的请求应在下一轮处理：%v", s)
	}
	d.finish(48)
	wait(t, "都处理完", func() bool { return d.running() == 1 && g.queued() == 0 })

	for i, name := range []string{"high", "normal", "low"} {
		g.send(&c, t.Context(), 39, name, auth(fmt.Sprintf("yk-%d", i+1)))
	}
	wait(t, "三级都排满", func() bool { return g.queued() == 3*39 })
	d.finish(26)
	wait(t, "处理了 26 个", func() bool { return len(d.seen()) == 52+26 })
	got := map[string]int{}
	for _, s := range d.seen()[52:] {
		got[s]++
	}
	t.Logf("持续过载时前 26 个：%v", got)
	if got["high"] != 16 || got["normal"] != 8 || got["low"] != 2 {
		t.Error("比例应为 8 : 4 : 1")
	}
	d.finish(3*39 - 25)
	if n := c.codes(); n[200] != 52+3*39 {
		t.Error(n)
	}
}

// 同一个服务里还有空位的先用；都满了才去备用目标。
func TestQueueElsewhere(t *testing.T) { // 2-M1
	g := newRig(t)
	desks := map[string]*desk{}
	for _, n := range []string{"dep", "two", "zero", "spare"} {
		desks[n] = newDesk()
		g.replica(n, serve(t, desks[n]))
		g.deployment(n).MaxInflight = 1
	}
	svc := g.snap.Services[0]
	svc.Targets = append(svc.Targets, &pb.GwTarget{Deployment: "two", Weight: 1}, &pb.GwTarget{Deployment: "zero"})
	svc.Fallback = []*pb.GwTarget{{Deployment: "spare"}}
	svc.MaxQueue = ptr(int32(1))
	g.p.Apply(g.snap)
	var c crowd
	g.send(&c, t.Context(), 2, "a")
	wait(t, "两个部署各一个", func() bool { return desks["dep"].running() == 1 && desks["two"].running() == 1 })
	g.send(&c, t.Context(), 1, "b")
	wait(t, "一个在排队", func() bool { return g.queued() == 1 })
	g.send(&c, t.Context(), 1, "c")
	wait(t, "排不上的去备用", func() bool { return desks["spare"].running() == 1 })
	if s := g.p.overload.services(g.p.now()); len(s) != 0 {
		t.Error("备用目标接住了，不算过载")
	}
	if code, b := g.chat(); code != 503 || !strings.Contains(b, `"overloaded"`) {
		t.Errorf("备用也满了：%d %s", code, b)
	}
	if desks["zero"].running() != 0 {
		t.Error("权重是 0 的不去")
	}
	desks["two"].finish(1) // 哪个先空就去哪个
	wait(t, "去先空出来的", func() bool { return len(desks["two"].seen()) == 2 })
	for _, x := range desks {
		x.finish(5)
	}
	if n := c.codes(); n[200] != 4 {
		t.Error(n)
	}
	if f := g.p.fallbacks(); len(f) != 1 || !f[0].Busy {
		t.Errorf("应记下是因为忙才用备用：%+v", f)
	}
}

// 能用的副本都没了，排队的马上知道；新的副本好了，马上去新的。只能去某个副本的不挡住别人。
func TestQueueReplicas(t *testing.T) { // 2-M1
	g := newRig(t)
	one, two := newDesk(), newDesk()
	r1 := g.replica("dep", serve(t, one))
	g.deployment("dep").MaxInflight = 1
	g.snap.Services[0].MaxQueue = ptr(int32(5))
	g.p.Apply(g.snap)
	var in, line crowd
	g.send(&in, t.Context(), 1, "a")
	wait(t, "一个在处理", func() bool { return one.running() == 1 })
	g.send(&line, t.Context(), 2, "b")
	wait(t, "两个在排队", func() bool { return g.queued() == 2 })
	r2 := g.replica("dep", serve(t, two))
	wait(t, "新副本马上接上", func() bool { return two.running() == 1 && g.queued() == 1 })
	r1.State, r2.State = "draining", "draining"
	g.p.Apply(g.snap)
	wait(t, "没有副本了就别等", func() bool { return g.queued() == 0 })
	one.finish(1)
	two.finish(1)
	if n := line.codes(); in.codes()[200] != 1 || n[200] != 1 || n[503] != 1 || !slices.ContainsFunc(line.body, func(b string) bool { return code(b) == "no_available_replica" }) {
		t.Error(n, line.body)
	}

	// 调用方收到回答时，网关可能还没把名额还回去。
	wait(t, "名额都还了", func() bool {
		g.p.bal.mu.Lock()
		defer g.p.bal.mu.Unlock()
		return g.p.bal.replicas[r1.Id].inflight == 0 && g.p.bal.replicas[r2.Id].inflight == 0
	})
	r1.State, r2.State = "ready", "ready"
	g.p.Apply(g.snap)
	targets := []target{{deployment: "dep", weight: 1}}
	path := "/v1/chat/completions"
	a, err := g.p.bal.pick(choice{targets: targets, path: path, only: r1.Id, sticky: true})
	if err != nil {
		t.Fatal(err)
	}
	b, err := g.p.bal.pick(choice{targets: targets, path: path})
	if err != nil {
		t.Fatal(err)
	}
	order := make(chan string, 2)
	join := func(name, only string) {
		go func() {
			l, err := g.p.bal.acquire(t.Context(), waiter{choice: choice{targets: targets, path: path, only: only, sticky: only != ""}, service: "svc", key: "k", most: 9}, time.Now().Add(5*time.Second), func() {})
			if err != nil {
				t.Error(err)
			} else {
				l.release()
			}
			order <- name
		}()
	}
	join("sticky", r1.Id)
	wait(t, "一个在排队", func() bool { return g.queued() == 1 })
	join("any", "")
	wait(t, "两个在排队", func() bool { return g.queued() == 2 })
	b.release()
	if got := <-order; got != "any" {
		t.Error("只能去副本 1 的请求挡住了别人")
	}
	a.release()
	if got := <-order; got != "sticky" {
		t.Error(got)
	}
}

// 轮到过、但那个副本连不上的，回来排在最前面。
func TestQueueRetry(t *testing.T) { // 2-M1
	g := newRig(t)
	d := newDesk()
	g.replica("dep", serve(t, d))
	g.deployment("dep").MaxInflight = 1
	g.snap.Services[0].MaxQueue = ptr(int32(1))
	g.p.Apply(g.snap)
	var c crowd
	g.send(&c, t.Context(), 1, "a")
	wait(t, "一个在处理", func() bool { return d.running() == 1 })
	g.send(&c, t.Context(), 1, "b")
	wait(t, "一个在排队", func() bool { return g.queued() == 1 })
	g.replica("dep", dead)
	wait(t, "去了坏的那个，又回来排队", func() bool { _, e := g.p.bal.stats(); return len(e) == 1 && g.queued() == 1 })
	d.finish(2)
	if n := c.codes(); n[200] != 2 {
		t.Error(n, c.body)
	}
}

// 压测和实时会话不受限制，也不占位置。
func TestQueueExempt(t *testing.T) { // 2-M1
	g := newRig(t)
	g.engine("dep", engine.Config{TTFT: time.Hour})
	g.deployment("dep").MaxInflight = 1
	g.snap.Services[0].MaxQueue = ptr(int32(0))
	g.p.Apply(g.snap)
	for range 3 {
		w, _, err := g.ws("?model=svc")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = w.CloseNow() }()
	}
	if b := g.p.bal.replicas["dep-1"]; b.busy != 0 {
		t.Error(b.busy)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var c crowd
	g.send(&c, ctx, 1, "a")
	wait(t, "普通请求照样能进", func() bool { g.p.bal.mu.Lock(); defer g.p.bal.mu.Unlock(); return g.p.bal.replicas["dep-1"].busy == 1 })
	if s, _ := g.chat(); s != 503 {
		t.Error(s)
	}
}

// hubOf 代替控制面，把几个网关的计数合起来。
func hubOf(t *testing.T, delay time.Duration, ps ...*Proxy) (cut func(i int)) {
	var mu sync.Mutex
	counts := make([]map[string]*pb.LimitCount, len(ps))
	off := make([]atomic.Bool, len(ps))
	share := func(i int, seq int64, subjects map[string]bool) {
		if off[i].Load() {
			return
		}
		out := &pb.LimitShare{Seq: seq}
		mu.Lock()
		for s := range subjects {
			sum := &pb.LimitCount{Subject: s}
			for j := range ps {
				if x := counts[j][s]; j != i && x != nil {
					sum.Inflight += x.Inflight
				}
			}
			out.Others = append(out.Others, sum)
		}
		mu.Unlock()
		ps[i].limits.receive(out)
	}
	ask := func(i int) {
		s := &pb.GatewayStats{}
		if off[i].Load() || !ps[i].limits.report(s) {
			return
		}
		time.Sleep(delay)
		subjects := map[string]bool{}
		mu.Lock()
		if counts[i] == nil {
			counts[i] = map[string]*pb.LimitCount{}
		}
		for _, x := range s.Limits {
			counts[i][x.Subject], subjects[x.Subject] = x, true
		}
		mu.Unlock()
		for j := range ps {
			if j != i {
				share(j, 0, subjects)
			}
		}
		time.Sleep(delay)
		share(i, s.LimitsSeq, nil)
	}
	for i, p := range ps {
		ask(i)
		go func() {
			for {
				select {
				case <-t.Context().Done():
					return
				case <-p.limits.kick:
				case <-time.After(time.Second):
				}
				ask(i)
			}
		}()
	}
	return func(i int) { off[i].Store(true); ps[i].limits.disconnected() }
}

// twin 是两个网关，前面是同一个副本。
func twin(t *testing.T, limit int32, h http.Handler) (a, b *rig) {
	addr := serve(t, h)
	rigs := [2]*rig{}
	for i := range rigs {
		g := newRig(t)
		g.snap.GatewayCount = 2
		g.replica("dep", addr)
		g.deployment("dep").MaxInflight = limit
		g.snap.Services[0].MaxQueue, g.snap.Services[0].QueueTimeoutMs = ptr(int32(2000)), 60_000
		g.p.Apply(g.snap)
		rigs[i] = g
	}
	hubOf(t, 2*time.Millisecond, rigs[0].p, rigs[1].p)
	return rigs[0], rigs[1]
}

// 一个网关排满时，从另一个进来的不用等前一个排空。上限很小时也不会超。
func TestQueueTwoGateways(t *testing.T) { // 2-M1、2-M2
	for _, limit := range []int32{1, 2, 3, 20} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			t.Parallel()
			const each = 20 * time.Millisecond
			d := &gauge{next: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(each)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[]}`)
			})}
			a, b := twin(t, limit, d)
			var bulk crowd
			total := int(limit) * 60
			a.send(&bulk, t.Context(), total, "a")
			wait(t, "排满", func() bool { return a.queued() > int64(total)/2 })
			var late []time.Duration
			for range 5 {
				at := time.Now()
				if c, s := b.chat(); c != 200 {
					t.Fatal(c, s)
				}
				late = append(late, time.Since(at))
			}
			left := a.queued()
			slices.Sort(late)
			most, _ := d.take()
			t.Logf("上限 %d：另一个网关的 5 个请求用了 %v，那时前一个还在排 %d 个；同时处理 %d 个", limit, late, left, most)
			if left == 0 {
				t.Error("等到前一个排空才处理")
			}
			if late[2] > 500*time.Millisecond {
				t.Error("等得太久")
			}
			if int32(most) > limit+max(0, limit/20) {
				t.Error("超过上限")
			}
			if n := bulk.codes(); n[200] != total {
				t.Error(n)
			}
			if m, _ := d.take(); int32(m) > limit+max(0, limit/20) {
				t.Error("超过上限", m)
			}
		})
	}
}

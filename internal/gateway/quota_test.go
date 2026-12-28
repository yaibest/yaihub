// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

// quotaRig 是一个带三层额度的网关：密钥 k1 是 uma 在项目 red 的个人密钥。
func quotaRig(t *testing.T, key, person, project *pb.GwQuota) *rig {
	g := newRig(t)
	g.snap.Services[0].Project = "red"
	g.snap.Keys[0].Project, g.snap.Keys[0].Person, g.snap.Keys[0].Quota = "red", "uma", key
	g.snap.Projects = []*pb.GwProject{{Name: "red", PersonQuota: person, Quota: project}}
	g.p.quotas.now = func() time.Time { return time.Now().Add(time.Duration(g.clock.Load())) }
	record := g.p.record
	g.p.record = func(r *pb.RequestRecord) { record(r); g.p.quotas.add(r) }
	g.p.quotas.receive(&pb.QuotaUpdate{Full: true})
	return g
}

func today(b *quotaBook) string { return b.now().In(b.zone).Format(time.DateOnly) }

func TestQuotaLayers(t *testing.T) { // 2-L3
	five := &pb.GwQuota{Requests: 5}
	for _, c := range []struct {
		name                 string
		key, person, project *pb.GwQuota
		want                 []string
	}{
		{"密钥", five, &pb.GwQuota{Requests: 9}, &pb.GwQuota{Requests: 9}, []string{"这个 API 密钥今天的请求数额度 5 已用完", "调大这把密钥的额度"}},
		{"个人", nil, five, &pb.GwQuota{Requests: 9}, []string{"uma 在项目 red 里今天的请求数额度 5 已用完", "找项目管理员"}},
		{"项目", &pb.GwQuota{}, nil, &pb.GwQuota{Requests: 5, Monthly: true}, []string{"项目 red 这个月的请求数额度 5 已用完", "-01 00:00（Asia/Shanghai）恢复", "找管理员"}},
	} {
		g := quotaRig(t, c.key, c.person, c.project)
		g.engine("dep", engine.Config{})
		for i := range 5 {
			if s, b := g.chat(); s != 200 {
				t.Fatalf("%s：第 %d 个：%d %s", c.name, i, s, b)
			}
			g.last()
		}
		s, b, h := g.do("POST", "/v1/chat/completions", `{"model":"svc","messages":[]}`)
		if s != 429 || code(b) != "insufficient_quota" || h.Get("X-Should-Retry") != "false" || h.Get("Retry-After") != "" {
			t.Errorf("%s：%d %s %v", c.name, s, b, h)
		}
		for _, w := range c.want {
			if !strings.Contains(b, w) {
				t.Errorf("%s：提示里没有“%s”：%s", c.name, w, b)
			}
		}
		if g.count() != 5 {
			t.Errorf("%s：平台拒绝的不算用量", c.name)
		}
	}
}

// 单独给某个人定的额度代替默认值；写成不限也算。体验页没有密钥，也受个人和项目额度管。
func TestQuotaPeople(t *testing.T) { // 2-L3
	g := quotaRig(t, nil, &pb.GwQuota{Requests: 1}, nil)
	g.snap.Projects[0].People = map[string]*pb.GwQuota{"uma": {Requests: 2}, "ann": {}}
	g.engine("dep", engine.Config{})
	try := func(want int, opts ...opt) {
		t.Helper()
		if s, b := g.chat(opts...); s != want {
			t.Fatalf("应返回 %d，得到 %d %s", want, s, b)
		}
		g.last()
	}
	play := func(name string) opt {
		return auth(wire.SignPerson([]byte(tokenKey), wire.Person{Name: name, Projects: []string{"red"}, Expires: time.Now().Add(time.Hour).Unix()}))
	}
	try(200)
	try(200, play("uma")) // 和个人密钥算在一起
	try(429)
	try(429, play("uma"))
	try(200, play("pam"))
	if r := g.last(); r.Project != "red" || r.Person != "pam" {
		t.Fatal(r)
	}
	try(429, play("pam"))
	for range 3 {
		try(200, play("ann"))
	}
}

// 到了新的一天自己清零，不用等控制面。月额度不清。
func TestQuotaNewDay(t *testing.T) { // 2-L3
	for _, monthly := range []bool{false, true} {
		b, at := newQuotaBook(""), time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC) // 上海的 23 点
		b.now = func() time.Time { return at }
		l := []layer{{"project/red", "项目 red ", "找管理员", &pb.GwQuota{Monthly: monthly, Tokens: 100}}}
		b.receive(&pb.QuotaUpdate{Used: []*pb.QuotaUsed{{Subject: "project/red", Day: "2026-12-28", Today: &pb.QuotaAmount{Tokens: 90, Requests: 1}, Month: &pb.QuotaAmount{Tokens: 90, Requests: 1}}}})
		b.add(&pb.RequestRecord{UnixMs: at.UnixMilli(), Project: "red", InputTokens: 4, OutputTokens: 6, Status: 200})
		one := amounts{wire.InTokens: 1, wire.InRequests: 1}
		if b.check(l, one, fleet{all: 1}) == nil {
			t.Fatal("90 + 10 已经用完")
		}
		at = at.Add(time.Hour)
		b.heard = at
		if e := b.check(l, one, fleet{all: 1}); (e != nil) != monthly {
			t.Fatalf("按月 %v：第二天 %v", monthly, e)
		}
		at = at.Add(4 * 24 * time.Hour)
		if e := b.check(l, one, fleet{all: 1}); e != nil {
			t.Fatalf("到了下个月：%v", e)
		}
	}
}

// 连不上控制面时只用最后分到的那一份；重启后也接着算。
func TestQuotaOffline(t *testing.T) { // 2-L3
	dir := t.TempDir()
	open := func() (*quotaBook, *recorder) {
		r, err := newRecorder(filepath.Join(dir, "usage"))
		if err != nil {
			t.Fatal(err)
		}
		r.quotas = newQuotaBook(filepath.Join(dir, quotaFile))
		r.quotas.load()
		r.recount()
		return r.quotas, r
	}
	b, r := open()
	l, one := []layer{{"project/red", "项目 red ", "找管理员", &pb.GwQuota{Requests: 100}}}, amounts{wire.InTokens: 1, wire.InRequests: 1}
	used := func(n, held, share int64) *pb.QuotaUsed {
		a := &pb.QuotaAmount{Requests: n}
		return &pb.QuotaUsed{Subject: "project/red", Day: today(b), Today: a, Month: a, Held: &pb.QuotaAmount{Requests: held}, Share: &pb.QuotaAmount{Requests: share}}
	}
	spend := func(most int) (n int) {
		for n < most && b.check(l, one, fleet{all: 2}) == nil {
			r.add(&pb.RequestRecord{UnixMs: time.Now().UnixMilli(), Project: "red", Status: 200})
			n++
		}
		return n
	}
	b.receive(&pb.QuotaUpdate{Used: []*pb.QuotaUsed{used(80, 0, 10)}})
	if n := spend(4); n != 4 {
		t.Fatal(n)
	}
	b.disconnected()
	if n := spend(3); n != 3 {
		t.Fatal(n)
	}
	r.flush(true)
	b, r = open() // 重启
	if n := spend(100); n != 3 {
		t.Fatalf("分到 10 个，断开前后和重启前一共用了 7 个，还能用 3 个，实际 %d", n)
	}
	if e := b.check(l, one, fleet{all: 2}); e == nil || !strings.Contains(e.text, "联系不上控制面") {
		t.Fatal(e)
	}
	// 重连：控制面替另一个断开的网关留着 5 个。
	r.connected(true)
	if !r.backlog() {
		t.Fatal("断开期间的还没交")
	}
	b.receive(&pb.QuotaUpdate{Full: true, Used: []*pb.QuotaUsed{used(80, 5, 5)}})
	if n := spend(100); n != 5 {
		t.Fatalf("100 - 80 - 5 - 10 还能用 5 个，实际 %d", n)
	}
	if e := b.check(l, one, fleet{all: 2}); e == nil || !strings.Contains(e.text, "替它留着 5") {
		t.Fatal(e)
	}
	r.flush(true)
	n := int64(80)
	for m := r.next(); m != nil; m = r.next() {
		n += int64(len(m.Records))
		r.ack(&pb.UsageAck{BatchId: m.BatchId, Used: []*pb.QuotaUsed{used(n, 0, 0)}})
	}
	if n != 95 || r.backlog() || !r.empty() || len(b.own) != 0 {
		t.Fatalf("已用 %d，还没报上去的 %v", n, b.own)
	}
	b.receive(&pb.QuotaUpdate{Used: []*pb.QuotaUsed{used(80, 0, 0)}}) // 晚到的旧消息
	if n := spend(100); n != 5 {
		t.Fatalf("还能用 5 个，实际 %d", n)
	}
}

// 控制面说没有存成时，过一会儿就重发，不用等 30 秒；没存成之前一直算在自己头上。
func TestUsageRetry(t *testing.T) { // 2-L3
	r, err := newRecorder(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r.now = func() time.Time { return now }
	r.connected(true)
	r.add(&pb.RequestRecord{UnixMs: now.UnixMilli(), KeyId: "k", Status: 200})
	r.flush(true)
	m := r.next()
	r.ack(&pb.UsageAck{BatchId: m.BatchId, Retry: true})
	if r.next() != nil || len(r.quotas.own) != 1 {
		t.Fatal("还没到重发的时候，也还没有交上")
	}
	now = now.Add(retryAfter + time.Millisecond)
	if x := r.next(); x == nil || x.BatchId != m.BatchId {
		t.Fatal("应该重发同一批")
	}
	r.ack(&pb.UsageAck{BatchId: m.BatchId})
	if len(r.quotas.own) != 0 || !r.empty() {
		t.Fatal(r.quotas.own)
	}
}

// 图片在生成前就知道要几张，不够就不放行。
func TestQuotaImages(t *testing.T) { // 2-L3
	g := quotaRig(t, nil, nil, &pb.GwQuota{Images: 5})
	g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+strings.Repeat("A", 4000)+`"}]}`)
	})))
	draw := func(n, want int, text string) {
		t.Helper()
		s, b, _ := g.do("POST", "/v1/images/generations", fmt.Sprintf(`{"model":"svc","prompt":"a cat on the moon","n":%d}`, n))
		if s != want || !strings.Contains(b, text) {
			t.Fatalf("%d 张：%d %s", n, s, b)
		}
		g.last()
	}
	draw(4, 200, "")
	if r := g.last(); r.Images != 4 || r.InputTokens+r.OutputTokens != 0 {
		t.Fatalf("图片按张算，不估算 token：%v", r)
	}
	draw(4, 429, "只剩 1 张，这次要生成 4 张")
	draw(1, 200, "")
	draw(1, 429, "已用完")
}

// 成本按请求当时的单价算；额度用完后，只停填了单价的服务。
func TestQuotaCost(t *testing.T) { // 2-L5
	g := quotaRig(t, nil, nil, &pb.GwQuota{Cost: wire.ToCost(0.01), Monthly: true})
	status := http.StatusOK
	h := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if strings.Contains(r.URL.Path, "images") {
			_, _ = io.WriteString(w, `{"data":[{"b64_json":"AAAA"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":600}}}`)
	}))
	g.replica("dep", h)
	g.snap.Services = append(g.snap.Services, &pb.GwService{Name: "free", Project: "red", Targets: g.snap.Services[0].Targets})
	g.snap.Currency = "CNY"
	price := func(p *pb.GwPrice) { g.snap.Services[0].Price = p; g.p.Apply(g.snap) }
	cost := func(path, body string, want int, money float64) {
		t.Helper()
		s, b, _ := g.do("POST", path, body)
		if s != want {
			t.Fatalf("%d %s", s, b)
		}
		if r := g.last(); r.Cost != wire.ToCost(money) {
			t.Errorf("成本 %d，应为 %f", r.Cost, money)
		}
	}
	const chat, svc, free = "/v1/chat/completions", `{"model":"svc","messages":[]}`, `{"model":"free","messages":[]}`
	cost(chat, svc, 200, 0) // 还没填单价
	price(&pb.GwPrice{Input: 2, CachedInput: 0.5, Output: 8})
	cost(chat, svc, 200, 400*2e-6+600*0.5e-6+100*8e-6) // 0.0019
	cost(chat, free, 200, 0)
	price(&pb.GwPrice{Input: 0.001, CachedInput: 0.001}) // 改价只影响以后的
	cost(chat, svc, 200, 1e-6)
	price(&pb.GwPrice{Image: 0.003})
	cost("/v1/images/generations", `{"model":"svc","prompt":"a cat","n":2}`, 200, 0.006)
	status = http.StatusBadRequest
	cost(chat, svc, 400, 0)
	status = http.StatusOK
	if n := g.p.quotas.own["project/red"][today(g.p.quotas)][wire.InCost]; n != wire.ToCost(0.0019+1e-6+0.006) {
		t.Errorf("一共记了 %d", n)
	}
	cost("/v1/images/generations", `{"model":"svc","prompt":"a cat","n":1}`, 200, 0.003) // 还剩 0.002，够不够要花完才知道
	n := g.count()
	if s, b := g.chat(); s != 429 || code(b) != "insufficient_quota" || !strings.Contains(b, "项目 red 这个月的成本额度 0.01 CNY 已用完") {
		t.Errorf("%d %s", s, b)
	}
	if g.count() != n {
		t.Error("平台拒绝的不算用量")
	}
	cost(chat, free, 200, 0)
}

// 哪些算、哪些不算，见设计 17 的表。
func TestWhatCounts(t *testing.T) { // 2-L3
	prompt := `{"model":"svc","messages":[{"role":"user","content":"` + strings.Repeat("a", 4000) + `"}]`
	reply := func(status int, kind, body string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", kind)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		})
	}
	const json, sse = "application/json", "text/event-stream"
	for _, c := range []struct {
		name    string
		h       http.Handler
		in, out [2]int64 // 最少和最多
		counted bool
	}{
		{"响应里有用量", reply(200, json, `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":0}}`), [2]int64{7, 7}, [2]int64{0, 0}, true},
		{"响应里没有用量", reply(200, json, `{"text":"`+strings.Repeat("b", 400)+`"}`), [2]int64{1000, 1030}, [2]int64{100, 110}, true},
		{"返回的是音频", reply(200, "audio/wav", strings.Repeat("b", 4000)), [2]int64{1000, 1030}, [2]int64{0, 0}, true},
		{"流式响应里没有用量", reply(200, sse, strings.Repeat("data: {\"choices\":[{}]}\n\n", 9)+"data: [DONE]\n\n"), [2]int64{1000, 1030}, [2]int64{9, 9}, true},
		{"引擎返回 400", reply(400, json, `{"error":{"message":"太长"},"usage":{"prompt_tokens":7}}`), [2]int64{}, [2]int64{}, false},
		{"引擎返回 500", reply(500, json, `{}`), [2]int64{}, [2]int64{}, false},
	} {
		g := quotaRig(t, nil, nil, nil)
		g.replica("dep", serve(t, c.h))
		g.do("POST", "/v1/chat/completions", prompt+`}`)
		r := g.last()
		if r.InputTokens < c.in[0] || r.InputTokens > c.in[1] || r.OutputTokens < c.out[0] || r.OutputTokens > c.out[1] || wire.Failed(r.Status) == c.counted {
			t.Errorf("%s：记下 %d + %d，状态 %d", c.name, r.InputTokens, r.OutputTokens, r.Status)
		}
		if n := g.p.quotas.own["person/red/uma"][today(g.p.quotas)][wire.InRequests]; (n == 1) != c.counted {
			t.Errorf("%s：计入额度 %d 个请求", c.name, n)
		}
	}

	// 每次都在最后一块之前断开，照样算。
	for name, body := range map[string]string{"流式": prompt + `,"stream":true}`, "非流式": prompt + `}`} {
		g := quotaRig(t, nil, nil, nil)
		g.engine("dep", engine.Config{TTFT: 5 * time.Millisecond, TokenInterval: 5 * time.Millisecond, Tokens: 1000})
		ctx, cancel := context.WithCancel(t.Context())
		if name == "流式" {
			resp, err := g.open(ctx, "POST", "/v1/chat/completions", body)
			if err != nil {
				t.Fatal(err)
			}
			for s, n := bufio.NewScanner(resp.Body), 0; n < 20 && s.Scan(); {
				if strings.HasPrefix(s.Text(), "data:") {
					n++
				}
			}
			cancel()
			_ = resp.Body.Close()
		} else {
			time.AfterFunc(100*time.Millisecond, cancel)
			if _, err := g.open(ctx, "POST", "/v1/chat/completions", body); err == nil {
				t.Fatal("应该已经断开")
			}
		}
		cancel()
		wait(t, "记下用量", func() bool { return g.count() == 1 })
		if r := g.last(); r.Status != statusClientClosed || r.InputTokens < 1000 || r.InputTokens > 1030 || (name == "流式") != (r.OutputTokens >= 20) || g.p.quotas.own["project/red"][today(g.p.quotas)][wire.InRequests] != 1 {
			t.Errorf("%s中途断开：%v", name, r)
		}
	}
}

// 后台生成的结果要另外去取，平台取不了，所以直接拒绝。
func TestResponsesBackground(t *testing.T) { // 2-L3
	g := newRig(t)
	asked := 0
	r := g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","usage":{"input_tokens":1,"output_tokens":1}}`)
	})))
	r.Paths = append(r.Paths, pathResponses)
	g.p.Apply(g.snap)
	for _, v := range []string{"true", `"yes"`, "1"} {
		if s, b, _ := g.do("POST", pathResponses, `{"model":"svc","input":"hi","background":`+v+`}`); s != 400 || code(b) != "background_not_supported" {
			t.Errorf("background: %s：%d %s", v, s, b)
		}
	}
	if s, b, _ := g.do("POST", pathResponses, `{"model":"svc","input":"hi","background":false}`); s != 200 || asked != 1 {
		t.Errorf("%d %s，引擎收到 %d 个", s, b, asked)
	}
}

// 有网关断开时，还连着的替它留着那一份限流，加起来不超过上限。
func TestLimitsWithAwayGateway(t *testing.T) { // 2-L3
	l := newLimiter()
	l.online = true
	q := []quota{{subject: "key/a", title: "这个 API 密钥", rpm: 90, inflight: 1}}
	f, n := fleet{all: 3, away: 2}, 0
	for {
		tk, b, e := l.enter(t.Context(), q, takeRequest, f)
		if e != nil {
			if n != 30 || !strings.Contains(e.text, "已达上限 90（3 个网关里有 2 个断开了") || b.requests.limit != 30 {
				t.Fatalf("放行 %d：%v %+v", n, e, b)
			}
			break
		}
		tk.done(0)
		n++
	}
}

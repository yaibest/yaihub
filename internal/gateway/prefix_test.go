// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

func keyOf(t *testing.T, path, body string) uint64 {
	t.Helper()
	p, err := parseJSON([]byte(body), false)
	if err != nil {
		t.Fatal(err)
	}
	return p.prefixKey(path)
}

// 同一段对话每一轮的开头都一样，不同的对话不一样；不参与的接口没有。
func TestPrefixKey(t *testing.T) { // 2-M3
	const chat, messages, responses, completions = "/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/completions"
	long := strings.Repeat("长", prefixChars)
	head := `{"role":"system","content":"你是助手"},{"role":"user","content":"第一句"}`
	for name, x := range map[string]struct {
		path, a, b string
		same       bool
	}{
		"下一轮":             {chat, `{"model":"m","messages":[` + head + `]}`, `{"messages": [ ` + head + ` ,{"role":"assistant","content":"答"},{"role":"user","content":"第二句"}],"stream":true,"temperature":0.3,"model":"m"}`, true},
		"第一句不同":           {chat, `{"model":"m","messages":[` + head + `]}`, `{"model":"m","messages":[` + strings.Replace(head, "第一句", "别的", 1) + `]}`, false},
		"系统提示词不同":         {chat, `{"model":"m","messages":[` + head + `]}`, `{"model":"m","messages":[` + strings.Replace(head, "助手", "老师", 1) + `]}`, false},
		"工具不同":            {chat, `{"model":"m","messages":[` + head + `],"tools":[]}`, `{"model":"m","messages":[` + head + `],"tools":[{"type":"function"}]}`, false},
		"很长的文档，问题在后面":     {chat, `{"model":"m","messages":[{"role":"user","content":"` + long + `问一"}]}`, `{"model":"m","messages":[{"role":"user","content":"` + long + `问二"}]}`, true},
		"系统提示词不截断":        {chat, `{"model":"m","messages":[{"role":"system","content":"` + long + `一"}]}`, `{"model":"m","messages":[{"role":"system","content":"` + long + `二"}]}`, false},
		"重复的字段看最后一个":      {chat, `{"model":"m","messages":[],"messages":[` + head + `]}`, `{"model":"m","messages":[` + head + `]}`, true},
		"图片在前面":           {chat, `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},{"type":"text","text":"看"}]}]}`, `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAB"}},{"type":"text","text":"看"}]}]}`, false},
		"Messages 下一轮":    {messages, `{"model":"m","system":"s","messages":[{"role":"user","content":"一"}]}`, `{"model":"m","system":"s","messages":[{"role":"user","content":"一"},{"role":"assistant","content":"答"},{"role":"user","content":"二"}]}`, true},
		"Messages 系统不同":   {messages, `{"model":"m","system":"s","messages":[{"role":"user","content":"一"}]}`, `{"model":"m","system":"t","messages":[{"role":"user","content":"一"}]}`, false},
		"Messages 数词数一样":  {messages, `{"model":"m","messages":[{"role":"user","content":"一"}]}`, `{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"一"}]}`, true},
		"Responses 下一轮":   {responses, `{"model":"m","instructions":"i","input":[{"role":"user","content":"一"}]}`, `{"model":"m","instructions":"i","input":[{"role":"user","content":"一"},{"type":"function_call","name":"f"},{"type":"function_call_output","output":"x"}]}`, true},
		"Responses 前面有说明": {responses, `{"model":"m","input":[{"role":"developer","content":"d"},{"role":"user","content":"一"}]}`, `{"model":"m","input":[{"role":"developer","content":"d"},{"role":"user","content":"二"}]}`, false},
		"Responses 只写文字":  {responses, `{"model":"m","input":"一"}`, `{"model":"m","input":"二"}`, false},
		"补全":              {completions, `{"model":"m","prompt":"` + long + `一"}`, `{"model":"m","prompt":"` + long + `二"}`, true},
		"补全的开头不同":         {completions, `{"model":"m","prompt":"一` + long + `"}`, `{"model":"m","prompt":"二` + long + `"}`, false},
	} {
		a, b := keyOf(t, x.path, x.a), keyOf(t, x.path, x.b)
		if a == 0 || b == 0 || (a == b) != x.same {
			t.Errorf("%s：%x %x", name, a, b)
		}
	}
	for _, path := range []string{"/v1/embeddings", "/v1/rerank", "/v1/audio/speech", "/v1/images/generations"} {
		if keyOf(t, path, `{"model":"m","input":"a","prompt":"b","messages":[]}`) != 0 {
			t.Errorf("%s 不该参与", path)
		}
	}
	for _, body := range []string{`{"model":"m"}`, `{"model":"m","messages":null}`, `{"model":"m","messages":3}`, `{"model":"m","messages":[1,"a",[],{"role":3},{}]}`, `{"model":"m","messages":{"role":"user"}}`} {
		_ = keyOf(t, chat, body) // 写错的由引擎报错，网关不能崩
	}
}

// fleetOf 是 n 个副本的部署，编号从 1 开始。
func fleetOf(dep string, n int) *pb.GwDeployment {
	d := &pb.GwDeployment{Name: dep}
	for i := range n {
		d.Replicas = append(d.Replicas, &pb.GwReplica{Id: fmt.Sprintf("%s-%d", dep, i+1), Index: int32(i + 1), Endpoints: []string{fmt.Sprintf("%s-%d:1", dep, i+1)}, State: "ready", Paths: []string{"/p"}})
	}
	return d
}

func balancerOf(gateways int64, ds ...*pb.GwDeployment) *balancer {
	b := newBalancer()
	b.update(ds, fleet{all: gateways})
	return b
}

// places 是每个开头被分到哪个副本，互不影响。
func places(t *testing.T, b *balancer, ts []target, n int) []string {
	t.Helper()
	random := rand.New(rand.NewPCG(3, 4))
	out := make([]string, n)
	for i := range out {
		l, err := b.pick(choice{targets: ts, path: "/p", prefix: random.Uint64() | 1})
		if err != nil {
			t.Fatal(err)
		}
		out[i] = l.replicaID + "@" + l.addr
		l.release()
	}
	return out
}

func moved(a, b []string) (n int, to map[string]int) {
	to = map[string]int{}
	for i := range a {
		if a[i] != b[i] {
			n++
			to[b[i]]++
		}
	}
	return n, to
}

// 几个网关算出来的一样；增减副本、改权重时，只有相应比例的对话换地方。
func TestPrefixStable(t *testing.T) { // 2-M3
	const n = 20_000
	near := func(got, want float64) bool { return got > want*0.93-20 && got < want*1.07+20 }
	one := []target{{deployment: "a", weight: 1}}
	four := places(t, balancerOf(1, fleetOf("a", 4)), one, n)
	each := map[string]int{}
	for _, r := range four {
		each[r]++
	}
	for r, k := range each {
		if len(each) != 4 || !near(float64(k), n/4) {
			t.Errorf("%s 分到 %d", r, k)
		}
	}
	if k, _ := moved(four, places(t, balancerOf(1, fleetOf("a", 4)), one, n)); k != 0 {
		t.Errorf("另一个网关有 %d 个不一样", k)
	}
	if k, to := moved(four, places(t, balancerOf(1, fleetOf("a", 5)), one, n)); !near(float64(k), n/5) || len(to) != 1 || to["a-5@a-5:1"] == 0 {
		t.Errorf("加一个副本，应当只有五分之一去新的：%d %v", k, to)
	}
	again := fleetOf("a", 4)
	again.Replicas[1].Id, again.Replicas[1].Endpoints = "a-new", []string{"new:1"}
	if k, to := moved(four, places(t, balancerOf(1, again), one, n)); k != each["a-2@a-2:1"] || len(to) != 1 {
		t.Errorf("坏掉的副本补上来，别的副本上的对话不该动：%d %v", k, to)
	}

	two := func(a, b int32) []string {
		return places(t, balancerOf(1, fleetOf("a", 2), fleetOf("b", 2)), []target{{deployment: "a", weight: a}, {deployment: "b", weight: b}}, n)
	}
	before := two(90, 10)
	if k := len(slices.DeleteFunc(slices.Clone(before), func(s string) bool { return s[0] == 'a' })); !near(float64(k), n/10) {
		t.Errorf("分给 b 的有 %d", k)
	}
	if k, to := moved(before, two(80, 20)); !near(float64(k), n/10) || to["a-1@a-1:1"]+to["a-2@a-2:1"] != 0 {
		t.Errorf("权重从 10 改到 20，应当只有一成换到 b：%d %v", k, to)
	}

	// 一个副本有几个对外服务的成员时，同一个开头一直用同一个，几个成员都用得上。
	wide := fleetOf("a", 1)
	wide.Replicas[0].Endpoints = []string{"m0:1", "m1:1"}
	b := balancerOf(1, wide)
	first := places(t, b, one, n)
	if k, _ := moved(first, places(t, b, one, n)); k != 0 {
		t.Errorf("有 %d 个换了成员", k)
	}
	if k := len(slices.DeleteFunc(slices.Clone(first), func(s string) bool { return strings.HasSuffix(s, "m0:1") })); !near(float64(k), n/2) {
		t.Errorf("第二个成员分到 %d", k)
	}
}

// 有的开头特别热时也压不垮一个副本。两个网关各算各的，加起来仍然均衡；人少时对话不挪。
func TestPrefixBalance(t *testing.T) { // 2-M3
	const replicas, gateways, workers = 4, 2, 16 * 4
	random := rand.New(rand.NewPCG(5, 6))
	var bs []*balancer
	for range gateways {
		bs = append(bs, balancerOf(gateways, fleetOf("a", replicas)))
	}
	hot := rand.NewZipf(random, 1.3, 1, 200)
	type job struct {
		l    *lease
		done int
	}
	jobs, sum, all := make([]job, workers), map[string]int{}, 0
	for now := range 6000 { // 每一步算 10 毫秒，一共 1 分钟
		for i := range jobs {
			if jobs[i].l != nil && now < jobs[i].done {
				continue
			}
			if jobs[i].l != nil {
				jobs[i].l.release()
			}
			l, err := bs[i%gateways].pick(choice{targets: []target{{deployment: "a", weight: 1}}, path: "/p", prefix: hot.Uint64() + 1})
			if err != nil {
				t.Fatal(err)
			}
			jobs[i] = job{l, now + 20 + random.IntN(400)}
		}
		for _, j := range jobs {
			sum[j.l.replicaID]++
			all++
		}
	}
	for r, n := range sum {
		if x := float64(n) * replicas / float64(all); x > 1.3 {
			t.Errorf("%s 是平均的 %.2f 倍", r, x)
		}
	}
	busiest := float64(slices.Max(slices.Collect(maps.Values(sum)))) * replicas / float64(all)
	t.Logf("两个网关、平均每个副本 %d 个：最忙的是平均的 %.2f 倍", workers/replicas, busiest)

	// 三个人同时用两个副本，不管怎么凑巧都不挪。
	b := balancerOf(1, fleetOf("a", 2))
	for range 2000 {
		var ls []*lease
		for range 3 {
			key := random.Uint64() | 1
			want := near(key, b.byDep["a"][:]).id
			alone, _ := balancerOf(1, fleetOf("a", 2)).pick(choice{targets: []target{{deployment: "a", weight: 1}}, path: "/p", prefix: key})
			l, err := b.pick(choice{targets: []target{{deployment: "a", weight: 1}}, path: "/p", prefix: key})
			if err != nil || l.replicaID != alone.replicaID || want != l.replicaID {
				t.Fatalf("只有 %d 个人在用，对话却换了副本", len(ls)+1)
			}
			ls = append(ls, l)
		}
		for _, l := range ls {
			l.release()
		}
	}
}

// talk 模拟 20 段对话同时进行，每段 5 轮：开头约 2,000 个 token，每轮加约 500 个。返回从第 2 轮起命中的占比，和每段对话去过的副本数。
func talk(t *testing.T, routing string) (hit float64, homes []int) {
	const people, rounds = 20, 5
	g := newRig(t)
	for range 2 {
		g.engine("dep", engine.Config{Tokens: 8, TokenInterval: time.Millisecond, CacheReport: true})
	}
	g.snap.Services[0].Routing, g.snap.Keys[0].EndUsers = routing, pb.EndUsers_END_USERS_PLAIN
	g.p.Apply(g.snap)
	var wg sync.WaitGroup
	homes = make([]int, people)
	var in, cached atomic.Int64
	for i := range people {
		wg.Go(func() {
			messages := fmt.Sprintf(`{"role":"system","content":"%s"},{"role":"user","content":"我是 %d，%s"}`, strings.Repeat("规则", 20), i, strings.Repeat(fmt.Sprintf("背景%d", i), 1000))
			for n := range rounds {
				c, b, _ := g.do("POST", chatPath, `{"model":"svc","messages":[`+messages+`]}`, header(headerEndUser, strconv.Itoa(i)))
				if c != 200 {
					t.Error(c, b)
				}
				var out struct {
					Usage struct {
						Prompt  int64 `json:"prompt_tokens"`
						Details struct {
							Cached int64 `json:"cached_tokens"`
						} `json:"prompt_tokens_details"`
					}
				}
				if err := json.Unmarshal([]byte(b), &out); err != nil {
					t.Error(err)
				}
				if n > 0 {
					in.Add(out.Usage.Prompt)
					cached.Add(out.Usage.Details.Cached)
				}
				messages += fmt.Sprintf(`,{"role":"assistant","content":"答 %d"},{"role":"user","content":"%s"}`, n, strings.Repeat(fmt.Sprintf("问%d", n), 250))
			}
		})
	}
	wg.Wait()
	g.last()
	seen := map[string]bool{}
	for _, r := range g.records {
		if at := r.EndUser + "@" + r.ReplicaId; !seen[at] {
			i, _ := strconv.Atoi(r.EndUser)
			seen[at] = true
			homes[i]++
		}
	}
	return float64(cached.Load()) / float64(in.Load()), homes
}

func TestPrefixTalk(t *testing.T) { // 2-M3
	hit, homes := talk(t, routingPrefix)
	plain, spread := talk(t, "")
	moved := func(homes []int) int {
		return len(slices.DeleteFunc(slices.Clone(homes), func(n int) bool { return n == 1 }))
	}
	t.Logf("命中的占比：按前缀 %.0f%%，默认 %.0f%%；换过副本的对话：%d 段，%d 段", hit*100, plain*100, moved(homes), moved(spread))
	if hit < 0.8 || hit < plain || moved(homes)*2 >= moved(spread) {
		t.Error("按前缀应当明显更好")
	}
}

// 副本坏了、满了、在排队时，去下一个；好了再回来。
func TestPrefixElsewhere(t *testing.T) { // 2-M3
	b := balancerOf(1, fleetOf("a", 3))
	c := choice{targets: []target{{deployment: "a", weight: 1}}, path: "/p", prefix: 42}
	pick := func(c choice) *lease {
		t.Helper()
		l, err := b.pick(c)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	home := pick(c)
	first := home.replicaID
	home.release()
	c.tried = map[string]bool{first: true}
	l := pick(c)
	second := l.replicaID
	l.release()
	if c.tried = nil; second == first {
		t.Fatal(second)
	}
	l = pick(c)
	l.fail()
	l.release()
	for range 3 {
		if l = pick(c); l.replicaID != second {
			t.Error("摘除期间应当一直去同一个下一个", l.replicaID)
		}
		l.release()
	}
	now := time.Now().Add(ejectFor + time.Second)
	b.now = func() time.Time { return now }
	if l = pick(c); l.replicaID != first {
		t.Error("好了应当回来", l.replicaID)
	}
	l.ok()
	l.release()

	d := fleetOf("a", 3)
	d.MaxInflight = 1
	b.update([]*pb.GwDeployment{d}, fleet{all: 1})
	x, y, z := pick(c), pick(c), pick(c)
	if x.replicaID != first || y.replicaID != second || z.replicaID == first || z.replicaID == second {
		t.Error("满了应当按固定的顺序去下一个", x.replicaID, y.replicaID, z.replicaID)
	}
	got := make(chan string, 1)
	go func() {
		l, err := b.acquire(t.Context(), waiter{choice: c, service: "svc", key: "k", most: 9}, time.Now().Add(5*time.Second), func() {})
		if err != nil {
			t.Error(err)
			got <- ""
			return
		}
		got <- l.replicaID
	}()
	wait(t, "排上队", func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.queued["svc"] == 1 })
	z.release()
	if r := <-got; r != z.replicaID {
		t.Error("都满了，应当去先空出来的", r)
	}
}

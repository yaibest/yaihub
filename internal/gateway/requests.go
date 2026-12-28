// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"crypto/rand"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
)

const (
	headerRequest = "X-Request-Id"

	defaultSlowFirstToken = 5 * time.Second
	defaultSlowRequest    = time.Minute

	// 每分钟最多记这么多条，失败的和慢的分开算；多出来的只计数。
	maxLogged    = 1000
	maxLoggedKey = 100    // 同一把密钥；密钥不对的请求合起来算一把
	maxPending   = 20_000 // 磁盘写不进去时，内存里最多攒这么多
	maxName      = 200
)

// 请求走到哪一步。名字会存进数据库，也是管理接口的枚举。
const (
	stageAuth     = "auth"     // 核对密钥
	stageLimit    = "limit"    // 等限流的名额
	stageRead     = "read"     // 收请求
	stageRoute    = "route"    // 找服务、检查请求
	stagePick     = "pick"     // 选副本
	stageQueue    = "queue"    // 副本都满了，在排队
	stageConnect  = "connect"  // 连副本
	stageWait     = "wait"     // 等引擎返回第一段内容
	stageGenerate = "generate" // 引擎陆续返回
)

var requestIDs = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// requestID 沿用调用方给的编号；没有给或写法不合规时生成一个。
func requestID(h http.Header) string {
	if id := h.Get(headerRequest); requestIDs.MatchString(id) {
		return id
	}
	return "req-" + strings.ToLower(rand.Text())
}

// steps 记着请求走到哪一步，每一步用了多久。
type steps struct {
	at    string
	since time.Time
	spent map[string]time.Duration
}

func (s *steps) enter(stage string, now time.Time) {
	if s.at == stage {
		return
	}
	if s.at != "" {
		if s.spent == nil {
			s.spent = map[string]time.Duration{}
		}
		s.spent[s.at] += now.Sub(s.since)
	}
	s.at, s.since = stage, now
}

// slowest 是用时最长的一步。流式请求只比较首 token 之前的：之后要多久取决于回答的长度。
func (s *steps) slowest(stream bool) string {
	at, most := "", time.Duration(-1)
	for k, d := range s.spent {
		if d > most && (k != stageGenerate || !stream) {
			at, most = k, d
		}
	}
	return at
}

func (x *exchange) enter(stage string) { x.steps.enter(stage, time.Now()) }

// benchmarking 判断是不是压测的请求。它们不计入用量、请求记录和指标。
func (x *exchange) benchmarking() bool {
	return x.who != nil && x.who.key != nil && x.who.key.Benchmark
}

// log 记下失败的和慢的请求。没有提示词和回答；错误信息里可能带着请求的内容，所以只记错误代码。
func (x *exchange) log() {
	if x.p.log == nil || x.status == 0 || x.benchmarking() {
		return
	}
	total := x.p.now().Sub(x.start)
	first, slow := total, total > x.cfg.slowRequest
	if x.stream {
		if !x.firstByte.IsZero() {
			first = x.firstByte.Sub(x.start)
		}
		slow = first > x.cfg.slowFirstToken
	}
	stage, failed := x.steps.at, x.code != ""
	if !failed && !slow {
		return
	}
	x.enter("")
	switch {
	case !failed:
		stage = x.steps.slowest(x.stream)
	case x.code == codeReplica:
		stage = stageWait // 引擎的错误已经转给调用方，不是在返回途中断的
	}
	r := &pb.RequestLog{
		UnixMs: x.start.UnixMilli(), Id: x.id, Service: x.service, Endpoint: clean(x.r.URL.EscapedPath()), Attempts: x.attempts, Status: int32(x.status), Code: x.code, Stage: stage, //nolint:gosec // HTTP 状态码
		Stages: map[string]float64{}, LatencyMs: ms(total), InputTokens: x.used.in, OutputTokens: x.used.out, Stream: x.stream,
	}
	for k, d := range x.steps.spent {
		r.Stages[k] = ms(d)
	}
	if x.stream && !x.firstByte.IsZero() {
		r.TtftMs = ms(first)
	}
	if x.who != nil {
		r.KeyId = x.who.id
	}
	if x.service == "" {
		r.Model = clean(x.model)
	}
	if x.lease != nil {
		r.Deployment, r.ReplicaId, r.ReplicaIndex = x.lease.deployment, x.lease.recorded(), x.lease.index
	}
	x.p.log(r)
}

// clean 把调用方写的内容变成能存进数据库的样子。
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	if rs := []rune(s); len(rs) > maxName {
		s = string(rs[:maxName])
	}
	return s
}

// logBook 攒着还没写成批次的请求记录，并执行每分钟的上限。
type logBook struct {
	requests []*pb.RequestLog
	omitted  []*pb.OmittedRequests

	minute int64
	taken  map[taken]int // 这一分钟已经记了多少条
}

// taken 是一项上限：失败的或慢的，某把密钥或全部。
type taken struct {
	slow, all bool
	key       string
}

func (b *logBook) empty() bool { return len(b.requests) == 0 && len(b.omitted) == 0 }

// add 记下一条；超过上限，或 room 为假时，只计数。
func (b *logBook) add(x *pb.RequestLog, minute int64, room bool) {
	if minute != b.minute || b.taken == nil {
		b.minute, b.taken = minute, map[taken]int{}
	}
	slow := x.Code == ""
	key, all := taken{slow: slow, key: x.KeyId}, taken{slow: slow, all: true}
	if room && b.taken[key] < maxLoggedKey && b.taken[all] < maxLogged && len(b.requests) < maxPending {
		b.taken[key]++
		b.taken[all]++
		b.requests = append(b.requests, x)
		return
	}
	i := len(b.omitted) - 1 // 按分钟从旧到新，从后往前找
	for i >= 0 && (b.omitted[i].Minute != minute || b.omitted[i].KeyId != x.KeyId) {
		if i--; i >= 0 && b.omitted[i].Minute != minute {
			i = -1
		}
	}
	if i < 0 {
		if len(b.omitted) >= maxPending {
			return // 磁盘坏了很久，连计数也不留了
		}
		i = len(b.omitted)
		b.omitted = append(b.omitted, &pb.OmittedRequests{Minute: minute, KeyId: x.KeyId})
	}
	if slow {
		b.omitted[i].Slow++
	} else {
		b.omitted[i].Failed++
	}
}

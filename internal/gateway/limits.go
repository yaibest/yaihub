// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
)

const (
	// shareWait 是等控制面确认计数的最长时间，超过就按本地份额判断。
	shareWait = time.Second
	// limitError 是全部网关加起来允许的误差比例的倒数：5%。
	limitError = 20
	// clashWait 是几个网关同时抢最后一个名额、都退回之后，重新判断的时间。
	clashWait = 60 * time.Millisecond

	replicaSubject = "replica/"
)

// quota 是一个限流对象和它的上限，0 表示不限。
type quota struct {
	subject, title               string // title 用在错误提示里
	rpm, tpm, sessions, inflight int64
	ipm                          int64 // 每分钟图片张数
}

func (q *quota) limited() bool {
	return q.rpm > 0 || q.tpm > 0 || q.sessions > 0 || q.inflight > 0 || q.ipm > 0
}

// counts 是一组计数。sessions 和 inflight 是正在进行的数量，其他的只在当前这一分钟内有效。
type counts struct{ requests, tokens, sessions, inflight, images int64 }

// 一次请求要占用的名额。图片张数读完请求体才知道，所以单独占用。
var (
	takeRequest = counts{requests: 1, inflight: 1}
	takeSession = counts{requests: 1, inflight: 1, sessions: 1}
)

type counter struct {
	minute       int64
	own, acked   counts
	othersMinute int64
	others       counts
	dirty        bool
}

func (c *counter) roll(minute int64) {
	if c.minute == minute {
		return
	}
	c.minute = minute
	c.own.requests, c.own.tokens, c.own.images = 0, 0, 0
	c.acked.requests, c.acked.tokens, c.acked.images = 0, 0, 0
}

func (c *counter) elsewhere() counts {
	o := c.others
	if c.othersMinute != c.minute {
		o.requests, o.tokens, o.images = 0, 0, 0
	}
	return o
}

// limiter 在多个网关之间共享计数。
//
// 每个网关把自己的计数报给控制面，控制面回给它其他网关的合计。
// 放行的条件是“自己的 + 其他网关的”没到上限，并且还没被控制面确认的部分不超过一小块。
// 一小块是上限的 1/20 再除以网关数，所以总数最多超出约 5%。
// 上限很小时一小块不足 1 个，改为先占用，等控制面确认总数没超再放行，不会超出。
// 用完一小块时立刻上报，等到确认再放行；只有一个网关时不用等。
// 控制面不可用时，每个网关只用“上限 ÷ 网关数”。
type limiter struct {
	now  func() time.Time
	kick chan struct{} // 请上报协程马上上报

	waiting atomic.Int32 // 正在等名额的请求数

	// relaxed 在别的网关的计数变了以后调用，不持锁。可能有副本空出了位置。
	relaxed func()

	mu       sync.Mutex
	counters map[string]*counter
	online   bool  // 本次连接收到过其他网关的计数
	full     bool  // 下一次要上报全部计数
	want     bool  // 有人在等，或有变化要尽快让其他网关知道
	seq      int64 // 最近一次上报
	acked    int64 // 最近一次得到确认的上报
	sent     []*pb.LimitCount
	sentAt   time.Time
	changed  chan struct{} // 收到新的计数时关闭
}

func newLimiter() *limiter {
	return &limiter{now: time.Now, relaxed: func() {}, kick: make(chan struct{}, 1), counters: map[string]*counter{}, full: true, changed: make(chan struct{})}
}

func (l *limiter) get(subject string, minute int64) *counter {
	c := l.counters[subject]
	if c == nil {
		c = &counter{minute: minute}
		l.counters[subject] = c
	}
	c.roll(minute)
	return c
}

// hurry 请求尽快上报。调用时持有锁。
func (l *limiter) hurry() {
	l.want = true
	if l.sent == nil {
		select {
		case l.kick <- struct{}{}:
		default:
		}
	}
}

type verdict int

const (
	allow verdict = iota
	pending
	deny
)

// judge 判断一项计数还能不能再加 by。gateways 是还连着的网关数。
func judge(limit, own, acked, others, by, gateways int64, shared bool) verdict {
	switch {
	case limit <= 0:
		return allow
	case !shared:
		if own+by > limit {
			return deny
		}
		return allow
	case own+others+by > limit:
		return deny
	case gateways > 1 && own-acked >= max(1, limit/limitError/gateways):
		return pending
	}
	return allow
}

// budget 是返回给调用方的剩余额度，取最紧的一个。
type budget struct{ limit, remaining, reset int64 }

func (b *budget) tighten(limit, used, reset int64) {
	if left := max(0, limit-used); limit > 0 && (b.limit == 0 || left < b.remaining) {
		*b = budget{limit, left, reset}
	}
}

type budgets struct{ requests, tokens budget }

func (b *budgets) header(h http.Header) {
	for name, x := range map[string]budget{"requests": b.requests, "tokens": b.tokens} {
		if x.limit > 0 {
			h.Set("X-Ratelimit-Limit-"+name, strconv.FormatInt(x.limit, 10))
			h.Set("X-Ratelimit-Remaining-"+name, strconv.FormatInt(x.remaining, 10))
			h.Set("X-Ratelimit-Reset-"+name, strconv.FormatInt(x.reset, 10)+"s")
		}
	}
}

// ticket 是一次放行，结束时归还。
type ticket struct {
	l      *limiter
	qs     []quota
	take   counts
	minute int64
	once   sync.Once
}

// part 是一个上限现在能用的部分。
func (f fleet) part(limit int64, shared bool) int64 {
	parts := int64(1)
	if shared {
		parts = f.all - f.away
	}
	if limit <= 0 || parts == f.all {
		return limit
	}
	return max(1, limit*parts/f.all)
}

// share 换算成这次判断能用的上限。连不上控制面时只用“上限 ÷ 网关数”；
// 连着的时候，替断开的网关留着它们那一份。
func (f fleet) share(qs []quota, shared bool) []quota {
	if shared && f.away == 0 {
		return qs
	}
	of := func(limit int64) int64 { return f.part(limit, shared) }
	out := slices.Clone(qs)
	for i := range out {
		q := &out[i]
		q.rpm, q.tpm, q.sessions, q.inflight, q.ipm = of(q.rpm), of(q.tpm), of(q.sessions), of(q.inflight), of(q.ipm)
	}
	return out
}

// enter 对全部对象一起判断，都通过才占用 take。
func (l *limiter) enter(ctx context.Context, qs []quota, take counts, f fleet) (*ticket, budgets, *apiError) {
	n, end := f.all-f.away, time.Time{}
	var clash time.Time // 最近一次和其他网关同时抢到最后的名额
	l.mu.Lock()
	defer l.mu.Unlock()
	for {
		now := l.now()
		shared := l.online && (end.IsZero() || time.Now().Before(end))
		use := f.share(qs, shared)
		result, b, e := l.check(qs, use, take, f, shared, now)
		wake := end
		switch {
		case result == deny && (!shared || time.Since(clash) > clashWait):
			return nil, b, e
		case result == deny: // 对方可能也退回了，再看一眼
			wake = clash.Add(clashWait + time.Millisecond)
		case result == allow:
			minute := now.Unix() / 60
			l.charge(qs, take, minute, 1)
			for _, q := range use {
				if n > 1 && (take.sessions > 0 || l.half(&q, l.get(q.subject, minute), n)) {
					l.hurry() // 提前上报，尽量不让后面的请求等
				}
			}
			if !shared || n == 1 || !tight(use, take, n) || l.confirm(ctx, use, take) {
				return &ticket{l: l, qs: qs, take: take, minute: minute}, b, nil
			}
			l.charge(qs, take, minute, -1)
			l.hurry()
			clash = time.Now()
			wake = clash.Add(rand.N(clashWait / 2)) //nolint:gosec // 错开重试
		}
		if end.IsZero() {
			end = time.Now().Add(shareWait)
		}
		if wake.IsZero() || wake.After(end) {
			wake = end
		}
		if result == pending {
			l.hurry()
		}
		l.wait(ctx, time.Until(wake), result != allow)
		if ctx.Err() != nil {
			return nil, budgets{}, &apiError{status: statusClientClosed, typ: "server_error", code: codeClientClosed, text: "调用方已断开"}
		}
	}
}

// charge 占用或退回名额。
func (l *limiter) charge(qs []quota, take counts, minute, by int64) {
	for _, q := range qs {
		c := l.get(q.subject, l.now().Unix()/60)
		if c.minute == minute {
			c.own.requests += by * take.requests
			c.own.images += by * take.images
		}
		c.own.inflight += by * take.inflight
		c.own.sessions += by * take.sessions
		c.dirty = true
	}
}

// tight 判断有没有很小的上限：多放行一个，误差就超过允许的比例。
func tight(qs []quota, take counts, n int64) bool {
	small := func(limit, by int64) bool { return limit > 0 && limit < limitError*n*by }
	return slices.ContainsFunc(qs, func(q quota) bool {
		return small(q.rpm, take.requests) || small(q.inflight, take.inflight) || small(q.sessions, take.sessions) || small(q.ipm, take.images)
	})
}

// confirm 等控制面收到这次占用，再看总数有没有超。每个网关都先占用再看，所以不会一起超限。
// 等不到时返回假，退回后按本地份额重新判断。
func (l *limiter) confirm(ctx context.Context, qs []quota, take counts) bool {
	need, end := l.seq, time.Now().Add(shareWait)
	if l.full || slices.ContainsFunc(qs, func(q quota) bool { return l.get(q.subject, l.now().Unix()/60).dirty }) {
		need++ // 还没报上去
		l.hurry()
	}
	for l.acked < need {
		if !l.online || ctx.Err() != nil || !time.Now().Before(end) {
			return false
		}
		l.wait(ctx, time.Until(end), true)
	}
	for _, q := range qs {
		c := l.get(q.subject, l.now().Unix()/60)
		o := c.elsewhere()
		over := func(limit, own, others, by int64) bool { return by > 0 && limit > 0 && own+others > limit }
		if over(q.rpm, c.own.requests, o.requests, take.requests) || over(q.inflight, c.own.inflight, o.inflight, take.inflight) ||
			over(q.sessions, c.own.sessions, o.sessions, take.sessions) || over(q.ipm, c.own.images, o.images, take.images) {
			return false
		}
	}
	return true
}

// wait 放开锁等一会儿；early 为真时，收到新的计数就提前返回。
func (l *limiter) wait(ctx context.Context, d time.Duration, early bool) {
	changed := l.changed
	if !early {
		changed = nil
	}
	l.mu.Unlock()
	defer l.mu.Lock()
	l.waiting.Add(1)
	defer l.waiting.Add(-1)
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-changed:
	case <-t.C:
	case <-ctx.Done():
	}
}

// half 判断没确认的计数是不是已经用掉半块。
func (l *limiter) half(q *quota, c *counter, n int64) bool {
	over := func(limit, own, acked int64) bool { return limit > 0 && 2*(own-acked) >= max(1, limit/limitError/n) }
	return over(q.rpm, c.own.requests, c.acked.requests) || over(q.tpm, c.own.tokens, c.acked.tokens) || over(q.inflight, c.own.inflight, c.acked.inflight) || over(q.ipm, c.own.images, c.acked.images)
}

// check 按 use 里的上限判断；qs 是原来的上限，用在提示里。
func (l *limiter) check(qs, use []quota, take counts, f fleet, shared bool, now time.Time) (verdict, budgets, *apiError) {
	minute, reset := now.Unix()/60, 60-now.Unix()%60
	worst, b := allow, budgets{}
	var e *apiError
	for i, q := range use {
		c, full := l.get(q.subject, minute), qs[i]
		o := c.elsewhere()
		if !shared {
			o = counts{}
		}
		b.requests.tighten(q.rpm, c.own.requests+o.requests+1, reset)
		b.tokens.tighten(q.tpm, c.own.tokens+o.tokens, reset)
		type item struct {
			full, limit, own, acked, others, by int64
			code, what                          string
			retry                               int64
		}
		for _, x := range []item{
			{full.rpm, q.rpm, c.own.requests, c.acked.requests, o.requests, take.requests, "rate_limit_exceeded", "每分钟请求数", reset},
			{full.tpm, q.tpm, c.own.tokens, c.acked.tokens, o.tokens, take.requests, "rate_limit_exceeded", "每分钟 token 数", reset}, // 结束时才计数，这里只看满了没有
			{full.inflight, q.inflight, c.own.inflight, c.acked.inflight, o.inflight, take.inflight, "max_inflight_exceeded", "在途请求数", 1},
			{full.sessions, q.sessions, c.own.sessions, c.acked.sessions, o.sessions, take.sessions, "max_sessions_exceeded", "实时会话数", 5},
			{full.ipm, q.ipm, c.own.images, c.acked.images, o.images, take.images, "rate_limit_exceeded", "每分钟图片张数", reset},
		} {
			if x.by == 0 {
				continue
			}
			v := judge(x.limit, x.own, x.acked, x.others, x.by, f.all-f.away, shared)
			if v == deny && e == nil {
				note := ""
				switch {
				case !shared && f.all > 1:
					note = fmt.Sprintf("（暂时联系不上控制面，%d 个网关平分）", f.all)
				case shared && f.away > 0:
					note = fmt.Sprintf("（%d 个网关里有 %d 个断开了，替它们留着各自的一份）", f.all, f.away)
				}
				e = &apiError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: x.code, retryAfter: strconv.FormatInt(x.retry, 10),
					text: fmt.Sprintf("%s的%s已达上限 %d%s。请 %d 秒后重试，或让管理员调大上限", q.title, x.what, x.full, note, x.retry)}
				if x.by > x.full { // 等多久都不会通过
					e.retryAfter, e.text = "", fmt.Sprintf("一次要生成 %d 张图片，超过了%s%s的上限 %d。请减少张数，或让管理员调大上限", x.by, q.title, x.what, x.full)
				}
			}
			worst = max(worst, v)
		}
	}
	return worst, b, e
}

// done 归还在途和会话名额，并把 token 数计入当前这一分钟。可以重复调用。
func (t *ticket) done(tokens int64) {
	t.once.Do(func() {
		l := t.l
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, q := range t.qs {
			c := l.get(q.subject, l.now().Unix()/60)
			c.own.inflight -= t.take.inflight
			c.own.sessions -= t.take.sessions
			c.own.tokens += tokens
			c.dirty = true
			// 名额空出来要尽快让其他网关知道，否则它们会误拒。
			if t.take.sessions > 0 || q.inflight > 0 || (tokens > 0 && q.tpm > 0) {
				l.hurry()
			}
		}
	})
}

// undo 退回占用的全部名额，用于请求没有成功时。只能代替 done 调用。
func (t *ticket) undo() {
	if len(t.qs) == 0 {
		return
	}
	t.once.Do(func() {
		t.l.mu.Lock()
		defer t.l.mu.Unlock()
		t.l.charge(t.qs, t.take, t.minute, -1)
		t.l.hurry()
	})
}

// sessions 返回一个副本在全部网关上的会话数。
func (l *limiter) sessions(replica string) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if c := l.counters[replicaSubject+replica]; c != nil {
		return c.own.sessions + c.others.sessions
	}
	return 0
}

// report 填写要上报的计数。上一次还没确认时什么都不填。
func (l *limiter) report(s *pb.GatewayStats) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sent != nil {
		return false
	}
	l.want = false
	minute := l.now().Unix() / 60
	for k, c := range l.counters {
		c.roll(minute)
		if c.dirty || l.full {
			s.Limits = append(s.Limits, &pb.LimitCount{Subject: k, Minute: minute, Requests: c.own.requests, Tokens: c.own.tokens, Sessions: c.own.sessions, Inflight: c.own.inflight, Images: c.own.images})
			c.dirty = false
		} else if c.own == (counts{}) && c.elsewhere() == (counts{}) {
			delete(l.counters, k)
		}
	}
	if len(s.Limits) == 0 && !l.full {
		return false
	}
	l.seq++
	s.LimitsSeq, s.LimitsFull, l.full = l.seq, l.full, false
	l.sent, l.sentAt = s.Limits, time.Now()
	if l.sent == nil {
		l.sent = []*pb.LimitCount{}
	}
	return true
}

// receive 收下其他网关的计数。
func (l *limiter) receive(m *pb.LimitShare) {
	defer l.relaxed()
	l.mu.Lock()
	defer l.mu.Unlock()
	minute := l.now().Unix() / 60
	for _, x := range m.Others {
		c := l.get(x.Subject, minute)
		c.others, c.othersMinute = counts{x.Requests, x.Tokens, x.Sessions, x.Inflight, x.Images}, x.Minute
	}
	if l.sent != nil && m.Seq == l.seq {
		for _, x := range l.sent {
			c := l.get(x.Subject, minute)
			c.acked.sessions, c.acked.inflight = x.Sessions, x.Inflight
			if x.Minute == minute {
				c.acked.requests, c.acked.tokens, c.acked.images = x.Requests, x.Tokens, x.Images
			}
		}
		l.sent, l.online, l.acked = nil, true, m.Seq
		if l.want {
			l.hurry()
		}
	}
	close(l.changed)
	l.changed = make(chan struct{})
}

// disconnected 退回本地份额，重连后重新上报全部计数。
func (l *limiter) disconnected() {
	defer l.relaxed()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.online, l.full, l.sent = false, true, nil
	for _, c := range l.counters {
		c.acked, c.others = counts{}, counts{}
	}
	close(l.changed)
	l.changed = make(chan struct{})
}

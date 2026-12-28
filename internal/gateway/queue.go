// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
)

// 过载保护和谁先处理，规则见设计 18 的第 1、2 节。
//
// 部署可以规定每个副本同时处理几个请求。都满了，请求在网关排队：每个部署前面一个队，
// 能去几个部署的请求同时排在几个队里。空出一个位置就叫下一个。
// 正在处理的和排队的请求数，用限流的那一套和别的网关共享。

const (
	defaultQueueTimeout = 10 * time.Second
	// recheckEvery：有的位置是到了时间才空出来的，例如摘除到期，没有人来通知。
	recheckEvery = 100 * time.Millisecond
	// yieldFor 是上限比正在排队的网关还少时，用完一次让别的网关先用多久。
	yieldFor = 50 * time.Millisecond

	busySubject    = "busy/"    // 副本正在处理的请求数
	queueSubject   = "queue/"   // 服务正在排队的请求数
	waitingSubject = "waiting/" // 部署前面有没有人在排队
)

// weights 是三级请求优先级出队的比例：低、普通、高。
var weights = [...]float64{1, 4, 8}

// waiter 是一个排队的请求。
type waiter struct {
	choice
	service  string
	key      string // 同一级里按它轮流
	priority int32  // -1、0、1
	most     int64  // 服务最多几个在排队
	front    bool   // 已经轮到过，又退了回来：和别的网关撞上了，或那个副本不行
	lanes    []string
	ready    chan served
}

type served struct {
	l   *lease
	err error
}

// lane 是一个部署前面的队。
type lane struct {
	levels  [len(weights)]level
	size    int
	open    int       // 其中去哪个副本都行的
	yielded time.Time // 在这之前让别的网关先用
}

// level 是同一级的请求。keys 按轮流的次序排。
type level struct {
	pass float64 // 已经用掉的份额，小的先出队
	keys []*bench
}

// bench 是一把密钥的请求，先来先出。
type bench struct {
	key  string
	list []*waiter
}

func (l *lane) add(w *waiter) {
	lv := &l.levels[w.priority+1]
	if len(lv.keys) == 0 { // 空着的时候不攒份额
		for i := range l.levels {
			if len(l.levels[i].keys) > 0 {
				lv.pass = max(lv.pass, l.lowest())
				break
			}
		}
	}
	i := slices.IndexFunc(lv.keys, func(b *bench) bool { return b.key == w.key })
	if i < 0 {
		i = len(lv.keys)
		lv.keys = append(lv.keys, &bench{key: w.key})
	}
	b := lv.keys[i]
	at := len(b.list)
	if w.front {
		if at = slices.IndexFunc(b.list, func(o *waiter) bool { return !o.front }); at < 0 {
			at = len(b.list)
		}
	}
	b.list = slices.Insert(b.list, at, w)
	l.size++
	if w.only == "" {
		l.open++
	}
}

// lowest 是有人排队的各级里最小的 pass。
func (l *lane) lowest() float64 {
	least := -1.0
	for i := range l.levels {
		if lv := &l.levels[i]; len(lv.keys) > 0 && (least < 0 || lv.pass < least) {
			least = lv.pass
		}
	}
	return max(0, least)
}

func (l *lane) remove(w *waiter) {
	lv := &l.levels[w.priority+1]
	i := slices.IndexFunc(lv.keys, func(b *bench) bool { return b.key == w.key })
	if i < 0 {
		return
	}
	b := lv.keys[i]
	at := slices.Index(b.list, w)
	if at < 0 {
		return
	}
	if b.list = slices.Delete(b.list, at, at+1); len(b.list) == 0 {
		lv.keys = slices.Delete(lv.keys, i, i+1)
	}
	l.size--
	if w.only == "" {
		l.open--
	}
}

// next 按次序试，叫到一个就停。先选份额用得最少的一级，再轮到下一把密钥，再先来先出。
// 有的请求只能去某个副本，那个副本没空就跳过它，不挡住后面的。
func (l *lane) next(serve func(*waiter) bool) bool {
	order := []int{0, 1, 2}
	slices.SortStableFunc(order, func(a, b int) int {
		switch x, y := l.levels[a].pass, l.levels[b].pass; {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return b - a
	})
	for _, i := range order {
		lv := &l.levels[i]
		for _, b := range lv.keys {
			for _, w := range b.list {
				if !serve(w) {
					continue
				}
				lv.pass += 1 / weights[i]
				if at := slices.Index(lv.keys, b); at >= 0 {
					lv.keys = append(slices.Delete(lv.keys, at, at+1), b)
				}
				return true
			}
		}
	}
	return false
}

// count 把副本正在处理的请求数告诉别的网关，没有上限的不用报。调用时持有锁，下同。
func (b *balancer) count(r *replica) {
	if r.limit > 0 {
		b.limits.set(busySubject+r.id, r.busy, r.limit, b.fleet)
	}
}

// room 判断副本还能不能再接一个普通请求。
func (b *balancer) room(r *replica) bool {
	return r.limit <= 0 || b.limits.room(busySubject+r.id, r.limit, b.fleet) == allow
}

// turn 判断本网关还能不能再占这个部署的位置。
// 几个网关都有人排队时，每个最多占“上限 ÷ 网关数”，先占满的不能一直占着。
func (b *balancer) turn(deployment string) bool {
	others := b.limits.elsewhere(waitingSubject + deployment)
	if others == 0 {
		return true
	}
	var total, busy int64
	for _, r := range b.byDep[deployment] {
		if r.limit <= 0 {
			return true
		}
		if !r.draining && !r.benchmark {
			total += r.limit
		}
		busy += r.busy
	}
	if q := b.lanes[deployment]; q != nil && b.now().Before(q.yielded) {
		return false
	}
	return busy < max(1, (total+others)/(others+1))
}

// yield 在用完一次之后调用：上限比正在排队的网关还少，轮流的份额不到 1，就让别的网关先用一次。
func (b *balancer) yield(r *replica) {
	var total int64
	for _, x := range b.byDep[r.deployment] {
		total += x.limit
	}
	if r.limit <= 0 || total > b.limits.elsewhere(waitingSubject+r.deployment) {
		return
	}
	q := b.lanes[r.deployment]
	if q == nil {
		q = &lane{}
		b.lanes[r.deployment] = q
	}
	q.yielded = b.now().Add(yieldFor)
	b.tick()
}

// acquire 选一个副本；都满了就排队。ctx 结束时返回它的错误，排不上时返回 errBusy。
// joined 在开始排队时调用一次。
func (b *balancer) acquire(ctx context.Context, w waiter, until time.Time, joined func()) (*lease, error) {
	for {
		l, err := b.wait(ctx, w, until, joined)
		if err != nil {
			return nil, err
		}
		if l.limit <= 0 || b.limits.settled(ctx, busySubject+l.replicaID, l.limit, l.fleet) {
			return l, nil
		}
		l.release() // 和别的网关同时占了最后的位置，都退回，错开再试
		w.front, joined = true, func() {}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(rand.N(clashWait / 2)): //nolint:gosec // 错开重试
		}
	}
}

func (b *balancer) wait(ctx context.Context, w waiter, until time.Time, joined func()) (*lease, error) {
	b.mu.Lock()
	l, err := b.choose(&w.choice)
	if !errors.Is(err, errBusy) || !b.join(&w) {
		b.mu.Unlock()
		return l, err
	}
	b.mu.Unlock()
	joined()
	t := time.NewTimer(time.Until(until))
	defer t.Stop()
	select {
	case r := <-w.ready:
		return r.l, r.err
	case <-t.C:
		err = errBusy
	case <-ctx.Done():
		err = ctx.Err()
	}
	b.mu.Lock()
	b.leave(&w)
	b.mu.Unlock()
	select {
	case r := <-w.ready: // 正好这时轮到了
		if r.l != nil && ctx.Err() != nil {
			r.l.release()
			return nil, ctx.Err()
		}
		return r.l, r.err
	default:
	}
	return nil, err
}

// join 排进队里。排队的已经太多时返回假。
func (b *balancer) join(w *waiter) bool {
	free, now := int64(0), b.now()
	w.lanes = nil
	for i := range w.targets {
		t, here := &w.targets[i], false
		for _, r := range b.byDep[t.deployment] {
			if ok, _ := w.able(r, t, now); ok && r.limit > 0 {
				here = true
				free += b.limits.free(busySubject+r.id, r.limit, b.fleet)
			}
		}
		if here && !slices.Contains(w.lanes, t.deployment) {
			w.lanes = append(w.lanes, t.deployment)
		}
	}
	// 还有空位、只是在等控制面确认的，马上就会轮到，不占排队的名额。
	if !w.front && b.queued[w.service]+b.limits.elsewhere(queueSubject+w.service) >= b.limits.part(w.most, b.fleet)+free {
		return false
	}
	w.ready = make(chan served, 1)
	for _, d := range w.lanes {
		q := b.lanes[d]
		if q == nil {
			q = &lane{}
			b.lanes[d] = q
		}
		q.add(w)
		b.announce(d)
	}
	b.queued[w.service]++
	b.limits.set(queueSubject+w.service, b.queued[w.service], 0, b.fleet)
	b.tick()
	return true
}

// leave 离开全部的队，可以重复调用。
func (b *balancer) leave(w *waiter) {
	if len(w.lanes) == 0 {
		return
	}
	for _, d := range w.lanes {
		q := b.lanes[d]
		if q.remove(w); q.size == 0 && !b.now().Before(q.yielded) {
			delete(b.lanes, d)
		}
		b.announce(d)
	}
	w.lanes = nil
	if b.queued[w.service]--; b.queued[w.service] == 0 {
		delete(b.queued, w.service)
	}
	b.limits.set(queueSubject+w.service, b.queued[w.service], 0, b.fleet)
}

// announce 告诉别的网关这里有没有人在排队。只能去某个副本的不算：空出来的位置它不一定能用。
func (b *balancer) announce(deployment string) {
	n := int64(0)
	if q := b.lanes[deployment]; q != nil && q.open > 0 {
		n = 1
	}
	b.limits.set(waitingSubject+deployment, n, 0, b.fleet)
}

// most 是服务默认最多几个在排队：和它的部署能同时处理的总数一样多。
func (b *balancer) most(targets []target) (n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	seen := map[string]bool{}
	for _, t := range targets {
		if t.weight <= 0 || seen[t.deployment] {
			continue
		}
		seen[t.deployment] = true
		for _, r := range b.byDep[t.deployment] {
			if !r.draining && !r.benchmark {
				n += r.limit
			}
		}
	}
	return n
}

// dispatch 把空出来的位置分给排队的请求。
func (b *balancer) dispatch() {
	for d, q := range b.lanes {
		for q.size > 0 && b.open(d) && q.next(b.serve) {
		}
		if q.size == 0 && !b.now().Before(q.yielded) {
			delete(b.lanes, d)
		}
	}
}

// open 判断这个部署能不能再叫一个：有空位；或者能用的副本都没了，要告诉排队的人别等了。
func (b *balancer) open(deployment string) bool {
	now, any := b.now(), &choice{}
	gone, turn := true, b.turn(deployment)
	for _, r := range b.byDep[deployment] {
		if any.usable(r, now) {
			if gone = false; turn && b.room(r) {
				return true
			}
		}
	}
	return gone
}

// serve 给一个排队的请求选副本。返回假表示还轮不到它。
func (b *balancer) serve(w *waiter) bool {
	l, err := b.choose(&w.choice)
	if errors.Is(err, errBusy) {
		return false
	}
	b.leave(w)
	w.ready <- served{l, err}
	return true
}

// recheck 在别的网关的计数变了以后调用。
func (b *balancer) recheck() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dispatch()
}

// tick 在有人排队时定时再看一遍。
func (b *balancer) tick() {
	if b.ticking {
		return
	}
	b.ticking = true
	time.AfterFunc(recheckEvery, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.ticking = false
		if b.dispatch(); len(b.lanes) > 0 {
			b.tick()
		}
	})
}

// waiting 是正在排队的请求数，按服务。设了上限的服务没有人排队时是 0，没设的不列。
func (b *balancer) waiting(services []*pb.GwService) map[string]int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]int64{}
	for _, s := range services {
		if slices.ContainsFunc(s.Targets, func(t *pb.GwTarget) bool {
			return slices.ContainsFunc(b.byDep[t.Deployment], func(r *replica) bool { return r.limit > 0 })
		}) {
			out[s.Name] = 0
		}
	}
	for s, n := range b.queued {
		out[s] = n
	}
	return out
}

// 下面是限流计数里给过载保护用的部分。

// shared 判断现在能不能相信别的网关的计数：连着控制面，并且它在及时应答。调用时持有锁。
func (l *limiter) shared() bool {
	return l.online && (l.sent == nil || time.Since(l.sentAt) < shareWait)
}

// set 记下一个对象现在的数量。limit 是它的上限，没有时是 0；快满了的，变化要马上让别的网关知道。
func (l *limiter) set(subject string, n, limit int64, f fleet) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.get(subject, l.now().Unix()/60)
	if c.own.inflight == n {
		return
	}
	more := n > c.own.inflight
	c.own.inflight, c.dirty = n, true
	all := f.all - f.away
	if all > 1 && (limit <= 0 || more && 2*(n-c.acked.inflight) >= max(1, limit/limitError/all) || !more && 4*(n+c.others.inflight+1) >= 3*limit) {
		l.hurry()
	}
}

// room 判断一个对象能不能再加一个。
func (l *limiter) room(subject string, limit int64, f fleet) verdict {
	l.mu.Lock()
	defer l.mu.Unlock()
	c, shared := l.get(subject, l.now().Unix()/60), l.shared()
	v := judge(f.part(limit, shared), c.own.inflight, c.acked.inflight, c.others.inflight, 1, f.all-f.away, shared)
	if v == pending {
		l.hurry()
	}
	return v
}

// free 是一个对象离上限还差几个。
func (l *limiter) free(subject string, limit int64, f fleet) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	c, shared := l.get(subject, l.now().Unix()/60), l.shared()
	used := c.own.inflight
	if shared {
		used += c.others.inflight
	}
	return max(0, f.part(limit, shared)-used)
}

func (l *limiter) part(limit int64, f fleet) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return f.part(limit, l.shared())
}

// elsewhere 是一个对象在别的网关上的数量。
func (l *limiter) elsewhere(subject string) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if c := l.counters[subject]; c != nil && l.shared() {
		return c.others.inflight
	}
	return 0
}

// settled 确认刚占的位置没有和别的网关撞上。上限很小时，多占一个就超出太多，所以要等控制面确认。
// 每个网关最多有一个没确认的，加上它们也不超时就不用等。
func (l *limiter) settled(ctx context.Context, subject string, limit int64, f fleet) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	shared, n := l.shared(), f.all-f.away
	limit = f.part(limit, shared)
	qs, take := []quota{{subject: subject, inflight: limit}}, counts{inflight: 1}
	if !shared || n == 1 || !tight(qs, take, n) {
		return true
	}
	c := l.get(subject, l.now().Unix()/60)
	return c.own.inflight+c.others.inflight+n-1 <= limit || l.confirm(ctx, qs, take)
}

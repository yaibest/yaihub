// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	// ejectFor 是被动摘除的时长，之后放一个探测请求。
	ejectFor = 10 * time.Second
	// probeSettle 是探测请求连上之后，多久没有坏消息就算恢复。
	// 非流式请求要到生成完才有响应，不能一直占着探测名额。
	probeSettle = 2 * time.Second

	// metricsFresh 是引擎指标的有效期，过期后退回最少在途请求。
	metricsFresh = 3 * time.Second
	// decodeCost 是一个正在生成的请求折合成多少个待处理的提示词 token。
	decodeCost = 64

	stateReady     = "ready"
	stateBenchmark = "benchmark"
)

var (
	errNoReplica = errors.New("没有可用的副本")
	errFull      = errors.New("全部副本的实时会话已满")
	errNoPath    = errors.New("副本不支持这个接口")
	errBusy      = errors.New("全部副本都在处理上限那么多的请求")
)

// replica 是一个副本的配置和本网关看到的运行状态。
type replica struct {
	id, deployment string
	index          int32
	endpoints      []string
	engineKeys     []string // 和 endpoints 一一对应
	draining       bool
	removed        bool // 已不在副本列表里，但还有进行中的请求
	benchmark      bool // 正在压测，不接普通请求
	paths          map[string]bool
	adapters       map[string]string // 适配器名 → 请求里的模型名
	maxSessions    int64
	metrics        *pb.GwMetrics
	voices         *pb.GwVoiceApi

	limit        int64 // 同时处理几个请求，0 表示不限
	busy         int64 // 正在处理的普通请求，不含压测和实时会话
	inflight     int
	unstarted    int     // 还没收到第一个字节的请求数
	tokens       int64   // 这些请求的输入 token 数之和
	waiting      float64 // 引擎自己报告的排队数和运行数
	running      float64
	sampled      time.Time
	next         int       // 多个对外成员时轮流使用
	ejectedUntil time.Time // 零值表示正常；到期后要先通过一次探测
	probing      bool
}

// balancer 选副本并维护在途请求数和摘除状态。副本列表更新时，运行状态按副本标识保留。
type balancer struct {
	mu       sync.Mutex
	replicas map[string]*replica
	byDep    map[string][]*replica
	paths    map[string]bool // 全部副本的接口白名单之和
	average  float64         // 最近请求的平均输入 token 数
	now      func() time.Time

	// 过载保护，见 queue.go。
	limits  *limiter
	fleet   fleet
	lanes   map[string]*lane // 部署 → 它前面的队
	queued  map[string]int64 // 服务 → 在本网关排队的请求数
	ticking bool
}

func newBalancer() *balancer {
	b := &balancer{replicas: map[string]*replica{}, now: time.Now, limits: newLimiter(), lanes: map[string]*lane{}, queued: map[string]int64{}}
	b.update(nil, fleet{all: 1})
	return b
}

// update 换上新的副本列表。进行中的请求不受影响。
func (b *balancer) update(deps []*pb.GwDeployment, f fleet) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fleet = f
	next, byDep := map[string]*replica{}, map[string][]*replica{}
	b.paths = map[string]bool{}
	for _, ps := range catalog.EndpointPaths {
		for _, p := range ps {
			b.paths[p] = true
		}
	}
	for _, d := range deps {
		for _, x := range d.Replicas {
			if len(x.Endpoints) == 0 {
				continue
			}
			r := b.replicas[x.Id]
			if r == nil {
				r = &replica{id: x.Id}
			}
			keys := x.EngineKeys
			if len(keys) != len(x.Endpoints) { // 旧的控制面只给第一个成员的
				keys = slices.Repeat([]string{x.EngineKey}, len(x.Endpoints))
			}
			if !slices.Equal(r.endpoints, x.Endpoints) || !slices.Equal(r.engineKeys, keys) {
				r.ejectedUntil, r.probing = time.Time{}, false // 重新启动过，旧的判断作废
			}
			r.deployment, r.index, r.endpoints, r.engineKeys = d.Name, x.Index, x.Endpoints, keys
			if bench := x.State == stateBenchmark; bench != r.benchmark {
				r.benchmark, r.ejectedUntil, r.probing = bench, time.Time{}, false // 压测时的错误不影响恢复转发
			}
			r.draining, r.removed, r.paths = x.State != stateReady && !r.benchmark, false, map[string]bool{}
			r.adapters, r.maxSessions, r.metrics, r.voices = x.AdapterModels, int64(x.MaxSessions), x.Metrics, x.VoiceApi
			if r.limit != int64(d.MaxInflight) {
				b.limits.set(busySubject+r.id, 0, 0, f)
				r.limit = int64(d.MaxInflight)
				b.count(r)
			}
			for _, p := range x.Paths {
				r.paths[p], b.paths[p] = true, true
			}
			next[r.id] = r
			byDep[d.Name] = append(byDep[d.Name], r)
		}
	}
	for id, r := range b.replicas {
		if next[id] == nil && r.inflight > 0 {
			r.removed = true
			next[id] = r
		}
	}
	b.replicas, b.byDep = next, byDep
	b.dispatch()
}

func (b *balancer) knownPath(p string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.paths[p]
}

// target 是一个可选的部署和它的分流权重。adapter 不为空时要用部署里的这个 LoRA 适配器。
type target struct {
	deployment string
	weight     int32
	adapter    string
	external   bool // 外部来源，adapter 是模型名
	overload   bool // 自己的部署只是忙不过来时，也可以去这个外部来源
}

// lease 是一次转发占用的副本。model 是请求里要填的模型名。
type lease struct {
	b                                             *balancer
	r                                             *replica
	replicaID, deployment, model, addr, engineKey string
	index                                         int32
	endpoint                                      int
	estimate                                      int64
	waiting                                       bool // 还没收到第一个字节
	probe, done                                   bool
	ordinary                                      bool // 算在“同时处理几个请求”里
	limit                                         int64
	fleet                                         fleet
	voices                                        *pb.GwVoiceApi
	maxSessions                                   int64
	session                                       *ticket // 占用的会话名额
}

// choice 是选副本的条件。
type choice struct {
	targets  []target
	path     string
	only     string // 只用这个副本
	sticky   bool   // only 来自之前的响应：排空中的副本也要接着用
	endpoint int    // 粘滞请求要回到的对外成员
	tried    map[string]bool
	// benchmark 表示压测请求：只能发给已摘出转发的副本，并且不看摘除状态。
	benchmark bool
	byLoad    bool
	prefix    uint64 // 不为 0 时按前缀选，见 prefix.go
	estimate  int64
	voice     bool // 要能用上传的音色
	// sessions 不为空时按会话数选副本，返回副本在全部网关上的会话数。
	sessions func(replica string) int64
}

// usable 判断副本能不能接这个请求。
func (c *choice) usable(r *replica, now time.Time) bool {
	switch {
	case c.only != "" && r.id != c.only, r.benchmark != c.benchmark, r.draining && !c.sticky, c.tried[r.id]:
		return false
	case c.benchmark:
		return true
	}
	return r.ejectedUntil.IsZero() || (!r.probing && !now.Before(r.ejectedUntil))
}

// ordinary 判断是不是普通请求。压测和实时会话不受“同时处理几个请求”的限制。
func (c *choice) ordinary() bool { return !c.benchmark && c.sessions == nil }

// able 判断副本能不能处理这个请求，不看忙不忙。
func (c *choice) able(r *replica, t *target, now time.Time) (ok, wrongPath bool) {
	if t.weight <= 0 && !c.sticky || !c.usable(r, now) || (t.adapter != "" && r.adapters[t.adapter] == "") {
		return false, false
	}
	if !r.paths[c.path] || c.voice && r.voices == nil {
		return false, true
	}
	return true, false
}

// pick 先按权重选部署，再在部署里选负担最轻的副本。
func (b *balancer) pick(c choice) (*lease, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.choose(&c)
}

func (b *balancer) choose(c *choice) (*lease, error) {
	now := b.now()
	type option struct {
		target
		best []*replica
	}
	var options []option
	total, wrongPath, full, busy := int32(0), false, false, false
	for _, t := range c.targets {
		var able []*replica
		turn := !c.ordinary() || b.turn(t.deployment)
		for _, r := range b.byDep[t.deployment] {
			ok, wrong := c.able(r, &t, now)
			if wrongPath = wrongPath || wrong; !ok {
				continue
			}
			if c.ordinary() && (!turn || !b.room(r)) {
				busy = true
				continue
			}
			if c.sessions != nil && r.maxSessions > 0 && c.sessions(r.id) >= r.maxSessions {
				full = true
				continue
			}
			able = append(able, r)
		}
		if len(able) > 0 {
			t.weight = max(1, t.weight)
			total += t.weight
			if c.prefix != 0 {
				options = append(options, option{t, []*replica{near(c.prefix, able)}})
				continue
			}
			options = append(options, option{t, lightest(able, b.measure(c, able, now))})
		}
	}
	if busy { // 自己的部署只是忙不过来，等一等就有空位；这时去外部要花钱，写明了才去
		options = slices.DeleteFunc(options, func(o option) bool {
			if o.external && !o.overload {
				total -= o.weight
				return true
			}
			return false
		})
	}
	if len(options) == 0 {
		switch {
		case busy:
			return nil, errBusy
		case full:
			return nil, errFull
		case wrongPath:
			return nil, errNoPath
		}
		return nil, errNoReplica
	}
	var o option
	if c.prefix != 0 {
		o = slices.MaxFunc(options, func(a, b option) int {
			return cmp.Compare(affinity(c.prefix, a.deployment+":"+a.adapter, a.weight), affinity(c.prefix, b.deployment+":"+b.adapter, b.weight))
		})
	} else {
		x := rand.Int32N(total) //nolint:gosec // 分流不需要密码学随机数
		for _, o = range options {
			if x -= o.weight; x < 0 {
				break
			}
		}
	}
	r := o.best[rand.IntN(len(o.best))] //nolint:gosec // 同上
	at := c.endpoint
	if c.prefix != 0 {
		at = facing(c.prefix, r)
	} else if !c.sticky || at >= len(r.endpoints) {
		r.next++
		at = r.next % len(r.endpoints)
	}
	l := &lease{b: b, r: r, replicaID: r.id, deployment: r.deployment, model: r.deployment, addr: r.endpoints[at], endpoint: at, engineKey: r.engineKeys[at], index: r.index,
		estimate: c.estimate, waiting: true, voices: r.voices, maxSessions: r.maxSessions, ordinary: c.ordinary()}
	if l.ordinary {
		l.limit, l.fleet = r.limit, b.fleet
	}
	if o.adapter != "" {
		l.model = r.adapters[o.adapter]
	}
	if l.ordinary {
		r.busy++
		b.count(r)
	}
	r.inflight++
	r.unstarted++
	r.tokens += c.estimate
	b.average += (float64(c.estimate) - b.average) / 32
	if !r.ejectedUntil.IsZero() && !c.benchmark {
		r.probing, l.probe = true, true
	}
	return l, nil
}

// measure 选择衡量负担的方式。
func (b *balancer) measure(c *choice, able []*replica, now time.Time) func(*replica) float64 {
	if c.sessions != nil {
		return func(r *replica) float64 { return float64(c.sessions(r.id)) }
	}
	least := func(r *replica) float64 { return float64(r.inflight) }
	if !c.byLoad {
		return least
	}
	for _, r := range able {
		if now.Sub(r.sampled) > metricsFresh {
			return least // 有一个副本的指标过期就没法比较
		}
	}
	return func(r *replica) float64 { return r.load(b.average) }
}

// load 估算一个新请求要等多少 token 才轮到自己。
// 本网关的请求知道各有多长；其他网关的只知道排队个数，按平均长度算。
func (r *replica) load(average float64) float64 {
	others := max(0, r.waiting-float64(r.unstarted))
	return float64(r.tokens) + average*others + decodeCost*max(r.running, float64(r.inflight))
}

// lightest 返回负担最轻的副本，可能不止一个。
func lightest(rs []*replica, weigh func(*replica) float64) []*replica {
	var best []*replica
	least := 0.0
	for _, r := range rs {
		w := weigh(r)
		if len(best) == 0 || w < least {
			best, least = best[:0], w
		}
		if w == least {
			best = append(best, r)
		}
	}
	return best
}

// started 表示副本已开始返回内容，提示词处理完了。
func (l *lease) started() {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	l.settle()
}

func (l *lease) settle() {
	if l.waiting {
		l.waiting = false
		l.r.unstarted--
		l.r.tokens -= l.estimate
	}
}

// find 返回副本所在的部署和是否处于压测状态。
func (b *balancer) find(id string) (deployment string, benchmark bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r := b.replicas[id]; r != nil && !r.removed {
		return r.deployment, r.benchmark
	}
	return "", false
}

// title 用于响应头，告诉控制台请求由谁处理。
func (l *lease) title() string {
	if l.recorded() == "" {
		return l.deployment
	}
	return fmt.Sprintf("%s/%d", l.deployment, l.index)
}

// recorded 是记在用量和请求记录里的副本标识。外部来源没有副本，为空。
func (l *lease) recorded() string {
	if _, ok := wire.External(l.deployment); ok {
		return ""
	}
	return l.replicaID
}

// fail 摘除副本。
func (l *lease) fail() {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	if l.r.benchmark {
		return // 压测要看到真实的错误，不摘除
	}
	l.r.ejectedUntil, l.r.probing, l.probe = l.b.now().Add(ejectFor), false, false
}

// ok 在探测成功时恢复副本。
func (l *lease) ok() {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	if l.probe {
		l.r.ejectedUntil, l.r.probing, l.probe = time.Time{}, false, false
	}
}

// release 归还副本，可以重复调用。
func (l *lease) release() {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	if l.done {
		return
	}
	l.done = true
	if l.session != nil {
		l.session.done(0)
	}
	l.settle()
	l.r.inflight--
	if l.ordinary {
		l.r.busy--
		l.b.count(l.r)
		l.b.yield(l.r)
	}
	if l.probe {
		l.r.probing, l.probe = false, false // 没有结论，留给下一个请求
	}
	if l.r.removed && l.r.inflight == 0 {
		delete(l.b.replicas, l.r.id)
	}
	l.b.dispatch()
}

// stats 返回在途请求数和被摘除的副本。
// load 是一个部署在本网关看来的负载。
type load struct{ replicas, ejected, inflight int }

// loads 按部署汇总。已经不在副本列表里、还有进行中的请求的副本，只算请求数。
func (b *balancer) loads() map[string]load {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]load{}
	for _, r := range b.replicas {
		x := out[r.deployment]
		x.inflight += r.inflight
		if !r.removed {
			x.replicas++
			if !r.ejectedUntil.IsZero() {
				x.ejected++
			}
		}
		out[r.deployment] = x
	}
	return out
}

func (b *balancer) stats() (inflight map[string]int32, ejected []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	inflight = map[string]int32{}
	for _, id := range slices.Sorted(maps.Keys(b.replicas)) {
		r := b.replicas[id]
		if r.inflight > 0 {
			inflight[id] = int32(r.inflight) //nolint:gosec // 不会超过连接数
		}
		if !r.ejectedUntil.IsZero() && !r.removed {
			ejected = append(ejected, id)
		}
	}
	return inflight, ejected
}

// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
)

// 备用目标：分流的目标都用不了时依次试，见设计 17“备用目标”。选副本在 exchange.pick，这里记着哪些服务正在用。

const (
	// fallbackHold 是分流的目标恢复以后，多久没有再用备用才算结束。
	fallbackHold = 5 * time.Second
	// busyHold 是因为接不下才用备用时的。忙的时候副本都是好的，忽多忽少，要等久一点。
	busyHold = time.Minute
	// quietHold：出错的副本要有请求去试才知道好没好。一直没有请求，就不再说它正在用备用。
	quietHold = 10 * time.Minute
)

type fallbackUse struct {
	target string
	busy   bool
	last   time.Time
}

// fallbackBook 记着正在用备用目标的服务。
type fallbackBook struct {
	mu sync.Mutex
	on map[string]fallbackUse
}

func newFallbackBook() *fallbackBook { return &fallbackBook{on: map[string]fallbackUse{}} }

func (b *fallbackBook) use(service, target string, busy bool, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.on[service] = fallbackUse{target, busy, now}
}

// fallbacks 列出正在用备用目标的服务，已经结束的去掉。
func (p *Proxy) fallbacks() []*pb.FallbackUse {
	p.fallback.mu.Lock()
	defer p.fallback.mu.Unlock()
	c, now := p.cfg.Load(), p.now()
	var out []*pb.FallbackUse
	for _, name := range slices.Sorted(maps.Keys(p.fallback.on)) {
		u := p.fallback.on[name]
		s := c.services[name]
		if s == nil || len(s.Fallback) == 0 || p.bal.recovered(p.usable(c, s), now.Sub(u.last), u.busy) {
			delete(p.fallback.on, name)
			continue
		}
		out = append(out, &pb.FallbackUse{Service: name, Target: u.target, Busy: u.busy})
	}
	return out
}

// overloadBook 记着最近因为忙不过来拒绝过请求的服务。
type overloadBook struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (b *overloadBook) use(service string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.last[service] = now
}

// services 列出还算过载的服务：最近一分钟里拒绝过。
func (b *overloadBook) services(now time.Time) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	maps.DeleteFunc(b.last, func(_ string, at time.Time) bool { return now.Sub(at) >= busyHold })
	return slices.Sorted(maps.Keys(b.last))
}

// recovered 判断分流的目标是不是又能用了。quiet 是多久没有用过备用。
func (b *balancer) recovered(targets []*pb.GwTarget, quiet time.Duration, busy bool) bool {
	hold := fallbackHold
	if busy {
		hold = busyHold
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	for _, t := range targets {
		if t.Weight <= 0 {
			continue
		}
		for _, r := range b.byDep[t.Deployment] {
			switch {
			case r.draining, r.benchmark, t.Adapter != "" && r.adapters[t.Adapter] == "":
			case r.ejectedUntil.IsZero() && quiet >= hold, now.After(r.ejectedUntil) && quiet >= quietHold:
				return true
			}
		}
	}
	return false
}

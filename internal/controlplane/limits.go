// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
)

// staleGauge 是旧版网关断开之后，它的会话数和在途请求数还算多久。新版的见 fleet。
// 网关可能只是和控制面断开，会话仍在进行；也可能已经退出。
const staleGauge = time.Minute

// limitBook 汇总各网关的限流计数，告诉每个网关其他网关用了多少。规则见设计 05“限流”。
type limitBook struct {
	mu       sync.Mutex
	gateways map[string]*gatewayCounts
}

type gatewayCounts struct {
	counts map[string]*pb.LimitCount
	left   time.Time // 断开的时间，零值表示还连着
	conn   *limitConn
}

// limitConn 是一条连接待发送的变化。多次变化合并成一次，不会越积越多。
type limitConn struct {
	id    string
	dirty map[string]bool
	seq   int64
	kick  chan struct{}
}

func (c *limitConn) wake() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

func newLimitBook() *limitBook { return &limitBook{gateways: map[string]*gatewayCounts{}} }

func (b *limitBook) join(id string) *limitConn {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := &limitConn{id: id, dirty: map[string]bool{}, kick: make(chan struct{}, 1)}
	g := b.gateways[id]
	if g == nil {
		g = &gatewayCounts{counts: map[string]*pb.LimitCount{}}
		b.gateways[id] = g
	}
	g.conn, g.left = c, time.Time{}
	for other, o := range b.gateways {
		if other != id {
			for s := range o.counts {
				c.dirty[s] = true
			}
		}
	}
	return c
}

// leave 记下一个网关断开了。reserved 为真时，它的那一份另外留着，或者它已经正常退出，不用再算它的计数。
func (b *limitBook) leave(c *limitConn, reserved bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	g := b.gateways[c.id]
	if g == nil || g.conn != c {
		return
	}
	if g.conn, g.left = nil, time.Now(); reserved {
		delete(b.gateways, c.id)
		b.changed(c.id, slices.Collect(maps.Keys(g.counts)))
	}
}

// changed 通知其他网关。调用时持有锁。
func (b *limitBook) changed(from string, subjects []string) {
	for id, g := range b.gateways {
		if id == from || g.conn == nil || len(subjects) == 0 {
			continue
		}
		for _, s := range subjects {
			g.conn.dirty[s] = true
		}
		g.conn.wake()
	}
}

func (b *limitBook) report(c *limitConn, s *pb.GatewayStats) {
	if s.LimitsSeq == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	g := b.gateways[c.id]
	if g == nil || g.conn != c {
		return
	}
	var subjects []string
	if s.LimitsFull {
		subjects = slices.Collect(maps.Keys(g.counts))
		g.counts = map[string]*pb.LimitCount{}
	}
	for _, x := range s.Limits {
		g.counts[x.Subject] = x
		subjects = append(subjects, x.Subject)
	}
	c.seq = s.LimitsSeq
	c.wake()
	b.changed(c.id, subjects)
}

// take 取出要发给一个网关的内容：有变化的对象在其他网关上的合计。
func (b *limitBook) take(c *limitConn) *pb.LimitShare {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := &pb.LimitShare{Seq: c.seq}
	for s := range c.dirty {
		sum := &pb.LimitCount{Subject: s}
		for id, g := range b.gateways {
			x := g.counts[s]
			if id == c.id || x == nil {
				continue
			}
			sum.Sessions += x.Sessions
			sum.Inflight += x.Inflight
			if x.Minute > sum.Minute {
				sum.Minute, sum.Requests, sum.Tokens, sum.Images = x.Minute, 0, 0, 0
			}
			if x.Minute == sum.Minute {
				sum.Requests += x.Requests
				sum.Tokens += x.Tokens
				sum.Images += x.Images
			}
		}
		out.Others = append(out.Others, sum)
	}
	clear(c.dirty)
	return out
}

// expire 清掉离开的网关和用不到的计数。
func (b *limitBook) expire(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	minute := now.Unix() / 60
	for id, g := range b.gateways {
		if !g.left.IsZero() && now.Sub(g.left) > staleGauge {
			delete(b.gateways, id)
			b.changed(id, slices.Collect(maps.Keys(g.counts)))
			continue
		}
		for s, x := range g.counts {
			if x.Minute < minute-1 && x.Sessions == 0 && x.Inflight == 0 {
				delete(g.counts, s)
			}
		}
	}
}

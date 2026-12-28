// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"
	"slices"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
)

// 过载保护：每个副本同时处理的请求有上限，超过的在网关排队，见设计 18 的第 1、2 节。
// 排队和拒绝都由网关做；控制面保存设置、给出建议值，并记下哪些服务正在拒绝请求。

const (
	maxInflightLimit = 100_000
	maxQueueLimit    = 100_000
	// overloadHold 是网关在最后一次拒绝以后，还报多久“过载”。和网关里的 busyHold 相同。
	overloadHold = time.Minute
)

// priorityPB 是密钥的请求优先级在快照里的写法。
var priorityPB = map[api.KeyPriority]int32{api.PriorityHigh: 1, api.PriorityNormal: 0, api.PriorityLow: -1}

// checkPriority 检查谁能设请求优先级。“高”只有管理员能设，否则人人都会设成高；管理员设好的，别人可以留着。
func checkPriority(ctx context.Context, now, old api.KeyPriority) error {
	if u := auditOf(ctx).user; now == api.PriorityHigh && old != now && u != nil && u.Role != api.RoleAdmin {
		return forbidden("只有管理员能把请求优先级设成高。可以选普通或低")
	}
	return nil
}

// checkQueue 检查服务的排队设置。
func checkQueue(sp *api.ServiceSpec) error {
	if n := sp.MaxQueue; n != nil && (*n < 0 || *n > maxQueueLimit) {
		return invalid("maxQueue 应在 0–%d 之间，0 表示不排队", maxQueueLimit)
	}
	if sp.QueueTimeout != "" {
		if d, err := time.ParseDuration(sp.QueueTimeout); err != nil || d < time.Second || d > 10*time.Minute {
			return invalid("queueTimeout 应在 1s–10m 之间：%q", sp.QueueTimeout)
		}
	}
	return nil
}

// inflightAdvice 由容量档案给出 maxInflight 的建议值。没有压到头的不给：不知道上限在哪里。
func inflightAdvice(p *profileRow) *api.InflightAdvice {
	if p == nil {
		return nil
	}
	n := int(p.Doc.Capacity.Concurrency)
	if n < 1 {
		return nil
	}
	out := &api.InflightAdvice{BenchmarkId: p.BenchmarkID, MeasuredAt: p.CreatedAt}
	if p.Doc.Capacity.LowerBound {
		out.Message = fmt.Sprintf("那次压测没有压到上限，只知道不低于 %d。请把最大并发调大，再压一次", n)
	} else {
		out.Value = min(n, maxInflightLimit)
	}
	return out
}

// reportOverloads 换上网关报来的列表，返回有没有变化。
func (c *gatewayConn) reportOverloads(now []string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.overloaded != nil && slices.Equal(c.overloaded, now) {
		return false
	}
	c.overloaded = append([]string{}, now...)
	return true
}

// overloads 汇总全部网关。sure 表示连着的网关都报过了，不在里面的就是没有过载。
func (h *gatewayHub) overloads() (names map[string]bool, sure bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	names, sure = map[string]bool{}, len(h.conns) > 0
	for _, c := range h.conns {
		c.mu.Lock()
		sure = sure && c.overloaded != nil
		for _, n := range c.overloaded {
			names[n] = true
		}
		c.mu.Unlock()
	}
	return names, sure
}

// overload 是 service_overloads 的一行：正在拒绝请求的服务。
type overload struct {
	Service string    `db:"service"`
	Since   time.Time `db:"since"`
	Project string    `db:"project"`
}

const (
	overloadTitle = "忙不过来，在拒绝请求"
	overloadText  = "副本都在处理上限那么多的请求，排队的也满了，或等得太久。可以增加副本；常常这样时，也可以给它设备用目标"
)

func (s *Server) overloaded(ctx context.Context) (map[string]overload, error) {
	rows, err := store.Many[overload](ctx, s.db, `SELECT o.*, s.project FROM service_overloads o JOIN services s ON s.name=o.service ORDER BY o.service`)
	out := map[string]overload{}
	for _, r := range rows {
		out[r.Service] = r
	}
	return out, err
}

// trackOverloads 记下哪些服务正在拒绝请求，开始和结束各写一个事件，不会每个请求写一次。
func (s *Server) trackOverloads(ctx context.Context, w *World) error {
	now, sure := s.gateways.overloads()
	was, err := s.overloaded(ctx)
	if err != nil {
		return err
	}
	for _, v := range w.Services {
		old, on := was[v.Name]
		switch {
		case now[v.Name] && !on:
			if _, err := s.db.Exec(ctx, `INSERT INTO service_overloads (service) VALUES ($1) ON CONFLICT DO NOTHING`, v.Name); err != nil {
				return err
			}
			s.emit(ctx, api.LevelWarn, "service/"+v.Name, "OverloadStarted", overloadTitle+"："+overloadText)
		case !now[v.Name] && on && sure:
			if _, err := s.db.Exec(ctx, `DELETE FROM service_overloads WHERE service=$1`, v.Name); err != nil {
				return err
			}
			s.emit(ctx, api.LevelGood, "service/"+v.Name, "OverloadEnded", "不再拒绝请求，一共持续了 "+human(rough(w.Now.Sub(old.Since)-overloadHold)))
		}
	}
	return nil
}

// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// 备用目标：分流的目标都用不了时，网关依次试它们，见设计 17“备用目标”。
// 用没用由网关判断并上报；控制面记下来，开始和结束各写一个事件。

// maxFallback 是一个服务最多几个备用目标。每一层都连不上时，每层要等好几秒，太多了调用方等不起。
const maxFallback = 5

// targetsOf 列出服务用到的全部目标，备用的也算。
func targetsOf(sp *api.ServiceSpec) []api.ServiceTarget {
	out := slices.Clone(sp.Targets)
	for _, t := range sp.Fallback {
		out = append(out, api.ServiceTarget{Deployment: t.Deployment, Adapter: t.Adapter, External: t.External, Model: t.Model, OnOverload: t.OnOverload})
	}
	return out
}

// targetTitle 是写给人看的目标名。
func targetTitle(t api.ServiceTarget) string {
	if t.External != "" {
		return "外部来源 " + t.External + " 的 " + t.Model
	}
	return strings.TrimSuffix(t.Deployment+" 的适配器 "+t.Adapter, " 的适配器 ")
}

func fallbackTitles(sp *api.ServiceSpec) []string {
	var out []string
	for _, t := range targetsOf(&api.ServiceSpec{Fallback: sp.Fallback}) {
		out = append(out, targetTitle(t))
	}
	return out
}

// checkFallback 检查备用目标的写法。部署在不在，和分流的一起查。
func checkFallback(sp *api.ServiceSpec) error {
	if len(sp.Fallback) > maxFallback {
		return invalid("备用目标最多 %d 个", maxFallback)
	}
	used := map[string]bool{}
	for _, t := range sp.Targets {
		used[targetTitle(t)] = t.Weight > 0
	}
	for _, name := range fallbackTitles(sp) {
		if used[name] {
			return invalid("%s 已经在分流里，或在备用目标里重复出现。备用目标要用别的部署或外部来源", name)
		}
		used[name] = true
	}
	return nil
}

// fallbackUse 是 service_fallbacks 的一行：正在用备用目标的服务。
type fallbackUse struct {
	Service string    `db:"service"`
	Target  string    `db:"target"`
	Busy    bool      `db:"busy"`
	Since   time.Time `db:"since"`
	Project string    `db:"project"`
}

func (u *fallbackUse) text() (title, message string) {
	if u.Busy {
		return "接不下，正在用备用目标", "分流的部署忙不过来，多出来的请求转给了" + spareTitle(u.Target)
	}
	return "正在用备用目标", "分流的目标都用不了，请求转给了" + spareTitle(u.Target)
}

// spareTitle 把网关报来的目标名写给人看。发到外部的要写明。
func spareTitle(target string) string {
	if name, ok := wire.External(target); ok {
		return "外部来源 " + name + "，会发到公司外面"
	}
	return " " + target
}

func (u *fallbackUse) level() api.Level {
	if u.Busy {
		return api.LevelWarn
	}
	return api.LevelSerious
}

func (s *Server) usingFallbacks(ctx context.Context) (map[string]fallbackUse, error) {
	rows, err := store.Many[fallbackUse](ctx, s.db, `SELECT f.*, s.project FROM service_fallbacks f JOIN services s ON s.name=f.service ORDER BY f.service`)
	out := map[string]fallbackUse{}
	for _, r := range rows {
		out[r.Service] = r
	}
	return out, err
}

// reportFallbacks 换上网关报来的列表，返回有没有变化。
func (c *gatewayConn) reportFallbacks(now []*pb.FallbackUse) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	was, next := c.fallbacks, make(map[string]*pb.FallbackUse, len(now))
	changed := was == nil || len(was) != len(now)
	for _, u := range now {
		old := was[u.Service]
		changed = changed || old.GetTarget() != u.Target || old.GetBusy() != u.Busy
		next[u.Service] = u
	}
	c.fallbacks = next
	return changed
}

// fallbacks 汇总全部网关。sure 表示连着的网关都报过了，不在里面的就是没有在用。
func (h *gatewayHub) fallbacks() (using map[string]*pb.FallbackUse, sure bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	using, sure = map[string]*pb.FallbackUse{}, len(h.conns) > 0
	for _, c := range h.conns {
		c.mu.Lock()
		sure = sure && c.fallbacks != nil
		for name, u := range c.fallbacks {
			if old := using[name]; old == nil || old.Busy && !u.Busy { // 有一个网关连不上，就按坏了算
				using[name] = u
			}
		}
		c.mu.Unlock()
	}
	return using, sure
}

// trackFallbacks 记下哪些服务正在用备用目标，开始和结束各写一个事件。
func (s *Server) trackFallbacks(ctx context.Context, w *World) error {
	now, sure := s.gateways.fallbacks()
	was, err := s.usingFallbacks(ctx)
	if err != nil {
		return err
	}
	by := w.byDeployment()
	for _, v := range w.Services {
		u, old := now[v.Name], was[v.Name]
		switch {
		case u != nil && (old.Target != u.Target || old.Busy != u.Busy):
			n := fallbackUse{Service: v.Name, Target: u.Target, Busy: u.Busy}
			if _, err := s.db.Exec(ctx, `INSERT INTO service_fallbacks (service, target, busy) VALUES ($1,$2,$3) ON CONFLICT (service) DO UPDATE SET target=excluded.target, busy=excluded.busy`, n.Service, n.Target, n.Busy); err != nil {
				return err
			}
			if old.Service == "" {
				title, msg := n.text()
				s.emit(ctx, n.level(), "service/"+v.Name, "FallbackStarted", title+"："+msg)
			}
		case u == nil && old.Service != "" && sure && (len(v.Spec.Fallback) == 0 || w.serves(&v.Spec, by)): // 网关重启过就不记得了，所以还要看分流的部署好没好
			if _, err := s.db.Exec(ctx, `DELETE FROM service_fallbacks WHERE service=$1`, v.Name); err != nil {
				return err
			}
			s.emit(ctx, api.LevelGood, "service/"+v.Name, "FallbackEnded", fmt.Sprintf("不再用备用目标 %s，一共用了 %s", strings.Replace(old.Target, wire.ExternalTarget(""), "外部来源 ", 1), human(rough(w.Now.Sub(old.Since)))))
		}
	}
	return nil
}

// rough 把用了多久取整：十分钟以上精确到分钟，十小时以上精确到小时。
func rough(d time.Duration) time.Duration {
	switch {
	case d >= 10*time.Hour:
		return d.Round(time.Hour)
	case d >= 10*time.Minute:
		return d.Round(time.Minute)
	}
	return max(d, time.Second)
}

// serves 判断分流的目标里有没有能接请求的。外部来源好不好不知道，当成能接。
func (w *World) serves(sp *api.ServiceSpec, by map[string][]*Replica) bool {
	return slices.ContainsFunc(sp.Targets, func(t api.ServiceTarget) bool {
		return t.Weight > 0 && (t.External != "" || slices.ContainsFunc(by[t.Deployment], func(r *Replica) bool { return !r.gone && !r.Standby && r.State == api.ReplicaRunning }))
	})
}

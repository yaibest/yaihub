// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/cron"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// 自动扩缩：按正在处理和正在排队的请求数，在上下限之间增减副本。规则见设计 18 第 4 节。
//
// 不看余量：余量按已经结束的请求算，一个要跑 10 分钟的请求结束之前看不见，正忙的副本会被当成空闲减掉。

const (
	defaultScaleTarget = 0.7
	maxReplicas        = 1000
	maxSchedules       = 50

	scaleSlots  = 6  // 一分钟分成几段来记
	shrinkAfter = 15 // 最近这么多分钟里，每一分钟都用不了这么多副本，才减
	shrinkEvery = 5  // 减了一个以后，过这么多分钟再减下一个
)

// scaler 记着每个部署最近的负载。只在主控制面上有内容，换主以后重新攒；没攒够时不减。
type scaler struct {
	minute time.Duration // 规则里的一分钟，测试时调短

	mu    sync.Mutex
	loads map[string]*loadBook
}

func newScaler(minute time.Duration) *scaler {
	return &scaler{minute: cmp.Or(minute, time.Minute), loads: map[string]*loadBook{}}
}

func (s *scaler) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.loads)
}

// status 是一个部署现在的情况；还没有算过时为空。
func (s *scaler) status(name string) *api.Autoscaling {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.loads[name]; b != nil && b.status != nil {
		out := *b.status
		return &out
	}
	return nil
}

// loadBook 是一个部署最近 15 分钟的负载。
type loadBook struct {
	slot     time.Duration
	slots    [shrinkAfter * scaleSlots]loadSlot
	at       time.Time // 上一次记的时间
	up, down time.Time // 上一次加、减的时间
	short    bool      // 已经说过放不下
	status   *api.Autoscaling
}

type loadSlot struct {
	n                int64 // 第几段
	seconds          float64
	inflight, queued float64 // 乘了时间的
	blind            bool    // 有网关看不见
}

// observe 记下现在的负载，算到上一次记到现在这一段。隔得太久时中间不知道，只算最近的。
func (b *loadBook) observe(now time.Time, inflight, queued float64, blind bool) {
	from := b.at
	if b.at = now; from.IsZero() {
		return
	}
	if most := now.Add(-3 * b.slot); from.Before(most) {
		from = most
	}
	for from.Before(now) {
		n := from.UnixNano() / int64(b.slot)
		to := time.Unix(0, (n+1)*int64(b.slot))
		if to.After(now) {
			to = now
		}
		s, spent := &b.slots[n%int64(len(b.slots))], to.Sub(from).Seconds()
		if s.n != n {
			*s = loadSlot{n: n}
		}
		s.seconds += spent
		s.inflight += inflight * spent
		s.queued += queued * spent
		s.blind = s.blind || blind
		from = to
	}
}

// forget 忘掉负载，加减的时间留着。
func (b *loadBook) forget() {
	b.slots, b.at = [shrinkAfter * scaleSlots]loadSlot{}, time.Time{}
}

// minute 是往前数第 ago 个一分钟的平均。缺了一段以上时 ok 为假。
func (b *loadBook) minute(now time.Time, ago int) (inflight, queued float64, blind, ok bool) {
	last := now.UnixNano()/int64(b.slot) - int64(ago*scaleSlots)
	seconds, have := 0.0, 0
	for n := last - scaleSlots + 1; n <= last; n++ {
		if s := &b.slots[n%int64(len(b.slots))]; s.n == n && s.seconds > 0 {
			have++
			seconds += s.seconds
			inflight, queued, blind = inflight+s.inflight, queued+s.queued, blind || s.blind
		}
	}
	if have < scaleSlots-1 {
		return 0, 0, blind, false
	}
	return inflight / seconds, queued / seconds, blind, true
}

// ---------- 设置 ----------

func scaleTarget(a *api.Autoscale) float64 { return cmp.Or(a.Target, defaultScaleTarget) }

func checkAutoscale(a *api.Autoscale) error {
	switch {
	case a.Min < 1:
		return invalid("autoscale.min 至少是 1：没有副本时，第一个请求要等模型加载几分钟")
	case a.Max < a.Min || a.Max > maxReplicas:
		return invalid("autoscale.max 应在 %d 和 %d 之间", a.Min, maxReplicas)
	case a.PerReplica < 0 || a.PerReplica > maxInflightLimit:
		return invalid("autoscale.perReplica 应在 1–%d 之间；不写时按 maxInflight 或容量档案算", maxInflightLimit)
	case a.Target < 0 || a.Target > 1:
		return invalid("autoscale.target 应大于 0、不超过 1，例如 0.7 表示平时用到七成")
	case len(a.Schedules) > maxSchedules:
		return invalid("autoscale.schedules 最多 %d 条", maxSchedules)
	}
	for _, x := range a.Schedules {
		if _, err := cron.Parse(x.Cron); err != nil {
			return invalid("autoscale.schedules：%v", err)
		}
		if x.Min < a.Min || x.Min > a.Max {
			return invalid("时间表 %q 的 min 应在 %d 和 %d 之间", x.Cron, a.Min, a.Max)
		}
	}
	return nil
}

// autoscaleText 用在差异和事件里。
func autoscaleText(a *api.Autoscale) string {
	if a == nil {
		return "关"
	}
	out := fmt.Sprintf("%d–%d 个", a.Min, a.Max)
	if a.PerReplica > 0 {
		out += fmt.Sprintf("，每个副本处理 %d 个", a.PerReplica)
	}
	if t := scaleTarget(a); t != defaultScaleTarget {
		out += fmt.Sprintf("，用到 %.0f%%", t*100)
	}
	for _, x := range a.Schedules {
		out += fmt.Sprintf("，%s 起最少 %d 个", x.Cron, x.Min)
	}
	return out
}

// planAutoscale 算出改完以后的自动扩缩和副本数。
func (s *Server) planAutoscale(ctx context.Context, c *change) error {
	in := &c.in
	if in.Autoscale != nil {
		if c.auto = nil; in.Autoscale.Max != 0 {
			if in.Replicas != nil {
				return invalid("写了 autoscale 就不要写 replicas：副本数由平台在上下限之间调整")
			}
			if err := checkAutoscale(in.Autoscale); err != nil {
				return err
			}
			c.auto = in.Autoscale
		}
	}
	if c.auto == nil {
		return nil
	}
	if in.Replicas != nil && *in.Replicas != c.want {
		return scaledByPlatform(in.Name)
	}
	in.Replicas = nil
	if c.want = min(max(c.want, c.auto.Min), c.auto.Max); c.old == nil {
		c.want = c.auto.Min
	}
	if c.auto.PerReplica > 0 || c.inflight > 0 {
		return nil
	}
	if c.old != nil {
		if c.old.Autoscale != nil && c.old.Autoscale.PerReplica == 0 && c.old.MaxInflight == 0 {
			return nil // 原来就靠容量档案，不拦着改别的
		}
		w := &World{}
		if err := loadDeployments(ctx, s.db, w, in.Name); err != nil {
			return err
		}
		rows, err := s.profiles(ctx)
		if err != nil {
			return err
		}
		if len(w.Deployments) > 0 && safeInflight(w, w.Deployments[0], rows) > 0 {
			return nil
		}
	}
	return invalid("不知道每个副本适合同时处理几个请求，没法自动扩缩。请填 autoscale.perReplica，可以参考推荐配置里的估算并发；或者先压测一次")
}

func scaledByPlatform(name string) error {
	return conflict("部署 %s 打开了自动扩缩，副本数由平台调整。要改就改上下限，或先关掉自动扩缩", name)
}

// safeInflight 是容量档案里的安全并发，没有时是 0。
func safeInflight(w *World, d *Deployment, rows []profileRow) float64 {
	h := measure(w, d, w.byDeployment()[d.Name], rows, 0, nil)
	if h.profile == nil {
		return 0
	}
	return math.Floor(h.profile.Doc.Capacity.Concurrency)
}

// ---------- 看现在的情况 ----------

// loadDemand 填上自动扩缩要看的：正在排队的请求、每个副本能处理几个，以及哪些部署现在不要动。
func (s *Server) loadDemand(ctx context.Context, q store.Querier, w *World) error {
	if !slices.ContainsFunc(w.Deployments, func(d *Deployment) bool { return d.Autoscale != nil }) {
		return nil
	}
	svcs, err := store.Many[service](ctx, q, `SELECT * FROM services`)
	if err != nil {
		return err
	}
	w.Queued = queuedByDeployment(svcs, s.gateways.limits.queued())
	_, w.Away = s.gateways.fleet()
	w.Held = map[string]string{}
	for name := range s.bench.deployments() {
		w.Held[name] = "压测"
	}
	for name := range s.tune.deployments() {
		w.Held[name] = "调优"
	}
	var rows []profileRow
	for _, d := range w.Deployments {
		switch a := d.Autoscale; {
		case a == nil:
		case a.PerReplica > 0:
			d.per, d.perFrom = float64(a.PerReplica), "perReplica"
		case d.MaxInflight > 0:
			d.per, d.perFrom = float64(d.MaxInflight), "maxInflight"
		default:
			if rows == nil {
				if rows, err = s.profiles(ctx); err != nil {
					return err
				}
			}
			d.per, d.perFrom = safeInflight(w, d, rows), "profile"
		}
	}
	return nil
}

// queued 是每个服务在全部网关上一共排着几个请求。
func (b *limitBook) queued() map[string]int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]int64{}
	for _, g := range b.gateways {
		if g.conn == nil {
			continue
		}
		for s, x := range g.counts {
			if name, ok := strings.CutPrefix(s, "queue/"); ok && x.Inflight > 0 {
				out[name] += x.Inflight
			}
		}
	}
	return out
}

// queuedByDeployment 把排队的请求按分流权重算给各个部署。发给外部来源的不排队，不参与分。
func queuedByDeployment(svcs []service, queued map[string]int64) map[string]float64 {
	out := map[string]float64{}
	for _, v := range svcs {
		n := queued[v.Name]
		if n == 0 {
			continue
		}
		total := 0
		for _, t := range v.Spec.Targets {
			if t.External == "" {
				total += t.Weight
			}
		}
		for _, t := range v.Spec.Targets {
			if t.External == "" && t.Weight > 0 {
				out[t.Deployment] += float64(n) * float64(t.Weight) / float64(total)
			}
		}
	}
	return out
}

// deployments 列出正在压测的部署，包括还在准备的。
func (b *benchManager) deployments() map[string]bool {
	out := map[string]bool{}
	b.each(func(r *benchRun) bool {
		for _, d := range r.deployments {
			out[d] = true
		}
		return false
	})
	return out
}

func (m *tuneManager) deployments() map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]bool{}
	for _, r := range m.runs {
		out[r.of] = true
	}
	return out
}

// ---------- 决定加减 ----------

// scheduled 是时间表现在要求的最少个数，和下一次什么时候变成几个。同时到的几条取最大的。
func scheduled(a *api.Autoscale, now time.Time) (least int, why string, next time.Time, then int) {
	least = a.Min
	var last time.Time
	for _, x := range a.Schedules {
		c, err := cron.Parse(x.Cron)
		if err != nil {
			continue // 保存时检查过
		}
		if at := c.Prev(now); at.After(last) || at.Equal(last) && !at.IsZero() && x.Min > least {
			last, least, why = at, x.Min, x.Cron
		}
		if at := c.Next(now); next.IsZero() || at.Before(next) || at.Equal(next) && x.Min > then {
			next, then = at, x.Min
		}
	}
	return max(least, a.Min), why, next, then
}

// autoscale 给打开了自动扩缩的部署加减副本。放在最后：等着的副本先放，剩下的才归它。
func (p *Planner) autoscale() {
	if p.Scaler == nil {
		return
	}
	s := p.Scaler
	s.mu.Lock()
	defer s.mu.Unlock()
	on := map[string]bool{}
	for _, d := range p.W.Deployments {
		if d.Autoscale == nil || d.Deleting {
			continue
		}
		on[d.Name] = true
		b := s.loads[d.Name]
		if b == nil {
			b = &loadBook{slot: s.minute / scaleSlots}
			s.loads[d.Name] = b
		}
		b.status = p.scale(d, b, s.minute)
	}
	for name := range s.loads {
		if !on[name] {
			delete(s.loads, name)
		}
	}
}

func (p *Planner) scale(d *Deployment, b *loadBook, minute time.Duration) *api.Autoscaling {
	w, a := p.W, d.Autoscale
	least, why, next, then := scheduled(a, w.Now.In(wire.Zone(w.Settings.TimeZone)))
	per := d.per * scaleTarget(a)
	out := &api.Autoscaling{Min: least, Needed: least, PerReplica: per, Basis: d.perFrom}
	if !next.IsZero() {
		out.NextAt, out.NextMin = &next, max(then, a.Min)
	}
	if what := w.Held[d.Name]; what != "" { // 压测的请求不算负载
		b.forget()
		out.Paused = "正在" + what + "，结束以后再调整"
		return out
	}
	inflight, rev, active := 0, d.Revision, 0
	for _, r := range w.Replicas {
		if r.Deployment != d.Name || r.gone {
			continue
		}
		inflight += w.Inflight[r.ID] // 正在排空的也算：它们处理的也是这个部署的请求
		if !r.active() || r.Replaces != "" && p.replaced(r) {
			continue
		}
		if r.Revision != d.Revision {
			if d.Blocked == "" {
				out.Paused = "正在更新，更新完再调整"
			}
			rev = r.Revision
		} else if d.Blocked != "" && r.State != api.ReplicaRunning {
			continue // 起不来的新副本不算
		}
		active++
	}
	b.observe(w.Now, float64(inflight), w.Queued[d.Name], w.Gateways == 0 || w.Away > 0)
	running, queued, _, known := b.minute(w.Now, 0)
	out.Inflight, out.Queued = running, queued
	need := func(load float64) int {
		if per <= 0 {
			return least
		}
		return min(max(int(math.Ceil(load/per-1e-9)), least), a.Max)
	}
	if known {
		out.Needed = need(running + queued)
	}
	if out.Paused != "" {
		return out
	}
	sure := false // 看得到全部请求，才敢减
	switch {
	case per <= 0:
		out.Note = "不知道每个副本适合同时处理几个请求，只按时间表调整。请填一个数，或者压测一次"
	case w.Gateways == 0:
		out.Note = "没有网关连着，看不到有多少请求"
	case w.Away > 0:
		out.Note = fmt.Sprintf("有 %d 个网关和控制面断开，看不到它们手上的请求，所以只加不减。网关不再用了，请在系统设置里移除它", w.Away)
	case !known:
		out.Note = "正在统计请求数，满 1 分钟以后开始调整"
	default:
		sure = true
	}

	goal := max(d.Want, out.Needed)
	made, wait := p.grow(d, rev, goal+d.Warm-active)
	if got := min(goal, active+made); got > d.Want {
		text := fmt.Sprintf("%s，每个副本 %s 个", loadText("", running, queued), amountText(per))
		if out.Needed == least && why != "" {
			text = fmt.Sprintf("按时间表 %s，最少 %d 个", why, least)
		}
		p.event(api.LevelInfo, depObj(d.Name), "AutoScaled", "%s，由 %d 个加到 %d 个", text, d.Want, got)
		d.Want, d.scaled, b.up = got, true, w.Now
	}
	switch {
	case d.Want < goal:
		out.Short = fmt.Sprintf("想加到 %d 个，现在放不下：%s", goal, wait)
	case wait != "":
		out.Short = "温备副本现在放不下：" + wait
	}
	if out.Short != "" && !b.short {
		p.event(api.LevelWarn, depObj(d.Name), "AutoScaleShort", "%s。腾出位置以后会自动加上", out.Short)
	}
	b.short = out.Short != ""
	if sure && w.Now.Sub(b.up) >= shrinkAfter*minute && w.Now.Sub(b.down) >= shrinkEvery*minute {
		if peak, ok := b.quiet(w.Now, func(load float64) bool { return need(load) < d.Want }); ok {
			p.event(api.LevelInfo, depObj(d.Name), "AutoScaled", "%s，每个副本 %s 个，由 %d 个减到 %d 个", loadText("最近 15 分钟最多", peak, 0), amountText(per), d.Want, d.Want-1)
			d.Want, d.scaled, b.down = d.Want-1, true, w.Now
		}
	}
	return out
}

// quiet 判断最近 15 分钟里是不是每一分钟都用不了这么多副本，并返回其中最大的负载。
func (b *loadBook) quiet(now time.Time, idle func(load float64) bool) (peak float64, ok bool) {
	for ago := range shrinkAfter {
		inflight, queued, blind, known := b.minute(now, ago)
		if !known || blind || !idle(inflight+queued) {
			return 0, false
		}
		peak = max(peak, inflight+queued)
	}
	return peak, true
}

func amountText(n float64) string {
	return strings.TrimSuffix(fmt.Sprintf("%.1f", n), ".0")
}

func loadText(prefix string, inflight, queued float64) string {
	out := prefix + "正在处理 " + amountText(inflight) + " 个"
	if queued >= 0.05 {
		out += "、排队 " + amountText(queued) + " 个"
	}
	return out
}

// replaced 判断 r 要替代的副本是不是还算着数。
func (p *Planner) replaced(r *Replica) bool {
	o := p.find(r.Replaces)
	return o != nil && o.active()
}

// grow 加最多 n 个副本，只加现在放得下的，不让它们排队等卡。没加够时说明差什么。
func (p *Planner) grow(d *Deployment, revision, n int) (made int, wait string) {
	for made < n {
		r := p.create(d, revision)
		req, err := p.W.request(d, r)
		if err != nil {
			r.gone = true
			return made, err.Error()
		}
		pl, why := Place(p.W, req)
		if pl == nil {
			r.gone = true
			return made, why
		}
		p.settle(r, pl)
		made++
	}
	return made, ""
}

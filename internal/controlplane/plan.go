// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/wire"
)

// 默认时限，见设计 02“故障处理”和 04“滚动更新”。
const (
	defaultLostAfter    = 14 * time.Second // 加上下发时间，15 秒内停止转发（U5）
	defaultMigrateAfter = 120 * time.Second
	defaultDrainTimeout = 30 * time.Minute
	// 排空开始后至少等这么久再看在途请求数，保证各网关已经收到新的副本列表。
	drainSettle = 3 * time.Second
)

// PlanEvent 是编排产生的事件。
type PlanEvent struct {
	Level                   api.Level
	Object, Reason, Message string
}

// Planner 对 World 做一次调和。同样的输入执行多少次，结果都一样。
type Planner struct {
	W         *World
	LostAfter time.Duration
	Since     time.Time     // 控制面从这时起能正常收到消息：刚启动、停住过、断过网都会重新算
	Grace     time.Duration // 从 Since 起还没有消息的节点，等这么久再判失联
	Events    []PlanEvent
	Scaler    *scaler // 为空时不自动加减
}

func (p *Planner) event(l api.Level, object, reason, format string, a ...any) {
	p.Events = append(p.Events, PlanEvent{l, object, reason, fmt.Sprintf(format, a...)})
}

func depObj(name string) string  { return "deployment/" + name }
func nodeObj(name string) string { return "node/" + name }

func (r *Replica) title() string { return fmt.Sprintf("副本 %d", r.Index) }

func (p *Planner) set(r *Replica, s api.ReplicaState, reason string) {
	if r.State != s || r.Reason != reason {
		r.State, r.Reason, r.dirty = s, reason, true
	}
}

// Run 执行一次调和。
func (p *Planner) Run() {
	if p.LostAfter == 0 {
		p.LostAfter = defaultLostAfter
	}
	p.nodes()
	p.observe()
	p.faults()
	p.reserve()
	for _, d := range p.W.Deployments {
		p.rollout(d)
	}
	p.evacuate()
	p.warm()
	p.drains()
	p.reserve() // 本轮又有副本开始退出
	p.place()
	p.autoscale()
	p.reap()
}

// silent 判断该不该算失联。控制面刚启动或刚恢复时，还没重连上的节点多等一会儿。
func (p *Planner) silent(n *Node) bool {
	if n.LastSeen == nil || n.LastSeen.Before(p.Since) {
		return p.W.Now.Sub(p.Since) > p.Grace
	}
	return p.W.Now.Sub(*n.LastSeen) > p.LostAfter
}

// nodes 判断节点失联。
func (p *Planner) nodes() {
	wait := defaultMigrateAfter
	if s := p.W.Settings.MigrateAfterSeconds; s > 0 {
		wait = time.Duration(s) * time.Second
	}
	for _, name := range catalog.SortedKeys(p.W.Nodes) {
		n := p.W.Nodes[name]
		fresh := n.LastSeen != nil && p.W.Now.Sub(*n.LastSeen) <= p.LostAfter
		switch {
		case n.State != api.NodeLost && p.silent(n):
			now := p.W.Now
			at := now.Add(wait)
			n.State, n.LostAt, n.MigrateAfter, n.dirty = api.NodeLost, &now, &at, true
			if !n.Maintenance {
				p.event(api.LevelSerious, nodeObj(name), "NodeLost", "节点失联，已停止向它转发请求；%s后如果仍未恢复，会把副本迁到其他节点", human(wait))
			}
		case fresh && n.State == api.NodeLost:
			n.State, n.LostAt, n.MigrateAfter, n.dirty = api.NodeOnline, nil, nil, true
			p.event(api.LevelGood, nodeObj(name), "NodeOnline", "节点已连接")
		}
	}
}

// observe 把节点代理上报的成员状态汇总成副本状态。
func (p *Planner) observe() {
	for _, r := range p.W.Replicas {
		if r.State == api.ReplicaWaiting || r.State == api.ReplicaFailed || len(r.Members) == 0 {
			continue
		}
		gone, lost := 0, false
		for _, m := range r.Members {
			n := p.W.Nodes[m.Node]
			if m.NodeState == wire.MemberGone || n == nil {
				gone++
			} else if n.State == api.NodeLost {
				lost = true
			}
		}
		if r.State == api.ReplicaStopping {
			if gone == len(r.Members) {
				r.gone = true
			}
			continue
		}
		if r.State == api.ReplicaDraining {
			if lost || gone > 0 {
				p.set(r, api.ReplicaStopping, r.Reason)
			}
			continue
		}
		if lost {
			if r.State != api.ReplicaLost {
				p.set(r, api.ReplicaLost, "节点失联")
			}
			continue
		}
		state, reason := p.memberSummary(r)
		if state == api.ReplicaFailed && p.restartGroup(r) {
			continue
		}
		if r.Restarts > 0 && state == api.ReplicaRunning && r.ReadyAt != nil && p.W.Now.Sub(*r.ReadyAt) > groupStable {
			r.Restarts, r.dirty = 0, true
		}
		if state == r.State && reason == r.Reason {
			continue
		}
		prev := r.State
		if state == api.ReplicaFailed {
			for _, m := range r.Members {
				if m.NodeState == wire.MemberFailed && m.Diagnosis != nil {
					r.Diagnosis = m.Diagnosis
				}
			}
		}
		p.set(r, state, reason)
		if state == prev {
			continue
		}
		switch state {
		case api.ReplicaRunning:
			// 引擎重新启动过才更新；失联后重连、卡死后恢复的还是原来的引擎。
			if r.ReadyAt == nil || prev == api.ReplicaStarting {
				now := p.W.Now
				r.ReadyAt = &now
			}
			r.Diagnosis = nil
			p.event(api.LevelGood, depObj(r.Deployment), "ReplicaReady", "%s 已就绪", r.title())
		case api.ReplicaFailed:
			title := reason
			if r.Diagnosis != nil {
				title = r.Diagnosis.Title
			}
			p.event(api.LevelCritical, depObj(r.Deployment), "ReplicaFailed", "%s 启动失败：%s。设备已释放，修改配置或点“重试”后会重新启动", r.title(), title)
		}
	}
}

func (p *Planner) memberSummary(r *Replica) (api.ReplicaState, string) {
	running := 0
	for _, m := range r.Members {
		if m.Generation != r.Generation {
			continue // 还是上一代的状态
		}
		switch m.NodeState {
		case wire.MemberFailed:
			return api.ReplicaFailed, m.Message
		case wire.MemberStalled:
			return api.ReplicaStalled, m.Message
		case wire.MemberRunning:
			running++
		}
	}
	if running == len(r.Members) {
		return api.ReplicaRunning, ""
	}
	return api.ReplicaStarting, ""
}

const (
	maxGroupRestarts = 3
	groupStable      = 10 * time.Minute // 就绪这么久之后，再失败就重新计数
)

// restartGroup 整组重启跨节点副本：任一成员失败，全部成员停下重来。返回假表示不该再试。
func (p *Planner) restartGroup(r *Replica) bool {
	if len(r.Members) < 2 || r.Restarts >= maxGroupRestarts {
		return false
	}
	var bad *Member
	for _, m := range r.Members {
		if m.Generation == r.Generation && m.NodeState == wire.MemberFailed {
			if bad == nil {
				bad = m
			}
			if m.NoRetry {
				return false
			}
		}
	}
	if bad == nil {
		return false
	}
	why := bad.Message
	if bad.Diagnosis != nil {
		why = bad.Diagnosis.Title
	}
	r.Restarts++
	r.Generation++
	r.ReadyAt = nil
	r.DistPort = p.distPort(r)
	r.dirty = true
	p.set(r, api.ReplicaStarting, fmt.Sprintf("成员 %d 失败，第 %d 次整组重启", bad.Rank, r.Restarts))
	p.event(api.LevelSerious, depObj(r.Deployment), "GroupRestart", "%s 的成员 %d（%s）失败：%s。全部 %d 个成员一起重启，第 %d 次，最多 %d 次", r.title(), bad.Rank, bad.Node, why, len(r.Members), r.Restarts, maxGroupRestarts)
	return true
}

// distRange 是一个节点的分布式端口区间：节点的设置优先，其次是资源池，最后是全局。
func distRange(global *api.EnvSettings, n *Node) (from, to int) {
	s := global.DistPorts
	if n != nil {
		s = cmp.Or(n.Settings.DistPorts, n.PoolSettings.DistPorts, s)
	}
	from, to, err := wire.ParsePorts(s, wire.DefaultDistPorts)
	if err != nil {
		from, to, _ = wire.ParsePorts("", wire.DefaultDistPorts)
	}
	return from, to
}

// distPort 给跨节点副本选一段所有成员节点上都没人用的分布式端口，从上次用过的后面开始找。
// 控制面看不到别的程序占用的端口；撞上时节点会报失败，整组重启后自然换到下一段。
func (p *Planner) distPort(r *Replica) int {
	from, to := 0, 1<<16
	for _, m := range r.Members {
		a, b := distRange(&p.W.Settings.Env, p.W.Nodes[m.Node])
		from, to = max(from, a), min(to, b)
	}
	used := map[int]bool{}
	for _, x := range p.W.Replicas {
		if x.gone || x == r {
			continue
		}
		for _, m := range x.Members {
			if !r.on(m.Node) {
				continue
			}
			for _, port := range []int{m.DistPort, x.DistPort} {
				if port >= from {
					used[(port-from)/wire.DistSpan] = true
				}
			}
		}
	}
	n := (to - from + 1) / wire.DistSpan
	if n <= 0 {
		return from
	}
	start := 0
	if r.DistPort >= from {
		start = (r.DistPort-from)/wire.DistSpan + 1
	}
	for i := range n {
		if k := (start + i) % n; !used[k] {
			return from + k*wire.DistSpan
		}
	}
	return from + start%n*wire.DistSpan
}

// mayStart 判断成员能不能启动引擎。单成员总是可以；跨节点副本要等全部成员准备好，0 号先起。
func mayStart(r *Replica, m *Member) bool {
	if len(r.Members) == 1 {
		return true
	}
	started := func(x *Member) bool {
		return x.NodeState == wire.MemberRunning || x.NodeState == wire.MemberStalled || (x.NodeState == wire.MemberStarting && x.ContainerID != "")
	}
	var leader *Member
	for _, x := range r.Members {
		if x.Generation != r.Generation {
			return false
		}
		// 已经得到启动命令、正在创建容器的成员处在“创建容器”阶段。
		if x.NodeState != wire.MemberPrepared && !started(x) && (x.NodeState != wire.MemberStarting || x.Phase != string(api.PhaseCreate)) {
			return false
		}
		if x.Rank == 0 {
			leader = x
		}
	}
	return m.Rank == 0 || (leader != nil && started(leader))
}

const defaultReservation = 30 * time.Minute

// waitingList 按排队次序列出等待中的副本：优先级高的在前，其次等得久的。
func (p *Planner) waitingList() []*Replica {
	var out []*Replica
	prio := map[string]int{}
	for _, d := range p.W.Deployments {
		prio[d.Name] = d.Priority
	}
	for _, r := range p.W.Replicas {
		if r.State == api.ReplicaWaiting && !r.gone {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b *Replica) int {
		if x := prio[b.Deployment] - prio[a.Deployment]; x != 0 {
			return x
		}
		return a.CreatedAt.Compare(b.CreatedAt)
	})
	return out
}

// reserve 替放不下的副本预留卡，避免腾出来的卡被后来的小副本一直占走。
// 两种情况：正在释放的卡加上空闲的卡已经够它用；或者它的优先级更高，这时只挡优先级更低的。
// 预留有时限：连续预留一段时间后放开同样长的时间，不会一直压着别人。
func (p *Planner) reserve() {
	w := p.W
	w.reserved = map[string]reservation{}
	limit := defaultReservation
	if m := w.Settings.ReservationMinutes; m > 0 {
		limit = time.Duration(m) * time.Minute
	}
	list := p.waitingList()
	if len(list) == 0 {
		return
	}
	waits := map[string]bool{}
	for _, r := range list {
		waits[r.Deployment] = true
	}
	// 滚动更新腾出来的卡归它自己用，不算给别人。
	leaving := func(r *Replica) bool {
		return (r.State == api.ReplicaDraining || r.State == api.ReplicaStopping) && !waits[r.Deployment]
	}
	real, soon := w.usage(nil), w.usage(leaving)
	empty := w.usage(func(*Replica) bool { return true })
	for _, r := range list {
		d := w.deployment(r.Deployment)
		if d == nil || d.Revisions[r.Revision] == nil || w.Now.Sub(r.CreatedAt)%(2*limit) >= limit {
			continue
		}
		req, err := w.request(d, r)
		if err != nil || req.Budget > 0 {
			continue
		}
		if pl, _ := place(w, req, real, nil); pl != nil {
			continue // 本轮就能放下
		}
		strict := false
		pl, _ := place(w, req, soon, real)
		if pl == nil && d.Priority > 0 {
			strict = true
			pl, _ = place(w, req, empty, real)
		}
		if pl == nil {
			continue
		}
		v := reservation{replica: r.ID, title: fmt.Sprintf("部署 %s 的%s", r.Deployment, r.title()), priority: d.Priority, since: r.CreatedAt, strict: strict}
		for _, m := range pl.Members {
			for _, x := range m.Devices {
				if _, ok := w.reserved[x.UUID]; !ok {
					w.reserved[x.UUID] = v
				}
			}
		}
	}
}

// faults 处理设备故障和卡死：旧副本停掉，由副本数的调和补上新的，新副本避开出问题的卡。
func (p *Planner) faults() {
	broken := map[string]*Device{}
	for _, n := range p.W.Nodes {
		if n.State != api.NodeOnline {
			continue
		}
		for _, d := range n.Devices {
			if d.Broken() {
				broken[d.UUID] = d
			}
		}
	}
	for _, r := range slices.Clone(p.W.Replicas) {
		if r.gone || !r.holdsDevices() || r.State == api.ReplicaStopping || r.State == api.ReplicaFailed {
			continue
		}
		var bad *Device
		var devs []string
		for _, m := range r.Members {
			devs = append(devs, m.Devices...)
			for _, u := range m.Devices {
				if d := broken[u]; d != nil {
					bad = d
				}
			}
		}
		switch {
		case bad != nil:
			why := bad.HealthReason
			if bad.Missing {
				why = "已检测不到"
			}
			p.event(api.LevelCritical, depObj(r.Deployment), "DeviceFault", "%s 所在的加速卡 %d（%s）故障：%s。副本正在换卡重启", r.title(), bad.Index, bad.Node, why)
			p.replaceElsewhere(r, devs, "设备故障")
		case r.State == api.ReplicaStalled:
			p.event(api.LevelCritical, depObj(r.Deployment), "ReplicaStalled", "%s 卡死：%s。已停止转发，正在重新启动", r.title(), r.Reason)
			p.replaceElsewhere(r, devs, "副本卡死")
		}
	}
}

// replaceElsewhere 停掉副本，并立即补一个编号相同、避开这些卡的新副本。
func (p *Planner) replaceElsewhere(r *Replica, avoid []string, reason string) {
	counted := r.active()
	p.set(r, api.ReplicaStopping, reason)
	d := p.W.deployment(r.Deployment)
	if !counted || d == nil || d.Deleting || p.replacement(r) != nil {
		return
	}
	n := p.create(d, r.Revision)
	n.Index, n.AvoidDevices = r.Index, avoid
}

func (p *Planner) create(d *Deployment, revision int) *Replica {
	used := map[int]bool{}
	for _, r := range p.W.Replicas {
		if r.Deployment == d.Name && !r.gone {
			used[r.Index] = true
		}
	}
	idx := 1
	for used[idx] {
		idx++
	}
	r := &Replica{ID: wire.ReplicaID(), Deployment: d.Name, Index: idx, Revision: revision, State: api.ReplicaWaiting, Generation: 1, CreatedAt: p.W.Now, isNew: true}
	p.W.Replicas = append(p.W.Replicas, r)
	return r
}

// replacement 返回正在替代 r 的副本。
func (p *Planner) replacement(r *Replica) *Replica {
	for _, x := range p.W.Replicas {
		if x.Replaces == r.ID && x.active() {
			return x
		}
	}
	return nil
}

// drain 让副本退出服务：正在服务的先排空，其余的直接停。
func (p *Planner) drain(r *Replica, reason string) {
	if r.State != api.ReplicaRunning {
		if r.State == api.ReplicaWaiting || (r.State == api.ReplicaFailed && !r.holdsDevices()) {
			r.gone = true
			return
		}
		p.set(r, api.ReplicaStopping, reason)
		return
	}
	limit := defaultDrainTimeout
	if d := p.W.deployment(r.Deployment); d != nil {
		if rev := d.Revisions[r.Revision]; rev != nil {
			if t, err := time.ParseDuration(rev.Spec.DrainTimeout); err == nil {
				limit = t
			}
		}
	}
	now := p.W.Now
	end := now.Add(limit)
	r.DrainStarted, r.DrainDeadline = &now, &end
	p.set(r, api.ReplicaDraining, reason)
}

// rollout 让副本数和修订符合期望。
func (p *Planner) rollout(d *Deployment) {
	var cur, old []*Replica
	left := 0
	for _, r := range p.W.Replicas {
		if r.Deployment != d.Name || r.gone {
			continue
		}
		left++
		if !r.active() {
			continue
		}
		if d.Deleting {
			p.set(r, api.ReplicaStopping, "部署已删除")
			if len(r.Members) == 0 {
				r.gone = true
			}
			continue
		}
		if d.Stopped {
			p.drain(r, "部署已停止")
			continue
		}
		// 替代副本和被替代的副本只算一个。
		if o := p.find(r.Replaces); o != nil && o.active() {
			continue
		}
		if r.Revision == d.Revision {
			cur = append(cur, r)
		} else {
			old = append(old, r)
		}
	}
	want := d.target()
	if d.Deleting {
		if left == 0 {
			d.gone = true
		}
		return
	}
	if d.Stopped {
		return
	}
	oldServing := 0
	for _, r := range old {
		if r.State == api.ReplicaRunning || r.State == api.ReplicaLost {
			oldServing++
		}
	}
	// 打开了自动扩缩时，更新停住了也按旧修订照常加减，加出来还没就绪的旧副本要留着。
	stuck, extra := false, []*Replica(nil)
	if d.Autoscale != nil {
		d.Blocked = p.stuck(d, cur, old)
		stuck = d.Blocked != ""
	}
	// 旧修订里没在服务的副本没有保留价值，直接停。
	old = slices.DeleteFunc(old, func(r *Replica) bool {
		if r.State == api.ReplicaRunning || r.State == api.ReplicaLost {
			return false
		}
		if stuck && (r.State == api.ReplicaWaiting || r.State == api.ReplicaStarting) {
			extra = append(extra, r)
			return true
		}
		p.drain(r, "更新到新修订")
		return true
	})
	ready, pending := 0, 0
	for _, r := range cur {
		switch r.State {
		case api.ReplicaRunning:
			ready++
		case api.ReplicaWaiting, api.ReplicaStarting:
			pending++
		}
	}
	// 缩容，或修订切换过程中多出来的。
	for len(cur) > want {
		v := p.victim(d, cur)
		p.drain(v, "副本数减少")
		cur = slices.DeleteFunc(cur, func(r *Replica) bool { return r == v })
	}
	if len(old) == 0 {
		if d.Autoscale != nil { // 超出下限的，只在放得下时才加，见 autoscale.go
			want = min(want, d.Autoscale.Min+d.Warm)
		}
		for len(cur) < want {
			cur = append(cur, p.create(d, d.Revision))
		}
		return
	}
	if stuck {
		for rest := slices.Concat(extra, old); len(rest) > 0 && ready+len(rest) > want; {
			v := p.victim(d, rest)
			p.drain(v, "副本数减少")
			rest = slices.DeleteFunc(rest, func(r *Replica) bool { return r == v })
		}
		return
	}
	// 滚动更新：先起后停，一次一个。
	switch {
	case ready+len(old) > want:
		v := p.victim(d, old)
		p.drain(v, "更新到新修订")
		if ready >= want && len(old) == 1 {
			p.event(api.LevelGood, depObj(d.Name), "RolloutDone", "已更新到修订 %d", d.Revision)
		}
	case pending > 0 || len(cur) > ready:
		why, stop := p.hold(d, cur, old, oldServing+ready)
		if d.Blocked = why; stop != nil {
			p.event(api.LevelWarn, depObj(d.Name), "StopFirst", "资源不够多起一个副本，改为先停后起，期间会暂时少一个副本")
			p.drain(stop, "更新到新修订")
		}
	case len(cur) < want:
		p.create(d, d.Revision)
	}
}

// stuck 判断更新是不是停住了：假设没在服务的旧副本都让开，还是停着。
func (p *Planner) stuck(d *Deployment, cur, old []*Replica) string {
	serving := 0
	var keep, aside []*Replica
	for _, r := range old {
		if r.State == api.ReplicaRunning || r.State == api.ReplicaLost {
			keep = append(keep, r)
		} else {
			aside = append(aside, r)
		}
	}
	for _, r := range cur {
		if r.State == api.ReplicaRunning {
			serving++
		}
	}
	if len(keep) == 0 || serving == len(cur) {
		return ""
	}
	states := make([]api.ReplicaState, len(aside))
	for i, r := range aside {
		states[i], r.State = r.State, api.ReplicaWaiting
	}
	why, _ := p.hold(d, cur, keep, len(keep)+serving)
	for i, r := range aside {
		r.State = states[i]
	}
	return why
}

// hold 看更新能不能往下走。资源不够多起一个副本时，改成先停一个再起一个：stop 是该停的旧副本；停不了时 why 说明原因。
func (p *Planner) hold(d *Deployment, cur, old []*Replica, serving int) (why string, stop *Replica) {
	var waiting *Replica
	for _, r := range cur {
		if r.State == api.ReplicaWaiting {
			waiting = r
		}
		if r.State == api.ReplicaFailed {
			return "新修订的副本启动失败，更新已停下，旧副本继续服务", nil
		}
	}
	if waiting == nil {
		return "", nil
	}
	req, err := p.W.request(d, waiting)
	if err != nil {
		return "", nil
	}
	if pl, _ := Place(p.W, req); pl != nil {
		return "", nil // 放得下，等本轮的 place
	}
	for _, r := range p.W.Replicas {
		if r.Deployment == d.Name && !r.gone && (r.State == api.ReplicaDraining || r.State == api.ReplicaStopping) {
			return "", nil // 已经在腾位置
		}
	}
	// 停掉一个旧副本真的能腾出位置才停。
	v := p.victim(d, old)
	saved := v.State
	v.State = api.ReplicaWaiting
	pl, _ := Place(p.W, req)
	v.State = saved
	if pl == nil {
		return "资源不够启动新修订的副本，停掉一个旧副本也腾不出位置；旧副本继续服务", nil
	}
	if serving <= 1 && !d.AllowDowntime {
		return "只剩 1 个副本在服务，而资源不够先启动新的。继续更新会中断服务，需要确认", nil
	}
	return "", v
}

func (p *Planner) find(id string) *Replica {
	for _, r := range p.W.Replicas {
		if r.ID == id && !r.gone {
			return r
		}
	}
	return nil
}

// victim 选出最该停的副本：没在服务的优先，其次编号大的。自动扩缩时先停正在处理的请求最少的。
func (p *Planner) victim(d *Deployment, rs []*Replica) *Replica {
	load := map[string]int{}
	if d.Autoscale != nil {
		load = p.W.Inflight
	}
	rank := func(r *Replica) int {
		switch r.State {
		case api.ReplicaFailed:
			return 0
		case api.ReplicaWaiting:
			return 1
		case api.ReplicaLost:
			return 2
		case api.ReplicaStarting:
			return 3
		}
		if r.Standby {
			return 4
		}
		return 5
	}
	return slices.MinFunc(rs, func(a, b *Replica) int {
		return cmp.Or(rank(a)-rank(b), load[a.ID]-load[b.ID], b.Index-a.Index)
	})
}

// evacuate 处理需要整体搬走的副本：节点失联太久，或节点在排空。两者都先在别处就绪，再停这里的。
func (p *Planner) evacuate() {
	for _, r := range slices.Clone(p.W.Replicas) {
		if !r.active() {
			continue
		}
		if r.Replaces != "" {
			p.finishReplacement(r)
			continue
		}
		d := p.W.deployment(r.Deployment)
		if d == nil || d.Deleting || len(r.Members) == 0 || p.replacement(r) != nil {
			continue
		}
		var why string
		for _, m := range r.Members {
			n := p.W.Nodes[m.Node]
			if n == nil {
				why = "节点已移除"
			} else if n.State == api.NodeLost && !n.Maintenance && n.MigrateAfter != nil && !p.W.Now.Before(*n.MigrateAfter) {
				why = "节点失联"
			} else if n.Draining && n.State == api.NodeOnline {
				why = "节点排空"
			}
		}
		if why == "" {
			continue
		}
		if r.State == api.ReplicaFailed || r.State == api.ReplicaWaiting {
			if why == "节点排空" && r.State == api.ReplicaFailed {
				p.set(r, api.ReplicaWaiting, "")
				r.Members, r.replaceMembers = nil, true
				r.Generation++
			}
			continue
		}
		// 滚动更新中的旧修订副本由 rollout 处理，这里只搬当前修订；没有更新在进行时两者相同。
		rev := d.Revisions[r.Revision]
		if rev == nil {
			continue
		}
		req, err := NewRequest(rev)
		if err != nil {
			continue
		}
		// 跨节点副本少了一个成员就不能服务，剩下的成员只是占着卡：直接停掉整组，换地方重来。
		if len(r.Members) > 1 && r.State == api.ReplicaLost {
			p.event(api.LevelWarn, depObj(d.Name), "ReplicaMigrating", "%s 因%s整组换位置", r.title(), why)
			p.replaceElsewhere(r, nil, why)
			continue
		}
		req.Priority, req.Since, req.Replaces = d.Priority, r.CreatedAt, r.ID
		if pl, wait := Place(p.W, req); pl == nil {
			if why == "节点失联" {
				p.set(r, api.ReplicaLost, "节点失联，等待迁移："+wait)
			} else {
				p.set(r, r.State, "等待迁走："+wait)
			}
			continue
		}
		n := p.create(d, r.Revision)
		n.Index, n.Replaces = r.Index, r.ID
		p.event(api.LevelWarn, depObj(d.Name), "ReplicaMigrating", "%s 因%s正在迁到其他节点", r.title(), why)
	}
}

// finishReplacement 在替代副本和原副本之间做取舍。
func (p *Planner) finishReplacement(n *Replica) {
	old := p.find(n.Replaces)
	if old == nil {
		n.Replaces, n.dirty = "", true
		return
	}
	if !old.active() {
		return
	}
	if n.State == api.ReplicaRunning {
		p.event(api.LevelGood, depObj(n.Deployment), "ReplicaMigrated", "%s 已在新节点就绪，停掉原来的副本", n.title())
		if old.State == api.ReplicaLost {
			p.set(old, api.ReplicaStopping, "已迁到其他节点")
		} else {
			p.drain(old, "已迁到其他节点")
		}
		return
	}
	// 失联的节点先恢复了：取消替代，保留原副本。
	recovered := old.State == api.ReplicaRunning
	for _, m := range old.Members {
		if nd := p.W.Nodes[m.Node]; nd == nil || nd.Draining || nd.State == api.NodeLost {
			recovered = false
		}
	}
	if recovered {
		p.event(api.LevelGood, depObj(n.Deployment), "MigrationCancelled", "%s 所在的节点已恢复，取消迁移", old.title())
		p.drain(n, "原节点已恢复")
	}
}

// warm 决定哪些副本接请求、哪些温备：接请求的不够 Want 个时，温备立即顶上。
func (p *Planner) warm() {
	byDep := p.W.byDeployment()
	for _, d := range p.W.Deployments {
		var serving, standby []*Replica
		for _, r := range byDep[d.Name] {
			switch {
			case !r.active() || r.State != api.ReplicaRunning:
				if r.Standby {
					r.Standby, r.dirty = false, true
				}
			case r.Standby:
				standby = append(standby, r)
			default:
				serving = append(serving, r)
			}
		}
		older := func(a, b *Replica) int { // 当前修订优先，其次先就绪的
			if x, y := a.Revision == d.Revision, b.Revision == d.Revision; x != y {
				if x {
					return -1
				}
				return 1
			}
			return deref(a.ReadyAt).Compare(deref(b.ReadyAt))
		}
		slices.SortStableFunc(standby, older)
		slices.SortStableFunc(serving, older)
		for len(standby) > 0 && (len(serving) < d.Want || d.Warm == 0) {
			r := standby[0]
			standby, serving = standby[1:], append(serving, r)
			r.Standby, r.dirty = false, true
			p.event(api.LevelInfo, depObj(d.Name), "StandbyPromoted", "温备的%s开始接请求", r.title())
		}
		for d.Warm > 0 && len(serving) > d.Want {
			r := serving[len(serving)-1]
			serving = serving[:len(serving)-1]
			r.Standby, r.dirty = true, true
		}
	}
}

// drains 结束排空。
func (p *Planner) drains() {
	for _, r := range p.W.Replicas {
		if r.State != api.ReplicaDraining || r.gone {
			continue
		}
		timeout := r.DrainDeadline != nil && !p.W.Now.Before(*r.DrainDeadline)
		settled := r.DrainStarted != nil && p.W.Now.Sub(*r.DrainStarted) >= drainSettle
		if timeout {
			if n := p.W.Inflight[r.ID]; n > 0 {
				p.event(api.LevelWarn, depObj(r.Deployment), "DrainTimeout", "%s 排空超时，仍有 %d 个进行中的请求被中断", r.title(), n)
			}
		}
		if timeout || (settled && p.W.Gateways > 0 && p.W.Inflight[r.ID] == 0) || (settled && p.W.Gateways == 0 && p.W.Now.Sub(*r.DrainStarted) > time.Minute) {
			p.set(r, api.ReplicaStopping, r.Reason)
		}
	}
}

// place 给等待中的副本找位置。
func (p *Planner) place() {
	for _, r := range p.waitingList() {
		d := p.W.deployment(r.Deployment)
		if d == nil || d.Revisions[r.Revision] == nil {
			continue
		}
		req, err := p.W.request(d, r)
		if err != nil {
			p.set(r, api.ReplicaWaiting, err.Error())
			continue
		}
		pl, wait := Place(p.W, req)
		if pl == nil {
			n := 0
			for _, v := range p.W.reserved {
				if v.replica == r.ID {
					n++
				}
			}
			if n > 0 {
				wait += fmt.Sprintf("；已为它预留 %d 张卡，等其中正在使用的腾空", n)
			}
			if r.Reason != wait {
				p.event(api.LevelWarn, depObj(r.Deployment), "WaitingForResources", "%s 等待资源：%s", r.title(), wait)
			}
			p.set(r, api.ReplicaWaiting, wait)
			continue
		}
		p.settle(r, pl)
	}
}

// settle 把副本放到选好的位置。
func (p *Planner) settle(r *Replica, pl *Placement) {
	var where []string
	r.Members, r.replaceMembers, r.PlaceReasons, r.Restarts = nil, true, pl.Reasons, 0
	for i, x := range pl.Members {
		m := &Member{ReplicaID: r.ID, Rank: i, Node: x.Node}
		var idx []int
		for _, dev := range x.Devices {
			m.Devices = append(m.Devices, dev.UUID)
			idx = append(idx, dev.Index)
		}
		r.Members = append(r.Members, m)
		where = append(where, fmt.Sprintf("%s，加速卡 %v", x.Node, idx))
	}
	if len(r.Members) > 1 {
		r.DistPort = p.distPort(r)
	}
	p.set(r, api.ReplicaStarting, "")
	p.event(api.LevelInfo, depObj(r.Deployment), "Scheduled", "%s 放到 %s", r.title(), strings.Join(where, "；"))
}

// reap 清理已经没有容器的副本。
func (p *Planner) reap() {
	for _, r := range p.W.Replicas {
		if r.State == api.ReplicaStopping && len(r.Members) == 0 {
			r.gone = true
		}
	}
}

func human(d time.Duration) string {
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		return fmt.Sprintf("%d 小时", d/time.Hour)
	case d >= time.Minute && d%time.Minute == 0:
		return fmt.Sprintf("%d 分钟", d/time.Minute)
	}
	return fmt.Sprintf("%d 秒", d/time.Second)
}

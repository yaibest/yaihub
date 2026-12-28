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

// Request 是一个副本的放置要求。
type Request struct {
	Deployment string
	ModelID    string
	Devices    int
	Vendors    []string
	Model      string // 指定的设备型号，子串匹配，不区分大小写
	CUDA       string
	Compute    []string
	Selector   map[string]string
	Avoid      []string // 尽量避开的设备，例如刚卡死过的那几张

	// 跨节点：每个成员至少放下一个完整的张量并行组（TP 张卡），最多拆成 Groups 个成员。
	TP, Groups  int
	MultiNode   bool // 引擎版本声明了 multi_node
	Nodes       int  // 固定拆到几台机器；0 表示一台放不下才拆
	SpreadLabel string
	GroupLabel  string

	Project  *Project // 所在的项目，决定配额和能用的资源池
	Replaces string   // 要替代的副本，它占的卡不算进配额

	Budget int64 // 显存预算；大于 0 表示共享一张卡

	// 排队次序，用来判断别人的预留对它有没有效。
	Replica  string
	Priority int
	Since    time.Time
}

// NewRequest 从修订得到放置要求。
func NewRequest(rev *Revision) (Request, error) {
	l, err := catalog.ResolveLayout(rev.Spec.Resources)
	if err != nil {
		return Request{}, err
	}
	pl := rev.Spec.Placement
	r := Request{
		Deployment: rev.Deployment, Project: rev.Project, ModelID: rev.ModelID, Devices: l.Devices(), Vendors: rev.Engine.Devices,
		Model: rev.Spec.Resources.DeviceModel, Selector: pl.NodeSelector,
		TP: l.TP, Groups: l.PP * l.DP, MultiNode: rev.Engine.MultiNode != nil, Nodes: l.Nodes, SpreadLabel: pl.SpreadLabel, GroupLabel: pl.GroupLabel,
	}
	if b := rev.Spec.Resources.MemoryBudget; b != "" {
		if r.Budget, err = catalog.ParseSize(b); err != nil {
			return Request{}, err
		}
	}
	if q := rev.Engine.Requires; q != nil {
		r.CUDA, r.Compute = q.Cuda, q.ComputeCapabilities
	}
	return r, nil
}

// request 是某个副本的放置要求，带上它的排队次序。
func (w *World) request(d *Deployment, r *Replica) (Request, error) {
	req, err := NewRequest(d.Revisions[r.Revision])
	req.Avoid, req.Replica, req.Priority, req.Since, req.Replaces = r.AvoidDevices, r.ID, d.Priority, r.CreatedAt, r.Replaces
	return req, err
}

// Placement 是一次放置的结果；下标就是成员的 rank。
type Placement struct {
	Members []PlacedMember
	Reasons []string
}

// PlacedMember 是一个成员的位置。
type PlacedMember struct {
	Node    string
	Devices []*Device
}

type candidate struct {
	PlacedMember
	sameDomain, sameDep, usedOnNode, freeOnNode, topo, busy int
	cached, avoided, cross                                  bool
}

// reservation 是等待中的副本对一张卡的预留。
type reservation struct {
	replica, title string
	priority       int
	since          time.Time
	strict         bool // 只挡优先级更低的
}

func (v reservation) blocks(req Request) bool {
	if v.replica == req.Replica {
		return false
	}
	return v.priority > req.Priority || (!v.strict && v.priority == req.Priority && v.since.Before(req.Since))
}

// usage 是设备的占用情况。
type usage struct {
	whole   map[string]bool
	shared  map[string]int64           // 共享的卡上已有的显存预算之和
	sharers map[string]map[string]bool // 共享的卡上有哪些部署
}

func (u *usage) taken(d string) bool { return u.whole[d] || u.shared[d] > 0 }

// usage 汇总占用；skip 返回真的副本当作已经腾空。
func (w *World) usage(skip func(*Replica) bool) *usage {
	u := &usage{map[string]bool{}, map[string]int64{}, map[string]map[string]bool{}}
	for _, r := range w.Replicas {
		if r.gone || !r.holdsDevices() || (skip != nil && skip(r)) {
			continue
		}
		b := w.budget(r)
		for _, m := range r.Members {
			// 整组停止时，先退干净的成员先让出它的卡。
			if m.NodeState == wire.MemberGone && (r.State == api.ReplicaStopping || r.State == api.ReplicaFailed) {
				continue
			}
			for _, d := range m.Devices {
				if b == 0 {
					u.whole[d] = true
					continue
				}
				u.shared[d] += b
				if u.sharers[d] == nil {
					u.sharers[d] = map[string]bool{}
				}
				u.sharers[d][r.Deployment] = true
			}
		}
	}
	return u
}

// budget 返回副本的显存预算；整卡副本是 0。
func (w *World) budget(r *Replica) int64 {
	if !r.budgetKnown {
		r.budgetKnown = true
		if d := w.deployment(r.Deployment); d != nil && d.Revisions[r.Revision] != nil {
			if q, err := NewRequest(d.Revisions[r.Revision]); err == nil {
				r.budget = q.Budget
			}
		}
	}
	return r.budget
}

const defaultSharedPercent = 95

func (w *World) sharedLimit(d *Device) int64 {
	p := w.Settings.SharedMemoryPercent
	if p <= 0 {
		p = defaultSharedPercent
	}
	return d.Info.MemoryBytes * int64(p) / 100
}

// outsideFull 判断平台外占用是不是已经多到不能整卡分配：引擎默认会用掉几乎整张卡，剩下的不够就起不来。
func (w *World) outsideFull(d *Device) bool {
	return d.other > 0 && d.other > d.Info.MemoryBytes-w.sharedLimit(d)
}

// Place 选出最合适的节点和设备；放不下时返回缺什么。
func Place(w *World, req Request) (*Placement, string) { return place(w, req, w.usage(nil), nil) }

// place 按给定的占用情况放置。now 是真实的占用，用来在预留时优先选现在就空着的卡；平时为空。
func place(w *World, req Request, u, now *usage) (*Placement, string) {
	if full := quotaReject(w, req); full != "" {
		return placeInQuota(w, req, u, full)
	}
	domain := func(n *Node) string {
		if v := n.Labels[req.SpreadLabel]; req.SpreadLabel != "" && v != "" {
			return v
		}
		return "\x00" + n.Name // 没有标签的节点自成一个域
	}
	perNode, perDomain := map[string]int{}, map[string]int{}
	for _, r := range w.Replicas {
		if r.gone || r.Deployment != req.Deployment || !r.active() || r.State == api.ReplicaWaiting {
			continue
		}
		for _, m := range r.Members {
			perNode[m.Node]++
			if n := w.Nodes[m.Node]; n != nil {
				perDomain[domain(n)]++
			}
		}
	}
	type pool struct {
		node        *Node
		model       string
		free        []*Device
		total       int
		used, avail int // 整台节点上已占用、空闲的卡数
	}
	var pools []pool
	why := map[string]int{}
	held := map[string]int{}
	outside := 0 // 因为平台外占用而不能用的卡
	maxFree, maxTotal := 0, 0
	for _, name := range catalog.SortedKeys(w.Nodes) {
		n := w.Nodes[name]
		if reason := nodeReject(n, req); reason != "" {
			why[reason]++
			continue
		}
		groups, total := map[string][]*Device{}, map[string]int{}
		used, avail := 0, 0
		var devReason string
		for _, d := range n.Devices {
			taken := u.taken(d.UUID)
			if taken {
				used++
			}
			if r := deviceReject(d, req); r != "" {
				devReason = r
				continue
			}
			if d.measuring {
				devReason = "刚连上，还没有报告显存占用"
				continue
			}
			if req.Budget > w.sharedLimit(d) {
				devReason = "单张卡的显存小于显存预算"
				continue
			}
			total[d.Info.Model]++
			fits, room := !taken, !w.outsideFull(d)
			if req.Budget > 0 {
				sum := u.shared[d.UUID] + req.Budget
				fits = !u.whole[d.UUID] && sum <= w.sharedLimit(d)
				room = sum+d.other <= w.sharedLimit(d)
			}
			if fits && !room {
				fits = false
				outside++
			}
			if v, ok := w.reserved[d.UUID]; ok && now == nil && fits && v.blocks(req) {
				fits = false
				held[v.title]++
			}
			if fits {
				avail++
				groups[d.Info.Model] = append(groups[d.Info.Model], d)
			}
		}
		if len(total) == 0 && devReason != "" {
			why[devReason]++
		}
		for _, model := range catalog.SortedKeys(total) {
			maxFree, maxTotal = max(maxFree, len(groups[model])), max(maxTotal, total[model])
			pools = append(pools, pool{n, model, groups[model], total[model], used, avail})
		}
	}
	// 每个资源池里放 per 张卡的最好方案，按型号分组。
	fit := func(per int) map[string][]*candidate {
		out := map[string][]*candidate{}
		for _, p := range pools {
			if len(p.free) < per {
				continue
			}
			c := &candidate{sameDomain: perDomain[domain(p.node)], sameDep: perNode[p.node.Name], usedOnNode: p.used, freeOnNode: p.avail, cached: w.Cached[p.node.Name][req.ModelID]}
			if req.Budget > 0 {
				c.Devices, c.avoided = pickShared(p.free, req, u)
			} else {
				c.pick(p.node, p.free, per, req, now)
			}
			c.Node = p.node.Name
			out[p.model] = append(out[p.model], c)
		}
		return out
	}
	var best *candidate
	var single map[string][]*candidate
	if req.Nodes <= 1 {
		single = fit(req.Devices)
	}
	for _, model := range catalog.SortedKeys(single) {
		for _, c := range single[model] {
			if best == nil || better(c, best) {
				best = c
			}
		}
	}
	if best != nil {
		return &Placement{Members: []PlacedMember{best.PlacedMember}, Reasons: explain(best, req, u)}, ""
	}
	wait := waiting{req: req, free: maxFree, total: maxTotal, why: why, held: held, outside: outside, nodes: len(w.Nodes)}
	// 单台节点有足够的卡，只是现在不空：等它，不拆开，拆开会更慢。
	first, last := 2, req.Groups
	if req.Nodes > 1 {
		first, last = req.Nodes, req.Nodes
	} else if maxTotal >= req.Devices || req.Groups <= 1 || req.Nodes == 1 {
		return nil, wait.String()
	}
	if !req.MultiNode {
		return nil, wait.String()
	}
	for n := first; n <= last; n++ {
		if req.Nodes == 0 && req.Groups%n != 0 {
			continue
		}
		per := req.Devices / n
		capable := map[string]int{}
		for _, p := range pools {
			if p.total >= per {
				capable[p.model]++
			}
		}
		enough, all := false, 0
		for _, c := range capable {
			enough, all = enough || c >= n, all+c
		}
		if !enough {
			if all >= n && len(wait.mixed) == 0 {
				wait.mixed = catalog.SortedKeys(capable)
			}
			continue
		}
		set, where := pickGroup(w, fit(per), n, req)
		if set == nil {
			free := 0
			for _, cs := range fit(per) {
				free = max(free, len(cs))
			}
			wait.members, wait.per, wait.freeNodes = n, per, free
			return nil, wait.String()
		}
		why := fmt.Sprintf("单台节点放不下 %d 张卡，拆成 %d 个成员，每个 %d 张", req.Devices, n, per)
		if req.Nodes > 1 {
			why = fmt.Sprintf("按你指定的，拆到 %d 台节点，每台 %d 张", n, per)
		}
		out := &Placement{Reasons: []string{why}}
		if where != "" {
			out.Reasons = append(out.Reasons, fmt.Sprintf("全部成员在同一个 %s（%s）里", req.GroupLabel, where))
		} else if req.GroupLabel != "" {
			out.Reasons = append(out.Reasons, fmt.Sprintf("没有一个 %s 能放下全部成员，成员之间的通信会慢一些", req.GroupLabel))
		}
		cached := 0
		for _, c := range set {
			out.Members = append(out.Members, c.PlacedMember)
			if c.cached {
				cached++
			}
		}
		if cached > 0 {
			out.Reasons = append(out.Reasons, fmt.Sprintf("%d 个节点已缓存模型，不用下载", cached))
		}
		return out, ""
	}
	return nil, wait.String()
}

// pickGroup 选出 n 个节点放一组成员：型号相同，尽量在同一个网络域里。
func pickGroup(w *World, byModel map[string][]*candidate, n int, req Request) (best []*candidate, where string) {
	take := func(cs []*candidate, domain string) {
		if len(cs) < n {
			return
		}
		slices.SortStableFunc(cs, func(a, b *candidate) int {
			if better(a, b) {
				return -1
			}
			return 1
		})
		// 同域优先；同样情况下比较各自最差的那个成员。
		if best == nil || (domain != "" && where == "") || ((domain != "") == (where != "") && better(cs[n-1], best[n-1])) {
			best, where = slices.Clone(cs[:n]), domain
		}
	}
	for _, model := range catalog.SortedKeys(byModel) {
		if req.GroupLabel != "" {
			domains := map[string][]*candidate{}
			for _, c := range byModel[model] {
				if v := w.Nodes[c.Node].Labels[req.GroupLabel]; v != "" {
					domains[v] = append(domains[v], c)
				}
			}
			for _, v := range catalog.SortedKeys(domains) {
				take(domains[v], v)
			}
		}
		take(slices.Clone(byModel[model]), "")
	}
	return best, where
}

// pickShared 选一张卡来共享：避开出过问题的 → 同一部署不挤在一张卡上 → 优先已经在共享的 → 剩余显存最少的。
func pickShared(free []*Device, req Request, u *usage) ([]*Device, bool) {
	key := func(d *Device) [4]int64 {
		var k [4]int64
		if slices.Contains(req.Avoid, d.UUID) {
			k[0] = 1
		}
		if u.sharers[d.UUID][req.Deployment] {
			k[1] = 1
		}
		if u.shared[d.UUID] == 0 {
			k[2] = 1
		}
		k[3] = d.Info.MemoryBytes - u.shared[d.UUID] - d.other
		return k
	}
	best := slices.MinFunc(free, func(a, b *Device) int {
		x, y := key(a), key(b)
		if c := slices.Compare(x[:], y[:]); c != 0 {
			return c
		}
		return cmp.Compare(a.Index, b.Index)
	})
	return []*Device{best}, slices.Contains(req.Avoid, best.UUID)
}

func nodeReject(n *Node, req Request) string {
	switch {
	case n.State != api.NodeOnline:
		return "节点不在线"
	case n.Maintenance:
		return "节点维护中"
	case n.Cordoned || n.Draining:
		return "节点已封锁"
	}
	if r := poolReject(n, req.Project); r != "" {
		return r
	}
	for k, v := range req.Selector {
		if n.Labels[k] != v {
			return fmt.Sprintf("没有标签 %s=%s", k, v)
		}
	}
	if req.CUDA != "" && n.Inventory.MaxCuda != "" && catalog.VersionLess(n.Inventory.MaxCuda, req.CUDA) {
		return fmt.Sprintf("驱动最高支持 CUDA %s，镜像需要 %s", n.Inventory.MaxCuda, req.CUDA)
	}
	return ""
}

func deviceReject(d *Device, req Request) string {
	switch {
	case len(req.Vendors) > 0 && !slices.Contains(req.Vendors, d.Info.Vendor):
		return "设备厂商不匹配"
	case d.Broken() || d.Health != api.DeviceHealthy:
		return "加速卡不健康"
	case d.Info.MigEnabled:
		return "加速卡已切分为 MIG，不能整卡分配"
	case d.Info.MigParent != "" && (req.Devices > 1 || req.Budget > 0):
		return "MIG 切片只能给单卡副本用"
	case d.Info.MigParent != "" && !strings.Contains(strings.ToLower(req.Model), "mig"):
		return "是 MIG 切片，要在设备型号里写明 MIG 才会使用"
	case req.Model != "" && !strings.Contains(strings.ToLower(d.Info.Model), strings.ToLower(req.Model)):
		return "型号不是 " + req.Model
	case len(req.Compute) > 0 && d.Info.ComputeCapability != "" && !slices.Contains(req.Compute, d.Info.ComputeCapability):
		return fmt.Sprintf("算力架构 %s 不在镜像支持的范围内", d.Info.ComputeCapability)
	}
	return ""
}

// 设备之间的距离，越小越近。
var linkCost = map[api.DeviceLinkType]int{"nvlink": 0, "switch": 1, "host": 2, "system": 10}

const unknownLink = 3

// pick 从空闲设备里选出相互最近的一组。
// 以每张卡为起点贪心扩展，取总距离最小的一组；8 卡机器上足够快，也足够好。
func (c *candidate) pick(n *Node, free []*Device, count int, req Request, now *usage) {
	dist := map[[2]string]int{}
	for _, l := range n.Inventory.DeviceLinks {
		x, ok := linkCost[l.Type]
		if !ok {
			x = unknownLink
		}
		dist[[2]string{l.A, l.B}], dist[[2]string{l.B, l.A}] = x, x
	}
	d := func(a, b *Device) int {
		if x, ok := dist[[2]string{a.UUID, b.UUID}]; ok {
			return x
		}
		if a.Info.NumaNode != b.Info.NumaNode {
			return linkCost["system"]
		}
		return unknownLink
	}
	// 罚分远大于任何距离：先避开出过问题的卡，再避开还没腾空的卡，然后才比远近。
	penalty := func(x *Device) (p int) {
		if slices.Contains(req.Avoid, x.UUID) {
			p += 1e8
		}
		if now != nil && now.taken(x.UUID) {
			p += 1e5
		}
		return p
	}
	free = slices.Clone(free)
	slices.SortFunc(free, func(a, b *Device) int { return cmp.Compare(a.Index, b.Index) })
	best := -1
	for _, start := range free {
		set, cost := []*Device{start}, penalty(start)
		for len(set) < count {
			var next *Device
			nc := 0
			for _, x := range free {
				if slices.Contains(set, x) {
					continue
				}
				s := penalty(x)
				for _, y := range set {
					s += d(x, y)
				}
				if next == nil || s < nc {
					next, nc = x, s
				}
			}
			set, cost = append(set, next), cost+nc
		}
		if best < 0 || cost < best {
			best, c.Devices = cost, set
		}
	}
	slices.SortFunc(c.Devices, func(a, b *Device) int { return cmp.Compare(a.Index, b.Index) })
	for i, a := range c.Devices {
		c.avoided = c.avoided || slices.Contains(req.Avoid, a.UUID)
		if now != nil && now.taken(a.UUID) {
			c.busy++
		}
		for _, b := range c.Devices[i+1:] {
			c.topo += d(a, b)
			c.cross = c.cross || d(a, b) >= linkCost["system"]
		}
	}
}

// better 按设计 04“打分”的顺序比较：避开刚出过问题的卡 →（预留时）腾空得最快 → 分散 → 已缓存 → 不跨 CPU 插槽 → 优先填满已用的节点 → 卡之间更近。
func better(a, b *candidate) bool {
	if a.avoided != b.avoided {
		return !a.avoided
	}
	if a.busy != b.busy {
		return a.busy < b.busy
	}
	if a.sameDomain != b.sameDomain {
		return a.sameDomain < b.sameDomain
	}
	if a.sameDep != b.sameDep {
		return a.sameDep < b.sameDep
	}
	if a.cached != b.cached {
		return a.cached
	}
	if a.cross != b.cross {
		return !a.cross
	}
	if (a.usedOnNode > 0) != (b.usedOnNode > 0) {
		return a.usedOnNode > 0
	}
	if a.topo != b.topo {
		return a.topo < b.topo
	}
	if a.freeOnNode != b.freeOnNode {
		return a.freeOnNode < b.freeOnNode
	}
	return a.Node < b.Node
}

func explain(c *candidate, req Request, u *usage) []string {
	var out []string
	switch {
	case req.SpreadLabel != "" && c.sameDomain == 0:
		out = append(out, "这个 "+req.SpreadLabel+" 里没有同一部署的其他副本")
	case c.sameDep == 0:
		out = append(out, "这个节点上没有同一部署的其他副本")
	}
	if c.cached {
		out = append(out, "模型已在本地缓存，不用下载")
	}
	if len(c.Devices) > 1 {
		if !c.cross {
			out = append(out, "所选的卡相邻，不跨 CPU 插槽")
		} else {
			out = append(out, "空闲的卡跨 CPU 插槽，通信会慢一些")
		}
	}
	if req.Budget > 0 {
		if n := u.shared[c.Devices[0].UUID]; n > 0 {
			out = append(out, fmt.Sprintf("和其他副本共享一张卡，已有的显存预算共 %s", gib(n)))
		} else {
			out = append(out, "没有正在共享且放得下的卡，新用一张")
		}
	} else if c.usedOnNode > 0 {
		out = append(out, "优先填满已在使用的节点，把整台空闲的节点留给大模型")
	}
	if c.avoided {
		out = append(out, "没有其他空闲的卡，仍使用上次出问题的卡")
	}
	return out
}

func gib(n int64) string { return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30)) }

// waiting 收集放不下的原因，写成一句话。
type waiting struct {
	req                     Request
	free, total, nodes      int
	outside                 int
	why, held               map[string]int
	members, per, freeNodes int      // 需要跨节点时
	mixed                   []string // 节点数够，但卡的型号不同，拼不成一个副本
}

func (w waiting) String() string {
	req := w.req
	what := "加速卡"
	if req.Model != "" {
		what = " " + req.Model
	}
	need := fmt.Sprintf("需要 %d 张同节点、同型号的%s", req.Devices, what)
	if req.Nodes > 1 {
		need = fmt.Sprintf("需要 %d 台节点，每台 %d 张同型号的%s", req.Nodes, req.Devices/req.Nodes, what)
	}
	if req.Budget > 0 {
		need = fmt.Sprintf("需要一张还剩 %s 显存预算的%s", gib(req.Budget), what)
	}
	var notes []string
	for _, k := range catalog.SortedKeys(w.why) {
		notes = append(notes, fmt.Sprintf("%d 台节点%s", w.why[k], strings.TrimPrefix(k, "节点")))
	}
	suffix := ""
	if len(notes) > 0 {
		suffix = "；已排除：" + strings.Join(notes, "，")
	}
	for _, k := range catalog.SortedKeys(w.held) {
		suffix += fmt.Sprintf("；%d 张空闲的卡已预留给%s", w.held[k], k)
	}
	if w.outside > 0 {
		suffix += fmt.Sprintf("；%d 张卡上有平台以外的程序占着显存", w.outside)
		if req.Budget == 0 && req.Devices == 1 {
			suffix += "，不能整卡分配，可以改填显存预算来共享"
		}
	}
	switch {
	case w.nodes == 0:
		return need + "，但还没有任何节点；请先添加节点"
	case w.total == 0:
		return need + "，没有符合条件的节点" + suffix
	case w.members > 0:
		return fmt.Sprintf("需要 %d 台节点，每台 %d 张同型号的%s；当前只有 %d 台有这么多空闲%s", w.members, w.per, what, w.freeNodes, suffix)
	case req.Nodes > 1 && !req.MultiNode:
		return "所选引擎版本没有声明 multi_node，不能跨节点；请换一个引擎版本，或不指定机器数"
	case req.Nodes > 1:
		msg := need + "，符合条件的节点不够"
		if len(w.mixed) > 0 {
			msg = fmt.Sprintf("%s，但各节点的卡型号不同（%s），而同一副本的卡必须同型号", need, strings.Join(w.mixed, "、"))
		}
		return msg + suffix
	case w.total < req.Devices:
		msg := fmt.Sprintf("%s，单台节点最多只有 %d 张。", need, w.total)
		switch {
		case req.Groups <= 1:
			msg += fmt.Sprintf("只按张量并行切分时不能跨节点，请把并行布局改成 tp: %d、pp: %d 这样的写法", w.total, (req.Devices+w.total-1)/w.total)
		case !req.MultiNode:
			msg += "所选引擎版本没有声明 multi_node，不能跨节点；请换一个引擎版本，或减小并行布局"
		case len(w.mixed) > 0:
			msg += fmt.Sprintf("可以跨节点，但各节点的卡型号不同（%s），而同一副本的卡必须同型号", strings.Join(w.mixed, "、"))
		default:
			msg += fmt.Sprintf("按 pp、dp 拆成多个成员后，节点数仍然不够（每个成员至少 %d 张卡）", req.TP)
		}
		return msg + suffix
	case req.Budget > 0:
		return need + "，当前没有" + suffix
	}
	return fmt.Sprintf("%s，当前最多 %d 张空闲%s", need, w.free, suffix)
}

// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/bench"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// ---------- 容量档案的键 ----------

// profileRow 是一份容量档案。config、device、shape 三项组成它的键。
type profileRow struct {
	ID          string              `db:"id"`
	BenchmarkID string              `db:"benchmark_id"`
	Config      string              `db:"config"`
	Device      string              `db:"device"`
	Shape       string              `db:"shape"`
	Doc         api.CapacityProfile `db:"doc"`
	CreatedAt   time.Time           `db:"created_at"`
}

// localEnv 是只和部署位置有关、不影响性能的环境变量。
var localEnv = regexp.MustCompile(`(?i)(^|_)(PORT|KEY|TOKEN|SECRET|PASSWORD|ADDR|ADDRESS|HOST|ENDPOINT|PROXY|URL)$`)

// perfArgs 是影响性能的启动参数和环境变量：引擎版本的模板保留占位符，所以端口、密钥、地址不会进来。
func perfArgs(rev *Revision) []string {
	ev, sp := &rev.Engine, &rev.Spec
	out := append(slices.Clone(ev.Args), catalog.LayoutArgList(ev)...)
	if l, err := catalog.ResolveLayout(sp.Resources); err == nil {
		out = append(out, fmt.Sprintf("layout=%d/%d/%d", l.TP, l.PP, l.DP))
	}
	if sp.Resources.MemoryBudget != "" {
		out = append(out, "memoryBudget="+sp.Resources.MemoryBudget)
		if o := cmp.Or(sp.Resources.MemoryOverhead, ev.MemoryOverhead); o != "" {
			out = append(out, "memoryOverhead="+o)
		}
	}
	out = append(out, userArgs(rev)...)
	for _, k := range catalog.SortedKeys(ev.Env) {
		out = append(out, "engine:"+k+"="+ev.Env[k])
	}
	return out
}

// userArgs 是部署自己填写的那部分，用来显示和说明差异。
func userArgs(rev *Revision) []string {
	sp := &rev.Spec
	out := slices.Clone(sp.Args)
	for _, k := range catalog.SortedKeys(sp.Env) {
		if !localEnv.MatchString(k) {
			out = append(out, k+"="+sp.Env[k])
		}
	}
	for _, a := range sp.Adapters {
		out = append(out, "adapter="+a.Model.Id+"@"+a.Model.Revision)
	}
	if e := sp.Extras; len(store.JSON(e)) > 2 {
		out = append(out, "extras="+string(store.JSON(e)))
	}
	if sp.Resources.ShmSize != "" {
		out = append(out, "shmSize="+sp.Resources.ShmSize)
	}
	return nonNil(out)
}

func modelName(rev *Revision) string {
	if v := rev.Spec.Model.Revision; v != "" {
		return rev.Spec.Model.Id + "@" + v
	}
	return rev.Spec.Model.Id
}

// configKey 是一组配置的摘要，不含卡型号和流量形状。
func configKey(rev *Revision) string {
	sp := &rev.Spec
	parts := []string{string(sp.Model.Source), modelName(rev), rev.ModelID, sp.Engine, sp.EngineVersion, rev.Image}
	return wire.HashKey(strings.Join(append(parts, perfArgs(rev)...), "\x00"))[:16]
}

// deviceKey 是“卡型号 × 每副本卡数”；共享一张卡时也是 1。
func deviceKey(w *World, r *Replica) string {
	models := map[string]bool{}
	n := 0
	for _, m := range r.Members {
		n += len(m.Devices)
		if node := w.Nodes[m.Node]; node != nil {
			for _, d := range node.Devices {
				if slices.Contains(m.Devices, d.UUID) {
					models[d.Info.Model] = true
				}
			}
		}
	}
	return fmt.Sprintf("%s × %d", strings.Join(catalog.SortedKeys(models), "、"), n)
}

// inUse 列出还在使用的配置：部署的当前修订，和仍有副本在用的旧修订。
// 值是这组配置正在使用的卡；空表示没有副本在运行，不比较卡型号。
func inUse(w *World) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	by := w.byDeployment()
	for _, d := range w.Deployments {
		if d.Deleting {
			continue
		}
		for _, rev := range d.Revisions {
			k := configKey(rev)
			if out[k] == nil {
				out[k] = map[string]bool{}
			}
			for _, r := range by[d.Name] {
				if r.Revision == rev.Number && r.active() && len(r.Members) > 0 {
					out[k][deviceKey(w, r)] = true
				}
			}
		}
	}
	return out
}

// view 补上“是否过期”。now 是部署的当前修订，用来说明变了什么。
func (p *profileRow) view(used map[string]map[string]bool, now *Revision) api.CapacityProfile {
	v := p.Doc
	v.Id, v.BenchmarkId, v.CreatedAt, v.Device, v.Shape = p.ID, p.BenchmarkID, p.CreatedAt, p.Device, p.Shape
	devs, ok := used[p.Config]
	v.Expired = !ok || (len(devs) > 0 && !devs[p.Device])
	if !v.Expired {
		return v
	}
	var why []string
	if now != nil {
		add := func(what, old, cur string) {
			if old != cur {
				why = append(why, fmt.Sprintf("%s由 %s 变为 %s", what, orNone(old), orNone(cur)))
			}
		}
		add("模型", v.Model, modelName(now))
		add("引擎版本", v.Engine, engineName(now))
		add("启动参数", strings.Join(v.Args, " "), strings.Join(userArgs(now), " "))
		if len(why) == 0 {
			add("镜像", v.Image, now.Image)
		}
		if len(why) == 0 && ok {
			why = append(why, "加速卡由 "+p.Device+" 变为 "+strings.Join(catalog.SortedKeys(devs), "、"))
		}
	}
	v.ExpiredReason = strings.Join(why, "；")
	if v.ExpiredReason == "" {
		v.ExpiredReason = "没有部署在用这组配置"
	}
	return v
}

func orNone(s string) string {
	if s == "" {
		return "（空）"
	}
	return s
}

func engineName(rev *Revision) string { return rev.Spec.Engine + " " + rev.Spec.EngineVersion }

// ---------- 余量 ----------

func unitOf(kind string) api.CapacityUnit {
	if kind == "asr" || kind == "tts" {
		return api.UnitRequests // 网关没有记录音频时长，只能按请求数
	}
	return api.UnitTokens
}

func amount(c *api.Capacity, u api.CapacityUnit) float64 {
	if u == api.UnitRequests {
		return c.RequestRate
	}
	return c.TokenRate
}

// headroom 是一个部署当前的容量情况。
type headroom struct {
	unit                api.CapacityUnit
	load, per, capacity float64
	ready, unknown      int
	profile             *profileRow
	percent             *float64
}

// measure 计算余量：1 − 当前负载 ÷ 各可用副本的安全容量之和。各副本配置相同时就是“单副本 × 副本数”。
// rows 按时间从新到旧；busy 是正在压测、没有接线上请求的副本。
func measure(w *World, d *Deployment, reps []*Replica, rows []profileRow, load float64, busy func(string) bool) headroom {
	h := headroom{unit: unitOf(d.Kind), load: load}
	find := func(config, device string) *profileRow {
		var best *profileRow
		for i := range rows {
			p := &rows[i]
			if p.Config != config || (device != "" && p.Device != device) || amount(&p.Doc.Capacity, h.unit) <= 0 {
				continue
			}
			// 按线上流量形状压出来的更接近真实情况，优先于合成负载。
			if best == nil || (strings.HasPrefix(p.Shape, "线上") && !strings.HasPrefix(best.Shape, "线上")) {
				best = p
			}
		}
		return best
	}
	for _, r := range reps {
		if r.State != api.ReplicaRunning || r.Standby || r.gone || (busy != nil && busy(r.ID)) {
			continue
		}
		h.ready++
		var p *profileRow
		if rev := d.Revisions[r.Revision]; rev != nil {
			p = find(configKey(rev), deviceKey(w, r))
		}
		if p == nil {
			h.unknown++
			continue
		}
		h.capacity += amount(&p.Doc.Capacity, h.unit)
		if h.profile == nil || r.Revision == d.Revision {
			h.profile = p
		}
	}
	if h.profile == nil {
		if rev := d.Revisions[d.Revision]; rev != nil {
			h.profile = find(configKey(rev), "")
		}
	}
	if h.profile != nil {
		h.per = amount(&h.profile.Doc.Capacity, h.unit)
	}
	if h.capacity > 0 {
		h.percent = new(float64)
		*h.percent = math.Round((1-h.load/h.capacity)*1000) / 10
	}
	return h
}

const defaultSafety = 80

func (h *headroom) needed(target float64, safety int) int {
	if safety <= 0 {
		safety = defaultSafety
	}
	if h.per <= 0 {
		return 0
	}
	// 减去极小的量，避免浮点误差把正好整除的结果多算一个。
	return max(1, int(math.Ceil(target/(h.per*float64(safety)/100)-1e-9)))
}

// daysTo 用每天的峰值做线性回归，估算多少天后达到上限。数据不足 7 天、没有增长或超过一年时返回空。
func daysTo(days [][2]float64, capacity float64) *float64 {
	if len(days) < 7 || capacity <= 0 {
		return nil
	}
	var sx, sy, sxx, sxy float64
	n := float64(len(days))
	for _, d := range days {
		sx, sy, sxx, sxy = sx+d[0], sy+d[1], sxx+d[0]*d[0], sxy+d[0]*d[1]
	}
	div := n*sxx - sx*sx
	if div == 0 {
		return nil
	}
	slope := (n*sxy - sx*sy) / div
	last := (sy-slope*sx)/n + slope*days[len(days)-1][0]
	if slope <= 0 {
		return nil
	}
	left := math.Max(0, (capacity-last)/slope)
	if left > 365 {
		return nil
	}
	left = math.Round(left*10) / 10
	return &left
}

// advise 给出需要几个副本，以及新增的副本可以放在哪里。只在 World 的副本里计算，不占用资源。
func advise(w *World, d *Deployment, h *headroom, target float64, safety int) api.ScaleAdvice {
	a := api.ScaleAdvice{Target: target, Current: d.Want, Replicas: h.needed(target, safety), Placements: []api.PlacementPreview{}}
	if a.Replicas <= d.Want {
		a.Message = fmt.Sprintf("现有 %d 个副本足够", d.Want)
		if a.Replicas < d.Want {
			a.Message += fmt.Sprintf("，按这个负载最少需要 %d 个", a.Replicas)
		}
		return a
	}
	more := a.Replicas - d.Want
	a.Message = fmt.Sprintf("再加 %d 个副本", more)
	rev := d.Revisions[d.Revision]
	if rev == nil {
		return a
	}
	req, err := NewRequest(rev)
	if err != nil {
		return a
	}
	req.Priority, req.Since = d.Priority, w.Now
	sim := *w
	sim.Replicas = slices.Clone(w.Replicas)
	var where []string
	for i := range min(more, 32) {
		p, wait := Place(&sim, req)
		if p == nil {
			a.Waiting = fmt.Sprintf("第 %d 个新副本放不下：%s", i+1, wait)
			break
		}
		v, ms := placementView(p)
		a.Placements = append(a.Placements, v)
		sim.Replicas = append(sim.Replicas, &Replica{ID: fmt.Sprint("advice-", i), Deployment: d.Name, State: api.ReplicaRunning, Members: ms, budgetKnown: true, budget: req.Budget})
		if i < 3 {
			where = append(where, placeText(p))
		}
	}
	switch {
	case len(where) == 0:
		a.Message += "，但现在没有空闲的卡放得下"
	case len(a.Placements) < more:
		a.Message += fmt.Sprintf("，现在只放得下 %d 个：%s", len(a.Placements), strings.Join(where, "；"))
	default:
		a.Message += "，可以放在 " + strings.Join(where, "；")
	}
	return a
}

func placementView(p *Placement) (api.PlacementPreview, []*Member) {
	v := api.PlacementPreview{Node: p.Members[0].Node, Reasons: p.Reasons}
	var ms []*Member
	for rank, x := range p.Members {
		m, pm := &Member{Rank: rank, Node: x.Node}, api.PlacementMember{Rank: rank, Node: x.Node}
		for _, d := range x.Devices {
			pm.Devices = append(pm.Devices, d.Index)
			m.Devices = append(m.Devices, d.UUID)
		}
		if rank == 0 {
			v.Devices = pm.Devices
		}
		if len(p.Members) > 1 {
			v.Members = append(v.Members, pm)
		}
		ms = append(ms, m)
	}
	return v, ms
}

func placeText(p *Placement) string {
	var out []string
	for _, m := range p.Members {
		var idx []string
		for _, d := range m.Devices {
			idx = append(idx, fmt.Sprint(d.Index))
		}
		out = append(out, fmt.Sprintf("%s 的卡 %s", m.Node, strings.Join(idx, "、")))
	}
	return strings.Join(out, " 加 ")
}

// ---------- 接口 ----------

func (s *Server) profiles(ctx context.Context) ([]profileRow, error) {
	return store.Many[profileRow](ctx, s.db, `SELECT * FROM capacity_profiles ORDER BY created_at DESC, id`)
}

const loadMinutes = 3 // 当前负载取最近几分钟的平均

// GetDeploymentCapacity 返回部署的容量档案、余量、趋势和扩容建议。
func (s *Server) GetDeploymentCapacity(w http.ResponseWriter, r *http.Request, name string, p api.GetDeploymentCapacityParams) {
	out, err := s.capacityView(r.Context(), name, p.Target, clampMinutes(p.Minutes))
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) capacityView(ctx context.Context, name string, target float64, minutes int) (api.DeploymentCapacity, error) {
	var out api.DeploymentCapacity
	if target < 0 || math.IsNaN(target) || math.IsInf(target, 0) {
		return out, invalid("目标负载要大于 0")
	}
	world, err := s.loadWorld(ctx, s.db)
	if err != nil {
		return out, err
	}
	d := world.deployment(name)
	if d == nil {
		return out, notFound("部署", name)
	}
	rows, err := s.profiles(ctx)
	if err != nil {
		return out, err
	}
	reps := world.byDeployment()[name]
	unit := unitOf(d.Kind)
	h := measure(world, d, reps, rows, s.metrics.load(depObj(name), unit, loadMinutes), s.bench.held)
	out = api.DeploymentCapacity{Unit: unit, Load: h.load, PerReplica: h.per, Capacity: h.capacity, ReadyReplicas: h.ready, Headroom: h.percent, NearLimitReason: d.NearLimit, Profiles: []api.CapacityProfile{}, Series: []api.MetricSeries{}}
	used, now := inUse(world), d.Revisions[d.Revision]
	visible, err := s.visibleBenchmarks(ctx)
	if err != nil {
		return out, err
	}
	hide := func(v api.CapacityProfile) api.CapacityProfile { // 其他项目压出来的档案可以用，但不显示来自哪里
		if visible != nil && !visible[v.BenchmarkId] {
			v.Deployment, v.BenchmarkId = "", ""
		}
		return v
	}
	configs := map[string]bool{}
	for _, v := range d.Revisions {
		configs[configKey(v)] = true
	}
	for i := range rows {
		if x := &rows[i]; x.Doc.Deployment == name || configs[x.Config] {
			out.Profiles = append(out.Profiles, hide(x.view(used, now)))
		}
	}
	if h.profile != nil {
		out.Profile = hide(h.profile.view(used, now))
	}
	metric := "load_tokens"
	if unit == api.UnitRequests {
		metric = "requests"
	}
	if err := s.db.QueryRow(ctx, `SELECT coalesce(max(value), 0) FROM metric_minutes WHERE object=$1 AND metric=$2 AND minute>now()-interval '24 hours'`, depObj(name), metric).Scan(&out.PeakLoad); err != nil {
		return out, err
	}
	out.PeakLoad = max(out.PeakLoad, h.load)
	type day struct {
		Day  float64 `db:"day"`
		Peak float64 `db:"peak"`
	}
	// 每天取第 99 百分位，个别突刺不影响趋势。
	days, err := store.Many[day](ctx, s.db, `SELECT floor(extract(epoch FROM now()-minute)/86400)::float8 AS day, percentile_cont(0.99) WITHIN GROUP (ORDER BY value) AS peak
		FROM metric_minutes WHERE object=$1 AND metric=$2 AND minute>now()-interval '7 days' GROUP BY 1 ORDER BY 1 DESC`, depObj(name), metric)
	if err != nil {
		return out, err
	}
	var xs [][2]float64
	for _, x := range days {
		xs = append(xs, [2]float64{-x.Day, x.Peak})
	}
	out.DaysToLimit = daysTo(xs, h.capacity)
	unitText := "token/秒"
	if unit == api.UnitRequests {
		unitText = "次/秒"
	}
	var points [][]float64
	if minutes <= 60 {
		points = s.metrics.loadSeries(depObj(name), unit, minutes)
	} else {
		all, err := s.storedSeries(ctx, depObj(name), minutes, nil)
		if err != nil {
			return out, err
		}
		if i := slices.IndexFunc(all, func(m api.MetricSeries) bool { return m.Name == metric }); i >= 0 {
			points = all[i].Points
		}
	}
	out.Series = append(out.Series, series("load", unitText, nil, points))
	if h.capacity > 0 {
		end := float64(time.Now().Unix())
		out.Series = append(out.Series, series("capacity", unitText, nil, [][]float64{{end - float64(minutes*60), h.capacity}, {end, h.capacity}}))
	}
	switch {
	case h.profile == nil && len(out.Profiles) > 0:
		out.Message = "配置变了，原来的容量档案已过期，请重新压测"
	case h.profile == nil:
		out.Message = "还没有容量档案。压测一次，就能知道还剩多少余量"
	case h.ready == 0:
		out.Message = "没有可用的副本，算不出余量"
	case h.unknown > 0:
		out.Message = fmt.Sprintf("%d 个副本的配置或卡型号没有容量档案，没有计入容量，实际余量可能更多", h.unknown)
	case h.profile.Doc.Capacity.LowerBound:
		out.Message = "压测时没有压到上限，实际容量不低于这里显示的值"
	}
	out.MaxInflight = inflightAdvice(h.profile)
	if h.per > 0 {
		if target == 0 {
			target = out.PeakLoad
		}
		out.Advice = advise(world, d, &h, target, s.globalSettings().CapacitySafetyPercent)
	}
	return out, nil
}

// ListCapacityProfiles 列出全部容量档案，新的在前。
func (s *Server) ListCapacityProfiles(w http.ResponseWriter, r *http.Request) {
	out, err := func() ([]api.CapacityProfile, error) {
		out := []api.CapacityProfile{}
		world, err := s.loadWorld(r.Context(), s.db)
		if err != nil {
			return nil, err
		}
		rows, err := s.profiles(r.Context())
		if err != nil {
			return nil, err
		}
		visible, err := s.visibleBenchmarks(r.Context())
		if err != nil {
			return nil, err
		}
		used := inUse(world)
		for i := range rows {
			if visible != nil && !visible[rows[i].BenchmarkID] {
				continue
			}
			var now *Revision
			if d := world.deployment(rows[i].Doc.Deployment); d != nil {
				now = d.Revisions[d.Revision]
			}
			out = append(out, rows[i].view(used, now))
		}
		return out, nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

// updateHeadroom 计算全部部署的余量，供部署列表直接读取。
func (s *Server) updateHeadroom(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, store.Timeout)
	defer cancel()
	rows, err := s.profiles(ctx)
	if err != nil {
		return err
	}
	out := map[string]*float64{}
	if len(rows) > 0 {
		w, err := s.loadWorld(ctx, s.db)
		if err != nil {
			return err
		}
		by := w.byDeployment()
		for _, d := range w.Deployments {
			h := measure(w, d, by[d.Name], rows, s.metrics.load(depObj(d.Name), unitOf(d.Kind), loadMinutes), s.bench.held)
			out[d.Name] = h.percent
		}
	}
	s.bench.headroom.Store(&out)
	return nil
}

// headroomOf 返回最近一次算出的余量；没有档案时为空。
func (s *Server) headroomOf(name string) *float64 {
	if m := s.bench.headroom.Load(); m != nil {
		return (*m)[name]
	}
	return nil
}

// saveProfile 在压测通过后生成容量档案。
func (s *Server) saveProfile(ctx context.Context, b *api.Benchmark, rev *Revision, device string) (string, error) {
	id := wire.ReplicaID()
	doc := api.CapacityProfile{Id: id, BenchmarkId: b.Id, Deployment: b.Deployment, Type: b.Type, Model: modelName(rev), Engine: engineName(rev), Image: rev.Image,
		Args: userArgs(rev), Slo: b.Slo, Capacity: b.Capacity, Bottleneck: b.Bottleneck}
	_, err := s.db.Exec(ctx, `INSERT INTO capacity_profiles (id, benchmark_id, config, device, shape, doc) VALUES ($1,$2,$3,$4,$5,$6)`, id, b.Id, configKey(rev), device, b.Shape, doc)
	return id, err
}

// compare 逐项对比两次压测的安全容量。
func compare(before, after *api.Benchmark) []api.BenchmarkComparison {
	at := func(b *api.Benchmark) *api.BenchmarkLevel {
		if b.SafeLevel == nil || *b.SafeLevel >= len(b.Levels) {
			return nil
		}
		return &b.Levels[*b.SafeLevel]
	}
	x, y := at(before), at(after)
	if x == nil || y == nil {
		return nil
	}
	var out []api.BenchmarkComparison
	add := func(metric, title, unit string, a, b float64, higherBetter bool) {
		if a == 0 && b == 0 {
			return
		}
		c := api.BenchmarkComparison{Metric: metric, Title: title, Unit: unit, Before: a, After: b}
		if a != 0 {
			c.Change = math.Round((b-a)/a*1000) / 10
			c.Worse = (higherBetter && c.Change < -5) || (!higherBetter && c.Change > 5)
		}
		out = append(out, c)
	}
	add("concurrency", "安全并发", "", before.Capacity.Concurrency, after.Capacity.Concurrency, true)
	add("requestRate", "请求数", "次/秒", x.RequestRate, y.RequestRate, true)
	add("outputTokenRate", "输出速度", "token/秒", x.OutputTokenRate, y.OutputTokenRate, true)
	add("tokenRate", "总吞吐", "token/秒", x.TokenRate, y.TokenRate, true)
	first := "首 token 延迟 P95"
	if after.Type == "tts" {
		first = "首段音频延迟 P95"
	}
	add("ttft", first, "ms", x.Ttft.P95, y.Ttft.P95, false)
	add("tpot", "输出 token 间隔 P95", "ms", x.Tpot.P95, y.Tpot.P95, false)
	add("latency", "请求延迟 P95", "ms", x.Latency.P95, y.Latency.P95, false)
	add("rtf", "实时率 P95", "", x.Rtf.P95, y.Rtf.P95, false)
	return out
}

// shapes 读出部署或服务最近的线上流量长度，最多 5 万条。
func (s *Server) shapes(ctx context.Context, deployment, service string, hours int) ([]bench.Length, error) {
	out, err := store.Many[bench.Length](ctx, s.db, `SELECT input_tokens, output_tokens FROM traffic_shapes WHERE ($1='' OR deployment=$1) AND ($2='' OR service=$2) AND time>now()-make_interval(hours => $3)
		AND input_tokens>0 AND output_tokens>0 ORDER BY random() LIMIT 50000`, deployment, service, hours)
	slices.SortFunc(out, func(a, b bench.Length) int { return cmp.Or(cmp.Compare(a.In, b.In), cmp.Compare(a.Out, b.Out)) })
	return out, err
}

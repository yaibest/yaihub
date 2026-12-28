// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	step      = 15 // 秒
	ringSize  = 3600 / step
	histTotal = len25 + 1
	len25     = 25
)

// histBounds 是延迟直方图的上界，毫秒。
var histBounds = [len25]float64{5, 10, 25, 50, 75, 100, 150, 200, 300, 400, 500, 750, 1000, 1500, 2000, 3000, 5000, 7500, 10000, 15000, 30000, 60000, 120000, 300000, 600000}

type hist [histTotal]int64

func (h *hist) add(ms float64) {
	i, _ := slices.BinarySearch(histBounds[:], ms)
	h[i]++
}

// quantile 在桶内线性插值。
func quantile(h []int64, q float64) float64 {
	var total int64
	for _, n := range h {
		total += n
	}
	if total == 0 {
		return 0
	}
	target := q * float64(total)
	var sum float64
	for i, n := range h {
		if n == 0 || sum+float64(n) < target {
			sum += float64(n)
			continue
		}
		lo := 0.0
		if i > 0 {
			lo = histBounds[i-1]
		}
		if i >= len(histBounds) {
			return lo
		}
		return lo + (histBounds[i]-lo)*(target-sum)/float64(n)
	}
	return histBounds[len(histBounds)-1]
}

// ring 按 15 秒一格保留最近 1 小时。补报的旧样本也落到正确的格子里。
type ring struct {
	slot [ringSize]int64
	val  [ringSize]float64
}

func (r *ring) set(unix int64, v float64) {
	b := unix / step
	i := b % ringSize
	if r.slot[i] > b {
		return
	}
	r.slot[i], r.val[i] = b, v
}

func (r *ring) points(since int64) [][]float64 {
	var out [][]float64
	for i := range r.slot {
		if t := r.slot[i] * step; r.slot[i] > 0 && t >= since {
			out = append(out, []float64{float64(t), r.val[i]})
		}
	}
	slices.SortFunc(out, func(a, b []float64) int { return int(a[0] - b[0]) })
	return out
}

type seriesKey struct{ object, metric string }

type minuteStat struct {
	minute         int64
	requests, errs int64
	tokens         int64 // 输入加输出
	in, cached     int64 // 输入，和其中命中缓存的
	ttft           hist
}

type sample struct {
	at     time.Time
	values map[string]float64
	cpu    float64
	mem    int64
}

// pressure 记录一个副本从什么时候开始持续有压力。
type pressure struct {
	waiting, kv, preempt time.Time
	preemptions          float64
}

// metricStore 在内存里保留最近 1 小时的指标。
type metricStore struct {
	mu      sync.Mutex
	series  map[seriesKey]*ring
	members map[string]*sample // 副本/成员 → 最近一次
	devices map[string]*pb.DeviceSample
	traffic map[string]*[70]minuteStat // deployment/x 或 service/x → 每分钟
	press   map[string]*pressure
	taps    []*benchRecorder // 正在进行的压测
}

func newMetricStore() *metricStore {
	return &metricStore{series: map[seriesKey]*ring{}, members: map[string]*sample{}, devices: map[string]*pb.DeviceSample{}, traffic: map[string]*[70]minuteStat{}, press: map[string]*pressure{}}
}

func (m *metricStore) put(object, metric string, unix int64, v float64) {
	k := seriesKey{object, metric}
	r := m.series[k]
	if r == nil {
		r = &ring{}
		m.series[k] = r
	}
	r.set(unix, v)
}

func (m *metricStore) ingest(node string, in *pb.MetricsReport) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for _, s := range in.Samples {
		at := time.UnixMilli(s.UnixMs)
		if at.After(now.Add(time.Minute)) || now.Sub(at) > time.Hour {
			continue
		}
		t := at.Unix()
		for _, r := range m.taps {
			r.sample(node, s)
		}
		for _, d := range s.Devices {
			o := "device/" + node + "/" + d.Uuid
			m.put(o, "device_utilization", t, d.Utilization)
			m.put(o, "device_memory_bytes", t, float64(d.MemoryUsed))
			m.put(o, "device_temperature", t, d.Temperature)
			m.put(o, "device_power_watts", t, d.PowerWatts)
			m.devices[node+"/"+d.Uuid] = d
		}
		if n := s.Node; n != nil {
			o := nodeObj(node)
			m.put(o, "cpu_percent", t, n.CpuPercent)
			m.put(o, "memory_bytes", t, float64(n.MemoryUsed))
			m.put(o, "rx_bytes_per_second", t, n.RxBytesPerSecond)
			m.put(o, "tx_bytes_per_second", t, n.TxBytesPerSecond)
			if n.DiskTotal > 0 {
				m.put(o, "disk_used_percent", t, float64(n.DiskUsed)*100/float64(n.DiskTotal))
			}
		}
		for _, x := range s.Members {
			k := memberKey(x.ReplicaId, x.Rank)
			for name, v := range x.Values {
				m.put("member/"+k, name, t, v)
			}
			if o := m.members[k]; o == nil || at.After(o.at) {
				m.members[k] = &sample{at: at, values: x.Values, cpu: x.CpuPercent, mem: x.MemoryBytes}
				m.track(k, at, x.Values)
			}
		}
	}
}

// track 更新“接近上限”的三个信号从什么时候开始持续。
func (m *metricStore) track(k string, at time.Time, v map[string]float64) {
	p := m.press[k]
	if p == nil {
		p = &pressure{preemptions: v[catalog.MetricPreemptions]}
		m.press[k] = p
	}
	hold := func(t *time.Time, on bool) {
		if !on {
			*t = time.Time{}
		} else if t.IsZero() {
			*t = at
		}
	}
	hold(&p.waiting, v[catalog.MetricWaiting] > 0)
	hold(&p.kv, v[catalog.MetricKVUsage] > 0.9)
	// 抢占是累计值：1 分钟内没有再增加才算停下。
	if n := v[catalog.MetricPreemptions]; n > p.preemptions {
		p.preemptions = n
		hold(&p.preempt, true)
	} else if n < p.preemptions || (!p.preempt.IsZero() && at.Sub(p.preempt) > 2*time.Minute) {
		p.preemptions, p.preempt = n, time.Time{}
	}
}

// nearLimit 返回副本接近上限的原因；空表示没有。
func (m *metricStore) nearLimit(k string, now time.Time) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, s := m.press[k], m.members[k]
	if p == nil || s == nil || now.Sub(s.at) > time.Minute {
		return ""
	}
	long := func(t time.Time) bool { return !t.IsZero() && s.at.Sub(t) >= time.Minute }
	switch {
	case long(p.waiting):
		return "持续有请求排队"
	case long(p.kv):
		return "KV 缓存使用率持续超过 90%"
	case long(p.preempt):
		return "引擎出现抢占"
	}
	return ""
}

// record 统计一条请求。
func (m *metricStore) record(r *pb.RequestRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	minute := r.UnixMs / 60000
	for _, o := range []string{"", "service/" + r.Service, "deployment/" + r.Deployment} {
		t := m.traffic[o]
		if t == nil {
			t = &[70]minuteStat{}
			m.traffic[o] = t
		}
		b := &t[minute%70]
		if b.minute > minute {
			continue
		}
		if b.minute != minute {
			*b = minuteStat{minute: minute}
		}
		b.requests++
		b.tokens += r.InputTokens + r.OutputTokens
		b.in, b.cached = b.in+r.InputTokens, b.cached+r.CachedTokens
		if failed(r.Status) && !r.Rejected {
			b.errs++
		}
		if r.TtftMs > 0 {
			b.ttft.add(r.TtftMs)
		}
	}
}

// failed 判断请求是否算平台或引擎的错误；调用方主动断开（499）不算。
func failed(status int32) bool { return wire.Failed(status) }

// trafficSeries 返回每分钟的请求速率、首字延迟和错误数。没有请求的分钟，请求和错误补 0；没有流式请求的分钟没有首字延迟。
func (m *metricStore) trafficSeries(object string, minutes int) (reqs, p50, p95, errs [][]float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.traffic[object]
	now := time.Now().Unix() / 60
	for i := now - int64(min(minutes, 60)); i < now; i++ {
		at := float64(i * 60)
		var b minuteStat
		if t != nil && t[i%70].minute == i {
			b = t[i%70]
		}
		reqs = append(reqs, []float64{at, float64(b.requests) / 60})
		errs = append(errs, []float64{at, float64(b.errs)})
		if b.ttft != (hist{}) {
			p50 = append(p50, []float64{at, quantile(b.ttft[:], .5)})
			p95 = append(p95, []float64{at, quantile(b.ttft[:], .95)})
		}
	}
	return reqs, p50, p95, errs
}

// serviceRecent 返回最近 5 分钟的每分钟请求数和首字延迟 P95。
func (m *metricStore) serviceRecent(name string) (rpm, ttft float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.traffic["service/"+name]
	if t == nil {
		return 0, 0
	}
	now := time.Now().Unix() / 60
	var n int64
	var h hist
	for i := now - 5; i < now; i++ {
		if b := &t[i%70]; b.minute == i {
			n += b.requests
			for j := range h {
				h[j] += b.ttft[j]
			}
		}
	}
	return float64(n) / 5, quantile(h[:], .95)
}

// cacheHits 返回服务最近 1 小时的输入 token 里命中缓存的比例；没有命中过时返回空，因为分不清是引擎没有报告。
func (m *metricStore) cacheHits(name string) *float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.traffic["service/"+name]
	if t == nil {
		return nil
	}
	now := time.Now().Unix() / 60
	var in, cached int64
	for i := range t {
		if b := &t[i]; b.minute > now-60 {
			in, cached = in+b.in, cached+b.cached
		}
	}
	if cached == 0 {
		return nil
	}
	rate := min(1, float64(cached)/float64(max(in, 1)))
	return &rate
}

func (m *metricStore) engineStats(replica string, rank int) api.EngineStats {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.members[memberKey(replica, int32(rank))] //nolint:gosec // 编号很小
	if s == nil || time.Since(s.at) > 30*time.Second {
		return api.EngineStats{}
	}
	v := s.values
	out := api.EngineStats{Preemptions: v[catalog.MetricPreemptions],
		GeneratedTokens: v[catalog.MetricGenerated], TtftP95: v["ttft_p95"] * 1000, CpuPercent: s.cpu, MemoryBytes: s.mem}
	for name, to := range map[string]**float64{catalog.MetricWaiting: &out.Waiting, catalog.MetricRunning: &out.Running, catalog.MetricKVUsage: &out.KvUsage} {
		if x, ok := v[name]; ok {
			*to = &x
		}
	}
	return out
}

func (m *metricStore) deviceStats(node string, d *api.Device) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.devices[node+"/"+d.Uuid]; s != nil && !d.Missing {
		util := s.Utilization
		d.MemoryUsedBytes, d.Utilization, d.Temperature, d.PowerWatts = s.MemoryUsed, &util, s.Temperature, s.PowerWatts
		d.OtherMemoryBytes = s.OtherMemory
	}
}

// otherMemory 返回卡上最近一次上报的平台外占用；还没有上报过时 ok 为假。
func (m *metricStore) otherMemory(node, uuid string) (n int64, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.devices[node+"/"+uuid]
	return s.GetOtherMemory(), s != nil
}

func (m *metricStore) points(object, metric string, since int64) [][]float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.series[seriesKey{object, metric}]; r != nil {
		return r.points(since)
	}
	return nil
}

// prune 清掉一小时没有新数据的对象。
func (m *metricStore) prune(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, r := range m.series {
		if slices.Max(r.slot[:])*step < now.Unix()-3600 {
			delete(m.series, k)
		}
	}
	for k, s := range m.members {
		if now.Sub(s.at) > time.Hour {
			delete(m.members, k)
			delete(m.press, k)
		}
	}
	for k, t := range m.traffic {
		if !slices.ContainsFunc(t[:], func(b minuteStat) bool { return b.minute >= now.Unix()/60-70 }) {
			delete(m.traffic, k)
		}
	}
}

// rate 把累计值换成每秒速率；计数器重置时跳过那一格。
func rate(p [][]float64) [][]float64 {
	var out [][]float64
	for i := 1; i < len(p); i++ {
		if dv, dt := p[i][1]-p[i-1][1], p[i][0]-p[i-1][0]; dv >= 0 && dt > 0 {
			out = append(out, []float64{p[i][0], dv / dt})
		}
	}
	return out
}

func scale(p [][]float64, k float64) [][]float64 {
	for _, x := range p {
		x[1] *= k
	}
	return p
}

func series(name, unit string, labels map[string]string, p [][]float64) api.MetricSeries {
	return api.MetricSeries{Name: name, Unit: unit, Labels: labels, Points: nonNil(p)}
}

func clampMinutes(m int) int {
	if m <= 0 {
		return 60
	}
	return min(m, 7*24*60)
}

// GetDeploymentMetrics 返回部署的指标曲线；1 小时以内用内存里的细粒度数据，更长用数据库里的每分钟汇总。
func (s *Server) GetDeploymentMetrics(w http.ResponseWriter, r *http.Request, name string, p api.GetDeploymentMetricsParams) {
	out, err := func() ([]api.MetricSeries, error) {
		minutes := clampMinutes(p.Minutes)
		world := &World{}
		if err := loadDeployments(r.Context(), s.db, world, name); err != nil {
			return nil, err
		}
		if len(world.Deployments) == 0 {
			return nil, notFound("部署", name)
		}
		if minutes > 60 {
			return s.storedSeries(r.Context(), depObj(name), minutes, deploymentUnits)
		}
		since := time.Now().Add(-time.Duration(minutes) * time.Minute).Unix()
		reqs, p50, p95, errs := s.metrics.trafficSeries(depObj(name), minutes)
		out := []api.MetricSeries{series("requests", "次/秒", nil, reqs), series("ttft", "ms", map[string]string{"quantile": "P50"}, p50),
			series("ttft", "ms", map[string]string{"quantile": "P95"}, p95), series("errors", "次/分钟", nil, errs)}
		for _, x := range world.Replicas {
			if len(x.Members) == 0 {
				continue
			}
			o := "member/" + memberKey(x.ID, 0)
			l := map[string]string{"replica": x.title()}
			out = append(out,
				series("kv_usage", "%", l, scale(s.metrics.points(o, catalog.MetricKVUsage, since), 100)),
				series("waiting", "个", l, s.metrics.points(o, catalog.MetricWaiting, since)),
				series("running", "个", l, s.metrics.points(o, catalog.MetricRunning, since)),
				series("tokens", "token/秒", l, rate(s.metrics.points(o, catalog.MetricGenerated, since))))
		}
		return out, nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

var deploymentUnits = map[string]string{"requests": "次/秒", "errors": "次/分钟", "ttft": "ms", "kv_usage": "%", "waiting": "个", "running": "个", "tokens": "token/秒"}

var nodeUnits = map[string]string{"cpu_percent": "%", "memory_bytes": "bytes", "disk_used_percent": "%", "device_utilization": "%"}

// GetNodeMetrics 返回节点和每张卡的指标曲线。
func (s *Server) GetNodeMetrics(w http.ResponseWriter, r *http.Request, name string, p api.GetNodeMetricsParams) {
	out, err := func() ([]api.MetricSeries, error) {
		minutes := clampMinutes(p.Minutes)
		if _, err := s.node(r.Context(), s.db, name); err != nil {
			return nil, err
		}
		if minutes > 60 {
			return s.storedSeries(r.Context(), nodeObj(name), minutes, nodeUnits)
		}
		since := time.Now().Add(-time.Duration(minutes) * time.Minute).Unix()
		out := []api.MetricSeries{}
		for _, m := range [][2]string{{"cpu_percent", "%"}, {"memory_bytes", "bytes"}, {"disk_used_percent", "%"}, {"rx_bytes_per_second", "bytes/秒"}, {"tx_bytes_per_second", "bytes/秒"}} {
			out = append(out, series(m[0], m[1], nil, s.metrics.points(nodeObj(name), m[0], since)))
		}
		devs, err := store.Many[Device](r.Context(), s.db, `SELECT * FROM devices WHERE node=$1 ORDER BY idx`, name)
		if err != nil {
			return nil, err
		}
		for _, d := range devs {
			l := map[string]string{"device": fmt.Sprintf("卡 %d", d.Index), "uuid": d.UUID}
			for _, m := range [][2]string{{"device_utilization", "%"}, {"device_memory_bytes", "bytes"}, {"device_temperature", "°C"}, {"device_power_watts", "W"}} {
				out = append(out, series(m[0], m[1], l, s.metrics.points("device/"+name+"/"+d.UUID, m[0], since)))
			}
		}
		return out, nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) storedSeries(ctx context.Context, object string, minutes int, units map[string]string) ([]api.MetricSeries, error) {
	// 最多约 500 个点。
	every := max(1, minutes/500)
	rows, err := s.db.Query(ctx, `SELECT metric, date_bin(make_interval(mins => $3), minute, 'epoch') AS t, avg(value) FROM metric_minutes
		WHERE object=$1 AND minute > now()-make_interval(mins => $2) GROUP BY metric, t ORDER BY metric, t`, object, minutes, every)
	if err != nil {
		return nil, err
	}
	out := []api.MetricSeries{}
	var name string
	var at time.Time
	var v float64
	_, err = pgx.ForEachRow(rows, []any{&name, &at, &v}, func() error {
		if len(out) == 0 || out[len(out)-1].Name != name {
			out = append(out, series(name, units[name], nil, nil))
		}
		x := &out[len(out)-1]
		x.Points = append(x.Points, []float64{float64(at.Unix()), v})
		return nil
	})
	return out, err
}

func average(p [][]float64) (float64, bool) {
	if len(p) == 0 {
		return 0, false
	}
	sum := 0.0
	for _, x := range p {
		sum += x[1]
	}
	return sum / float64(len(p)), true
}

// metricsLoop 每 5 秒更新“接近上限”，每分钟把汇总写库。
func (s *Server) metricsLoop(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	last := time.Now().Unix() / 60
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := s.updateNearLimit(ctx); err != nil && ctx.Err() == nil {
			slog.Error("更新“接近上限”失败", "err", err)
		}
		// 等 20 秒再汇总上一分钟，给网关和节点的上报留时间。
		if m := (time.Now().Unix() - 20) / 60; m > last {
			last = m
			if err := s.saveMinute(ctx, m-1); err != nil && ctx.Err() == nil {
				slog.Error("保存指标汇总失败", "err", err)
			}
			s.metrics.prune(time.Now())
		}
	}
}

func (s *Server) updateNearLimit(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, store.Timeout)
	defer cancel()
	w := &World{}
	if err := loadDeployments(ctx, s.db, w, ""); err != nil {
		return err
	}
	by := w.byDeployment()
	for _, d := range w.Deployments {
		reason := ""
		for _, r := range by[d.Name] {
			if r.State != api.ReplicaRunning || s.bench.busy(d.Name, r.ID) { // 压测本来就要压到上限，不告警
				continue
			}
			if x := s.metrics.nearLimit(memberKey(r.ID, 0), time.Now()); x != "" {
				reason = r.title() + x
				break
			}
		}
		if reason == d.NearLimit {
			continue
		}
		if _, err := s.db.Exec(ctx, `UPDATE deployments SET near_limit=$2 WHERE name=$1`, d.Name, reason); err != nil {
			return err
		}
		switch {
		case d.NearLimit == "":
			s.emit(ctx, api.LevelWarn, depObj(d.Name), "NearLimit", "接近上限："+reason+"。可以增加副本数")
		case reason == "":
			s.emit(ctx, api.LevelGood, depObj(d.Name), "NearLimitCleared", "负载已回到正常范围")
		}
	}
	return nil
}

func (s *Server) saveMinute(ctx context.Context, minute int64) error {
	ctx, cancel := context.WithTimeout(ctx, store.Timeout)
	defer cancel()
	w := &World{}
	if err := loadDeployments(ctx, s.db, w, ""); err != nil {
		return err
	}
	at := time.Unix(minute*60, 0)
	var rows [][]any
	put := func(o, m string, v float64) { rows = append(rows, []any{at, o, m, v}) }
	inMinute := func(p [][]float64) [][]float64 {
		return slices.DeleteFunc(p, func(x []float64) bool { return int64(x[0])/60 != minute })
	}
	by := w.byDeployment()
	for _, d := range w.Deployments {
		o := depObj(d.Name)
		s.metrics.mu.Lock()
		if t := s.metrics.traffic[o]; t != nil && t[minute%70].minute == minute {
			b := t[minute%70]
			put(o, "requests", float64(b.requests)/60)
			put(o, "errors", float64(b.errs))
			put(o, "load_tokens", float64(b.tokens)/60)
			if b.ttft != (hist{}) {
				put(o, "ttft", quantile(b.ttft[:], .95))
			}
		}
		s.metrics.mu.Unlock()
		for _, m := range []struct {
			name, metric string
			sum, rate    bool
			k            float64
		}{{"kv_usage", catalog.MetricKVUsage, false, false, 100}, {"waiting", catalog.MetricWaiting, true, false, 1}, {"running", catalog.MetricRunning, true, false, 1}, {"tokens", catalog.MetricGenerated, true, true, 1}} {
			total, n := 0.0, 0
			for _, r := range by[d.Name] {
				p := s.metrics.points("member/"+memberKey(r.ID, 0), m.metric, minute*60-step)
				if m.rate {
					p = rate(p)
				}
				if v, ok := average(inMinute(p)); ok {
					total, n = total+v*m.k, n+1
				}
			}
			if n > 0 {
				if !m.sum {
					total /= float64(n)
				}
				put(o, m.name, total)
			}
		}
	}
	devs := map[string][]string{}
	drows, err := s.db.Query(ctx, `SELECT node, uuid FROM devices`)
	if err != nil {
		return err
	}
	var node, uuid string
	if _, err := pgx.ForEachRow(drows, []any{&node, &uuid}, func() error { devs[node] = append(devs[node], uuid); return nil }); err != nil {
		return err
	}
	for n, us := range devs {
		for _, m := range []string{"cpu_percent", "memory_bytes", "disk_used_percent"} {
			if v, ok := average(inMinute(s.metrics.points(nodeObj(n), m, minute*60))); ok {
				put(nodeObj(n), m, v)
			}
		}
		sum, c := 0.0, 0
		for _, u := range us {
			if v, ok := average(inMinute(s.metrics.points("device/"+n+"/"+u, "device_utilization", minute*60))); ok {
				sum, c = sum+v, c+1
			}
		}
		if c > 0 {
			put(nodeObj(n), "device_utilization", sum/float64(c))
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM metric_minutes WHERE minute=$1`, at); err != nil {
			return err
		}
		_, err := tx.CopyFrom(ctx, pgx.Identifier{"metric_minutes"}, []string{"minute", "object", "metric", "value"}, pgx.CopyFromRows(rows))
		return err
	})
}

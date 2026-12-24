// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
)

const (
	sampleEvery  = 5 * time.Second
	statsEvery   = 15 * time.Second
	ringSize     = 720 // 一小时
	scrapeLimit  = 8 << 20
	scrapeTime   = 3 * time.Second
	ttftWindow   = 12 // 用最近一分钟的样本计算分位数
	rewindOnConn = 15 * time.Second
)

// metricsState 保存最近一小时的样本，断线后补报。
type metricsState struct {
	mu     sync.Mutex
	ring   []*pb.MetricsSample
	sent   int64 // 已发送的最后一个样本的时间
	last   *pb.MetricsSample
	engine map[memberKey]map[string]*dto.MetricFamily
}

func (s *metricsState) add(x *pb.MetricsSample, fams map[memberKey]map[string]*dto.MetricFamily) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ring = lastN(append(s.ring, x), ringSize)
	s.last, s.engine = x, fams
}

// rewind 在新连接建立时调用：断开前最后几条可能没有送到，重发一遍。
func (s *metricsState) rewind() {
	s.mu.Lock()
	s.sent -= rewindOnConn.Milliseconds()
	s.mu.Unlock()
}

// take 取出最多 n 个还没发送的样本，按时间顺序。
func (s *metricsState) take(n int) []*pb.MetricsSample {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.ring, func(x *pb.MetricsSample) bool { return x.UnixMs > s.sent })
	if i < 0 {
		return nil
	}
	out := slices.Clone(s.ring[i:min(i+n, len(s.ring))])
	s.sent = out[len(out)-1].UnixMs
	return out
}

type memberUsage struct {
	cpu float64
	mem int64
}

// sampleInterval 是采样间隔；节点上有副本在压测时每秒一次。
func (a *Agent) sampleInterval() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.manifest != nil && a.manifest.FastMetrics {
		return time.Second
	}
	return sampleEvery
}

func (a *Agent) metricsLoop(ctx context.Context) {
	every := sampleEvery
	t := time.NewTicker(every)
	defer t.Stop()
	usage := map[memberKey]memberUsage{}
	ttft := map[memberKey]*ttftTracker{}
	overBudget := map[string]time.Time{}
	var host hostCounters
	var statsAt time.Time
	for first := true; ; first = false {
		if !first { // 启动后立刻采一次：控制面等着平台外占用才往这里放副本
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
		if d := a.sampleInterval(); d != every {
			every = d
			t.Reset(every)
		}
		now := time.Now()
		x := &pb.MetricsSample{UnixMs: now.UnixMilli(), Node: host.sample(a.d.models())}
		a.inv.mu.Lock()
		failing := a.inv.failing
		a.inv.mu.Unlock()
		a.mu.Lock()
		ms := slices.Collect(maps.Values(a.members))
		a.mu.Unlock()
		own := map[string]bool{}
		for _, m := range ms {
			m.mu.Lock()
			own[m.container] = true
			m.mu.Unlock()
		}
		var gpu map[string]map[string]int64 // 容器 → 卡 → 显存
		if !failing {                       // 插件出错时由健康检查负责恢复，这里不再加重负担
			if m, err := a.plug.Metrics(ctx); err == nil {
				gpu = containerMemory(m.Processes)
				other := otherMemory(m.Processes, gpu, own)
				for _, d := range m.Devices {
					x.Devices = append(x.Devices, &pb.DeviceSample{Uuid: d.UUID, MemoryUsed: d.MemoryUsed, Utilization: d.Utilization, Temperature: d.Temperature, PowerWatts: d.PowerWatts, ClockMhz: d.ClockMHz, ThrottleReasons: d.ThrottleReasons, OtherMemory: other[d.UUID]})
				}
			} else if ctx.Err() == nil {
				slog.Warn("读取加速卡指标失败", "err", err)
			}
		}
		refresh := now.Sub(statsAt) >= statsEvery
		if refresh {
			statsAt = now
		}
		var mu sync.Mutex
		var wg sync.WaitGroup
		fams := map[memberKey]map[string]*dto.MetricFamily{}
		for _, m := range ms {
			m.mu.Lock()
			id, scraping := m.container, m.scraping
			m.mu.Unlock()
			if id == "" {
				continue
			}
			mem := gpu[id]
			m.checkBudget(mem, overBudget, now)
			wg.Go(func() {
				var f map[string]*dto.MetricFamily
				ok := false
				if scraping && m.engine.Metrics != nil && m.serves() {
					var err error
					if f, err = m.scrape(ctx); err != nil {
						slog.Debug("抓取引擎指标失败", "member", m.key, "err", err)
					}
					ok = err == nil
				}
				var u memberUsage
				var uerr error
				if refresh {
					u, uerr = a.dk.usage(ctx, id)
				}
				mu.Lock()
				defer mu.Unlock()
				if refresh && uerr == nil {
					usage[m.key] = u
				}
				s := &pb.MemberSample{ReplicaId: m.key.Replica, Rank: m.key.Rank, CpuPercent: usage[m.key].cpu, MemoryBytes: usage[m.key].mem}
				if ok {
					if ttft[m.key] == nil {
						ttft[m.key] = &ttftTracker{}
					}
					s.Values = engineValues(f, m.engine.Metrics.Map, ttft[m.key])
					fams[m.key] = f
				}
				if scraping {
					m.observeMetrics(ok, s.Values)
				}
				if len(mem) > 0 {
					if s.Values == nil {
						s.Values = map[string]float64{}
					}
					for _, n := range mem {
						s.Values[deviceMemory] += float64(n)
					}
				}
				x.Members = append(x.Members, s)
			})
		}
		wg.Wait()
		live := map[memberKey]bool{}
		for _, m := range ms {
			live[m.key] = true
		}
		maps.DeleteFunc(usage, func(k memberKey, _ memberUsage) bool { return !live[k] })
		maps.DeleteFunc(ttft, func(k memberKey, _ *ttftTracker) bool { return !live[k] })
		a.mx.add(x, fams)
	}
}

func (m *member) scrape(ctx context.Context) (map[string]*dto.MetricFamily, error) {
	ctx, cancel := context.WithTimeout(ctx, scrapeTime)
	defer cancel()
	p := m.engine.Metrics.Path
	if p == "" {
		p = "/metrics"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.endpoint()+p, nil)
	if err != nil {
		return nil, err
	}
	st, _ := m.a.st.member(m.key)
	req.Header.Set("Authorization", "Bearer "+st.EngineKey)
	resp, err := engineClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(resp.Status)
	}
	tp := expfmt.NewTextParser(model.UTF8Validation)
	return tp.TextToMetricFamilies(io.LimitReader(resp.Body, scrapeLimit))
}

func metricValue(m *dto.Metric) float64 {
	switch {
	case m.Gauge != nil:
		return m.Gauge.GetValue()
	case m.Counter != nil:
		return m.Counter.GetValue()
	case m.Untyped != nil:
		return m.Untyped.GetValue()
	}
	return 0
}

// engineValues 按引擎版本的 metrics.map 换算成统一指标。同名的多条序列相加（使用率取最大值）。
func engineValues(f map[string]*dto.MetricFamily, names map[string]string, t *ttftTracker) map[string]float64 {
	out := map[string]float64{}
	for k, n := range names {
		fam := f[n]
		if fam == nil {
			continue
		}
		if k == catalog.MetricTTFT {
			if p50, p95, ok := t.add(fam); ok {
				out["ttft_p50"], out["ttft_p95"] = p50, p95
			}
			continue
		}
		v := 0.0
		for _, m := range fam.Metric {
			if k == catalog.MetricKVUsage {
				v = max(v, metricValue(m))
			} else {
				v += metricValue(m)
			}
		}
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			out[k] = v
		}
	}
	return out
}

// ttftTracker 用直方图在最近一分钟的增量计算分位数。
type ttftTracker struct{ hist []map[float64]float64 }

func (t *ttftTracker) add(f *dto.MetricFamily) (p50, p95 float64, ok bool) {
	cur := map[float64]float64{}
	for _, m := range f.Metric {
		for _, b := range m.GetHistogram().GetBucket() {
			cur[b.GetUpperBound()] += float64(b.GetCumulativeCount())
		}
	}
	t.hist = lastN(append(t.hist, cur), ttftWindow+1)
	base := t.hist[0]
	bounds := slices.Sorted(maps.Keys(cur))
	if len(bounds) == 0 {
		return 0, 0, false
	}
	count := func(b float64) float64 { return cur[b] - base[b] }
	total := count(bounds[len(bounds)-1])
	if total < 0 { // 引擎重启过
		t.hist = t.hist[len(t.hist)-1:]
		return 0, 0, false
	}
	if total == 0 {
		return 0, 0, false
	}
	q := func(p float64) float64 {
		want, lo, below := p*total, 0.0, 0.0
		for _, b := range bounds {
			if c := count(b); c >= want {
				if math.IsInf(b, 1) || c == below {
					return lo
				}
				return lo + (b-lo)*(want-below)/(c-below)
			} else {
				below = c
			}
			lo = b
		}
		return lo
	}
	return q(.5), q(.95), true
}

// usage 读取容器的 CPU（占单核的百分比）和内存。
func (d *docker) usage(ctx context.Context, id string) (memberUsage, error) {
	ctx, cancel := quick(ctx)
	defer cancel()
	r, err := d.c.ContainerStats(ctx, id, client.ContainerStatsOptions{IncludePreviousSample: true})
	if err != nil {
		return memberUsage{}, err
	}
	defer func() { _ = r.Body.Close() }()
	var s container.StatsResponse
	if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
		return memberUsage{}, err
	}
	var u memberUsage
	if dt := s.Read.Sub(s.PreRead); dt > 0 && !s.PreRead.IsZero() {
		u.cpu = float64(s.CPUStats.CPUUsage.TotalUsage-s.PreCPUStats.CPUUsage.TotalUsage) / float64(dt.Nanoseconds()) * 100
	}
	u.mem = int64(s.MemoryStats.Usage - min(s.MemoryStats.Usage, s.MemoryStats.Stats["inactive_file"])) //nolint:gosec // 内存不会超过 int64
	return u, nil
}

// hostCounters 由累计值算出速率。
type hostCounters struct {
	at        time.Time
	busy, all float64
	rx, tx    float64
}

func (h *hostCounters) sample(dir string) *pb.NodeSample {
	s := &pb.NodeSample{}
	total, free, err := diskUsage(dir)
	if err == nil {
		s.DiskTotal, s.DiskUsed = total, total-free
	}
	mem := func(k string) int64 {
		f := strings.Fields(procField(filepath.Join(hostProc(), "meminfo"), k))
		if len(f) == 0 {
			return 0
		}
		n, _ := strconv.ParseInt(f[0], 10, 64)
		return n << 10
	}
	s.MemoryUsed = mem("MemTotal") - mem("MemAvailable")
	line, _, _ := strings.Cut(readTrim(filepath.Join(hostProc(), "stat")), "\n")
	var busy, all float64
	for i, f := range strings.Fields(line) {
		if i == 0 || i > 8 {
			continue
		}
		v, _ := strconv.ParseFloat(f, 64)
		all += v
		if i != 4 && i != 5 { // idle、iowait
			busy += v
		}
	}
	var rx, tx float64
	// /host/proc/net 指向读取者自己的网络命名空间；节点代理用主机网络，直接读 /proc/net 即可。
	for _, l := range strings.Split(readTrim("/proc/net/dev"), "\n") {
		n, v, ok := strings.Cut(l, ":")
		f := strings.Fields(v)
		if !ok || len(f) < 9 || virtualNIC.MatchString(strings.TrimSpace(n)) {
			continue
		}
		r, _ := strconv.ParseFloat(f[0], 64)
		t, _ := strconv.ParseFloat(f[8], 64)
		rx, tx = rx+r, tx+t
	}
	now := time.Now()
	if dt := now.Sub(h.at).Seconds(); !h.at.IsZero() && dt > 0 {
		if all > h.all {
			s.CpuPercent = (busy - h.busy) / (all - h.all) * 100
		}
		s.RxBytesPerSecond, s.TxBytesPerSecond = max(0, (rx-h.rx)/dt), max(0, (tx-h.tx)/dt)
	}
	h.at, h.busy, h.all, h.rx, h.tx = now, busy, all, rx, tx
	return s
}

// serveMetrics 提供 Prometheus 端点。令牌由控制面下发，没有收到之前拒绝抓取。
func (a *Agent) serveMetrics(ctx context.Context) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		token := ""
		if a.manifest != nil {
			token = a.manifest.MetricsToken
		}
		a.mu.Unlock()
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "需要指标令牌", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", string(expfmt.NewFormat(expfmt.TypeTextPlain)))
		for _, f := range a.gather() {
			if _, err := expfmt.MetricFamilyToText(w, f); err != nil {
				return
			}
		}
	})
	srv := &http.Server{Addr: a.opt.MetricsListen, Handler: mux, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	for ctx.Err() == nil {
		if err := srv.ListenAndServe(); errors.Is(err, http.ErrServerClosed) {
			return
		} else if err != nil {
			a.event(api.LevelWarn, "", "MetricsPortBusy", fmt.Sprintf("指标端口 %s 无法监听，Prometheus 暂时抓取不到：%v", a.opt.MetricsListen, err))
		}
		select {
		case <-ctx.Done():
		case <-time.After(30 * time.Second):
		}
	}
}

type labelSet []*dto.LabelPair

func lbl(kv ...string) labelSet {
	var out labelSet
	for p := range slices.Chunk(kv, 2) {
		out = append(out, &dto.LabelPair{Name: &p[0], Value: &p[1]})
	}
	return out
}

// gather 汇总设备、节点、副本和引擎指标。引擎原有的指标保留名字，加上部署、副本、成员标签。
func (a *Agent) gather() []*dto.MetricFamily {
	fams := map[string]*dto.MetricFamily{}
	gauge := func(name, help string, v float64, l labelSet) {
		f := fams[name]
		if f == nil {
			f = &dto.MetricFamily{Name: &name, Help: &help, Type: dto.MetricType_GAUGE.Enum()}
			fams[name] = f
		}
		f.Metric = append(f.Metric, &dto.Metric{Label: l, Gauge: &dto.Gauge{Value: &v}})
	}
	a.mx.mu.Lock()
	x, engine := a.mx.last, a.mx.engine
	a.mx.mu.Unlock()
	_, devs := a.inv.snapshot()
	for _, d := range devs {
		h := 0.0
		if d.Health == "healthy" {
			h = 1
		}
		gauge("yaihub_device_healthy", "加速卡是否正常", h, lbl("uuid", d.Uuid, "index", strconv.Itoa(d.Index), "model", d.Model, "health", string(d.Health)))
	}
	if x == nil {
		return sortFamilies(fams)
	}
	for _, d := range x.Devices {
		l := lbl("uuid", d.Uuid)
		gauge("yaihub_device_memory_used_bytes", "显存使用", float64(d.MemoryUsed), l)
		gauge("yaihub_device_utilization_percent", "算力利用率", d.Utilization, l)
		gauge("yaihub_device_temperature_celsius", "温度", d.Temperature, l)
		gauge("yaihub_device_power_watts", "功耗", d.PowerWatts, l)
		gauge("yaihub_device_clock_mhz", "时钟频率", d.ClockMhz, l)
	}
	n := x.Node
	gauge("yaihub_node_cpu_percent", "节点 CPU 使用率", n.CpuPercent, nil)
	gauge("yaihub_node_memory_used_bytes", "节点内存使用", float64(n.MemoryUsed), nil)
	gauge("yaihub_node_disk_used_bytes", "模型缓存磁盘使用", float64(n.DiskUsed), nil)
	gauge("yaihub_node_disk_total_bytes", "模型缓存磁盘容量", float64(n.DiskTotal), nil)
	gauge("yaihub_node_network_receive_bytes_per_second", "网卡接收速率", n.RxBytesPerSecond, nil)
	gauge("yaihub_node_network_transmit_bytes_per_second", "网卡发送速率", n.TxBytesPerSecond, nil)
	a.mu.Lock()
	ms := maps.Clone(a.members)
	a.mu.Unlock()
	for _, s := range x.Members {
		k := memberKey{s.ReplicaId, s.Rank}
		m := ms[k]
		if m == nil {
			continue
		}
		d := m.desired()
		base := []string{"deployment", d.Deployment, "replica", strconv.Itoa(int(d.ReplicaIndex)), "member", strconv.Itoa(int(k.Rank))}
		r := m.report()
		up := 0.0
		if r.State == "running" {
			up = 1
		}
		gauge("yaihub_member_running", "成员是否在正常服务", up, lbl(append(slices.Clone(base), "state", r.State)...))
		gauge("yaihub_member_attempts", "启动次数", float64(r.Attempt), lbl(base...))
		gauge("yaihub_member_cpu_percent", "容器 CPU，100 表示一个核", s.CpuPercent, lbl(base...))
		gauge("yaihub_member_memory_bytes", "容器内存", float64(s.MemoryBytes), lbl(base...))
		if b := m.budget(); b > 0 {
			gauge("yaihub_member_memory_budget_bytes", "显存预算", float64(b), lbl(base...))
		}
		for name, v := range s.Values {
			if name == deviceMemory {
				gauge("yaihub_member_device_memory_bytes", "容器实际占用的显存", v, lbl(base...))
				continue
			}
			gauge("yaihub_engine_"+name, "统一后的引擎指标", v, lbl(base...))
		}
		for name, f := range engine[k] {
			dst := fams[name]
			if dst == nil {
				dst = &dto.MetricFamily{Name: f.Name, Help: f.Help, Type: f.Type}
				fams[name] = dst
			}
			if dst.GetType() != f.GetType() {
				continue
			}
			for _, x := range f.Metric {
				own := slices.DeleteFunc(slices.Clone(x.Label), func(p *dto.LabelPair) bool {
					return slices.Contains([]string{"deployment", "replica", "member"}, p.GetName())
				})
				dst.Metric = append(dst.Metric, &dto.Metric{Label: append(lbl(base...), own...), Gauge: x.Gauge, Counter: x.Counter, Untyped: x.Untyped, Histogram: x.Histogram, Summary: x.Summary})
			}
		}
	}
	return sortFamilies(fams)
}

func sortFamilies(m map[string]*dto.MetricFamily) []*dto.MetricFamily {
	var out []*dto.MetricFamily
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, m[k])
	}
	return out
}

// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"math"
	"slices"
	"sync"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/bench"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
)

// benchRecorder 在压测期间记下 1 秒粒度的引擎、设备、网关指标。只收和这次压测有关的对象。
type benchRecorder struct {
	mu      sync.Mutex
	members map[string]string // 副本/成员 → 显示名
	devices map[string]string // 节点/UUID → 显示名
	client  string            // 运行压测容器的节点
	series  []*benchSeries
}

type benchSeries struct {
	name, unit, label, object string
	counter                   bool // 累计值，显示时换成每秒速率
	points                    map[int64]float64
}

func newBenchRecorder() *benchRecorder {
	return &benchRecorder{members: map[string]string{}, devices: map[string]string{}}
}

func (r *benchRecorder) put(name, unit, label, object string, counter bool, at int64, v float64) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	i := slices.IndexFunc(r.series, func(s *benchSeries) bool { return s.name == name && s.object == object })
	if i < 0 {
		i = len(r.series)
		r.series = append(r.series, &benchSeries{name: name, unit: unit, label: label, object: object, counter: counter, points: map[int64]float64{}})
	}
	r.series[i].points[at] = v
}

// sample 收下节点上报的一个样本，由 metricStore.ingest 调用。
func (r *benchRecorder) sample(node string, s *pb.MetricsSample) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := s.UnixMs / 1000
	for _, d := range s.Devices {
		k := node + "/" + d.Uuid
		if l, ok := r.devices[k]; ok {
			r.put("device_utilization", "%", l, k, false, t, d.Utilization)
			r.put("device_memory_bytes", "bytes", l, k, false, t, float64(d.MemoryUsed))
			r.put("device_temperature", "°C", l, k, false, t, d.Temperature)
			r.put("device_power_watts", "W", l, k, false, t, d.PowerWatts)
		}
	}
	for _, x := range s.Members {
		k := memberKey(x.ReplicaId, x.Rank)
		l, ok := r.members[k]
		if !ok {
			continue
		}
		for _, m := range []struct {
			key, name, unit string
			k               float64
			counter         bool
		}{{catalog.MetricKVUsage, "kv_usage", "%", 100, false}, {catalog.MetricWaiting, "waiting", "个", 1, false}, {catalog.MetricRunning, "running", "个", 1, false},
			{catalog.MetricGenerated, "tokens", "token/秒", 1, true}, {catalog.MetricPreemptions, "preemptions", "次/秒", 1, true}} {
			if v, ok := x.Values[m.key]; ok {
				r.put(m.name, m.unit, l, k, m.counter, t, v*m.k)
			}
		}
	}
	if n := s.Node; n != nil && node == r.client {
		r.put("client_cpu", "%", "压测机 "+node, node, false, t, n.CpuPercent)
	}
}

// requests 把工具给出的逐请求计时换成每秒的曲线。
func (r *benchRecorder) requests(res *bench.Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, sum, first := map[int64]float64{}, map[int64]float64{}, map[int64]float64{}
	lo, hi := int64(math.MaxInt64), int64(0)
	for _, x := range res.Records {
		if x.Start < 1e9 || x.Cut || x.Error != "" {
			continue
		}
		end := int64(x.Start + x.Latency)
		n[end]++
		lo, hi = min(lo, int64(x.Start)), max(hi, end)
		if x.TTFT > 0 {
			at := int64(x.Start + x.TTFT)
			sum[at] += x.TTFT * 1000
			first[at]++
		}
	}
	for t := lo; t <= hi; t++ {
		r.put("bench_requests", "次/秒", "压测工具", "tool", false, t, n[t])
		if first[t] > 0 {
			r.put("bench_ttft", "ms", "压测工具", "tool", false, t, sum[t]/first[t])
		}
	}
}

// signals 汇总一段时间里引擎和设备的情况。
func (r *benchRecorder) signals(from, to int64) (s bench.Signals, clientCPU float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	util, cpu, nu, nc := 0.0, 0.0, 0.0, 0.0
	var early, late, ne, nl float64
	for _, x := range r.series {
		lo, hi, seen := 0.0, 0.0, false
		for t, v := range x.points {
			if t < from || t > to {
				continue
			}
			if !seen {
				lo, hi, seen = v, v, true
			}
			lo, hi = min(lo, v), max(hi, v)
			switch x.name {
			case "device_utilization":
				util, nu = util+v, nu+1
			case "client_cpu":
				cpu, nc = cpu+v, nc+1
			case "waiting":
				switch third := (to - from) / 3; {
				case t < from+third:
					early, ne = early+v, ne+1
				case t > to-third:
					late, nl = late+v, nl+1
				}
			}
		}
		if !seen {
			continue
		}
		switch x.name {
		case "kv_usage":
			s.Known, s.KV = true, max(s.KV, hi)
		case "waiting":
			s.Known, s.Waiting = true, max(s.Waiting, hi)
		case "preemptions":
			s.Preemptions += hi - lo
		}
	}
	if nu > 0 {
		s.Util = util / nu
	}
	if nc > 0 {
		clientCPU = cpu / nc
	}
	s.WaitingGrowing = ne > 0 && nl > 0 && late/nl > 1 && late/nl > 1.2*early/ne
	return s, clientCPU
}

// timeline 输出全部曲线。
func (r *benchRecorder) timeline() []api.MetricSeries {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []api.MetricSeries{}
	for _, x := range r.series {
		p := make([][]float64, 0, len(x.points))
		for t, v := range x.points {
			p = append(p, []float64{float64(t), v})
		}
		slices.SortFunc(p, func(a, b []float64) int { return int(a[0] - b[0]) })
		if x.counter {
			p = rate(p)
		}
		for _, v := range p {
			v[1] = math.Round(v[1]*100) / 100
		}
		out = append(out, series(x.name, x.unit, map[string]string{"object": x.label}, p))
	}
	return out
}

// ---------- 接到 metricStore ----------

func (m *metricStore) tap(r *benchRecorder) (stop func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.taps = append(m.taps, r)
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.taps = slices.DeleteFunc(m.taps, func(x *benchRecorder) bool { return x == r })
	}
}

func (b *minuteStat) load(u api.CapacityUnit) float64 {
	if u == api.UnitRequests {
		return float64(b.requests) / 60
	}
	return float64(b.tokens) / 60
}

// load 是最近几个整分钟的平均负载。
func (m *metricStore) load(object string, u api.CapacityUnit, minutes int64) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.traffic[object]
	if t == nil {
		return 0
	}
	now, sum := time.Now().Unix()/60, 0.0
	for i := now - minutes; i < now; i++ {
		if b := &t[i%70]; b.minute == i {
			sum += b.load(u)
		}
	}
	return sum / float64(minutes)
}

// loadSeries 是每分钟的负载，没有请求的分钟是 0。
func (m *metricStore) loadSeries(object string, u api.CapacityUnit, minutes int) [][]float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.traffic[object]
	now := time.Now().Unix() / 60
	var out [][]float64
	for i := now - int64(min(minutes, 60)); i < now; i++ {
		v := 0.0
		if t != nil && t[i%70].minute == i {
			v = t[i%70].load(u)
		}
		out = append(out, []float64{float64(i * 60), v})
	}
	return out
}

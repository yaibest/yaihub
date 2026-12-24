// SPDX-License-Identifier: Apache-2.0

// Package bench 是压测里不依赖数据库和 Docker 的部分：解析工具输出、按设计 11 的“指标口径”重算、决定下一档负载。
package bench

import (
	"math"
	"slices"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// Record 是一个请求的计时，秒。节点代理从工具输出里取出来，汇总都在控制面做。
type Record struct {
	Start   float64 `json:"s,omitempty"` // 开始时间；0 表示工具没有给出
	TTFT    float64 `json:"t,omitempty"` // 首 token 或首段音频；0 表示没有流式返回
	Latency float64 `json:"l,omitempty"`
	In      int     `json:"i,omitempty"`
	Out     int     `json:"o,omitempty"`
	Audio   float64 `json:"a,omitempty"` // 音频时长：识别是输入的，合成是输出的
	Error   string  `json:"e,omitempty"`
	Cut     bool    `json:"c,omitempty"` // 到时间时还没完成；Latency 是已经等了多久
}

// Result 是一次运行的全部请求。
type Result struct {
	Seconds float64  `json:"seconds"`
	Records []Record `json:"records"`
	Command string   `json:"command,omitempty"` // 实际执行的命令，不含密钥
	Target  string   `json:"target,omitempty"`  // 准备时选出的网关地址
}

// tpot 是输出 token 间隔，毫秒；少于两个 token 时没有意义。
func (r *Record) tpot() (float64, bool) {
	if r.Out < 2 || r.TTFT <= 0 {
		return 0, false
	}
	return max(0, r.Latency-r.TTFT) / float64(r.Out-1) * 1000, true
}

// value 取出一个 SLO 指标；没有这个值时返回 false。
func (r *Record) value(m api.SloMetric) (float64, bool) {
	switch m {
	case api.SloTtft:
		if r.TTFT <= 0 && r.Cut {
			return r.Latency * 1000, true
		}
		return r.TTFT * 1000, r.TTFT > 0
	case api.SloTpot:
		return r.tpot()
	case api.SloLatency:
		return r.Latency * 1000, true
	case api.SloRtf:
		if r.Audio <= 0 {
			return 0, false
		}
		return r.Latency / r.Audio, true
	}
	return 0, false
}

// Share 是达标要求的请求比例，对应“P95 不超过目标”。
const Share = 0.95

// Summarize 重算一档的指标。出错的请求计入 SLO 的分母。
// 到时间没完成的请求不算结果，除非它等首 token 的时间已经超出目标：否则引擎越慢，成绩反而越好看。
func Summarize(res *Result, slo []api.SloTarget) api.BenchmarkLevel {
	var l api.BenchmarkLevel
	var ttft, tpot, lat, rtf []float64
	var in, out, good, judged int
	fail := map[api.SloMetric]int{}
	seen := map[string]bool{}
	for i := range res.Records {
		r := &res.Records[i]
		if r.Cut {
			late := false
			for _, t := range slo {
				v, ok := r.value(t.Metric)
				if (t.Metric == api.SloTtft || t.Metric == api.SloLatency) && ok && v > t.Max {
					fail[t.Metric]++
					late = true
				}
			}
			if late {
				judged++
			}
			continue
		}
		judged++
		l.Requests++
		if r.Error != "" {
			l.Errors++
			for _, t := range slo {
				fail[t.Metric]++
			}
			if !seen[r.Error] && len(l.ErrorSamples) < 3 {
				seen[r.Error] = true
				l.ErrorSamples = append(l.ErrorSamples, r.Error)
			}
			continue
		}
		in, out = in+r.In, out+r.Out
		lat = append(lat, r.Latency*1000)
		if r.TTFT > 0 {
			ttft = append(ttft, r.TTFT*1000)
		}
		if v, ok := r.tpot(); ok {
			tpot = append(tpot, v)
		}
		if v, ok := r.value(api.SloRtf); ok {
			rtf = append(rtf, v)
		}
		ok := true
		for _, t := range slo {
			if v, has := r.value(t.Metric); has && v > t.Max {
				fail[t.Metric]++
				ok = false
			}
		}
		if ok {
			good++
		}
	}
	l.Seconds = res.Seconds
	if l.Seconds > 0 {
		l.RequestRate = float64(len(lat)) / l.Seconds
		l.OutputTokenRate = float64(out) / l.Seconds
		l.TokenRate = float64(in+out) / l.Seconds
		l.Goodput = float64(good) / l.Seconds
	}
	l.Ttft, l.Tpot, l.Latency, l.Rtf = percentiles(ttft), percentiles(tpot), percentiles(lat), percentiles(rtf)
	if judged > 0 {
		l.SloShare = float64(good) / float64(judged)
	}
	l.MeetsSlo = len(lat) > 0
	for _, n := range fail {
		if float64(judged-n) < Share*float64(judged) {
			l.MeetsSlo = false
		}
	}
	return l
}

func percentiles(v []float64) api.Percentiles {
	if len(v) == 0 {
		return api.Percentiles{}
	}
	slices.Sort(v)
	at := func(q float64) float64 { // 最近秩
		return v[min(len(v)-1, max(0, int(math.Ceil(q*float64(len(v))))-1))]
	}
	return api.Percentiles{P50: at(.5), P90: at(.9), P95: at(.95), P99: at(.99)}
}

// DefaultSLO 是设计 11 里各模型类型的默认目标。
func DefaultSLO(kind string) []api.SloTarget {
	switch kind {
	case "asr":
		return []api.SloTarget{{Metric: api.SloRtf, Max: 0.5}}
	case "tts":
		return []api.SloTarget{{Metric: api.SloTtft, Max: 500}}
	case "embedding", "rerank":
		return []api.SloTarget{{Metric: api.SloLatency, Max: 200}}
	}
	return []api.SloTarget{{Metric: api.SloTtft, Max: 800}, {Metric: api.SloTpot, Max: 60}}
}

// Metrics 是各模型类型可以用作目标的指标。
func Metrics(kind string) []api.SloMetric {
	switch kind {
	case "asr":
		return []api.SloMetric{api.SloRtf, api.SloTtft, api.SloLatency}
	case "tts":
		return []api.SloMetric{api.SloTtft, api.SloRtf, api.SloLatency}
	case "embedding", "rerank":
		return []api.SloMetric{api.SloLatency}
	}
	return []api.SloMetric{api.SloTtft, api.SloTpot, api.SloLatency}
}

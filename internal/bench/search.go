// SPDX-License-Identifier: Apache-2.0

package bench

import (
	"math"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

const (
	gain      = 0.05 // 吞吐至少再涨这么多才算“还在上升”
	refines   = 2    // 找到上限所在的区间后再细分几次
	tolerance = 0.10 // 复测差距超过这个比例就算不稳定
)

// Throughput 是比较各档用的吞吐：有 token 数用 token，语音等没有 token 数的用请求数。
func Throughput(l *api.BenchmarkLevel) float64 {
	if l.TokenRate > 0 {
		return l.TokenRate
	}
	return l.RequestRate
}

// best 返回达标的档位里吞吐最高的一个；一样时取负载低的。复测的档位不参与。
func best(done []api.BenchmarkLevel, below float64) int {
	b := -1
	for i := range done {
		l := &done[i]
		if !l.MeetsSlo || l.Phase == api.LevelVerify || l.Load >= below {
			continue
		}
		if b < 0 || Throughput(l) > Throughput(&done[b]) || (Throughput(l) == Throughput(&done[b]) && l.Load < done[b].Load) {
			b = i
		}
	}
	return b
}

// rising 判断最后一档是否达标，并且吞吐比之前都高出一截。
func rising(ramp []api.BenchmarkLevel) bool {
	last := &ramp[len(ramp)-1]
	if !last.MeetsSlo {
		return false
	}
	for i := range ramp[:len(ramp)-1] {
		if Throughput(last) < Throughput(&ramp[i])*(1+gain) {
			return false
		}
	}
	return true
}

func ramps(done []api.BenchmarkLevel) []api.BenchmarkLevel {
	n := 0
	for n < len(done) && done[n].Phase == api.LevelRamp {
		n++
	}
	return done[:n]
}

// Next 决定自动找上限时的下一档：并发从 1 开始翻倍，直到不达标或吞吐不再上升；
// 再在区间里细分；最后把最好的一档复测一次。ok 为假表示已经结束。
func Next(done []api.BenchmarkLevel, limit int) (load float64, phase api.BenchmarkLevelPhase, ok bool) {
	ramp := ramps(done)
	if len(ramp) == 0 {
		return 1, api.LevelRamp, true
	}
	last := ramp[len(ramp)-1]
	if len(ramp) == len(done) && rising(ramp) && last.Load < float64(limit) {
		return math.Min(last.Load*2, float64(limit)), api.LevelRamp, true
	}
	b := best(done, math.Inf(1))
	if b < 0 {
		return 0, "", false
	}
	n, hi := 0, math.Inf(1)
	for i := range done {
		switch done[i].Phase {
		case api.LevelVerify:
			return 0, "", false
		case api.LevelRefine:
			n++
		}
		if done[i].Load > done[b].Load {
			hi = math.Min(hi, done[i].Load)
		}
	}
	if gap := hi - done[b].Load; n < refines && !math.IsInf(hi, 1) && gap > math.Max(1, done[b].Load/8) {
		return done[b].Load + math.Floor(gap/2), api.LevelRefine, true
	}
	return done[b].Load, api.LevelVerify, true
}

// Safe 从全部档位得出安全容量；没有一档达标时下标是 -1。
func Safe(done []api.BenchmarkLevel) (int, api.Capacity) {
	b := best(done, math.Inf(1))
	if b < 0 {
		return -1, api.Capacity{}
	}
	pick, again := &done[b], -1
	for i := range done {
		if done[i].Phase == api.LevelVerify {
			again = i
		}
	}
	unstable := false
	if again >= 0 {
		v := &done[again]
		x, y := Throughput(pick), Throughput(v)
		unstable = !v.MeetsSlo || math.Abs(x-y) > tolerance*math.Max(x, y)
		switch {
		case !v.MeetsSlo: // 复测没达标，退到更低的一档
			if low := best(done, pick.Load); low >= 0 {
				b, pick = low, &done[low]
			}
		case y < x: // 取保守的一次
			b, pick = again, v
		}
	}
	c := api.Capacity{RequestRate: pick.RequestRate, TokenRate: pick.TokenRate, OutputTokenRate: pick.OutputTokenRate, Concurrency: pick.Load, Unstable: unstable}
	top := true
	for i := range done {
		top = top && done[i].Load <= pick.Load
	}
	c.LowerBound = top && !unstable
	if ramp := ramps(done); len(ramp) > 0 && !rising(ramp) {
		c.LowerBound = false
	}
	return b, c
}

// Signals 是一档期间引擎和设备的情况。
type Signals struct {
	Known          bool // 采集到了引擎指标
	KV, Util       float64
	Waiting        float64
	Preemptions    float64
	WaitingGrowing bool
}

// Bottleneck 按设计 11 的表判断瓶颈。over 是超出安全容量的那一档的情况；met 表示那一档仍然达标。
func Bottleneck(s Signals, met bool) api.Bottleneck {
	switch {
	case s.KV >= 95 && (s.WaitingGrowing || s.Waiting > 0 || s.Preemptions > 0):
		return api.Bottleneck{Kind: api.BottleneckMemory, Title: "显存放不下更多并发", Suggestion: "减小最大上下文、换量化模型，或增加每副本卡数"}
	case s.Util >= 90:
		return api.Bottleneck{Kind: api.BottleneckCompute, Title: "算力饱和", Suggestion: "增加副本"}
	case met:
		return api.Bottleneck{Kind: api.BottleneckNone, Title: "还没有压到上限", Suggestion: "用更高的负载再压一次，才能知道真正的上限"}
	case !s.Known:
		return api.Bottleneck{Kind: api.BottleneckConfig, Title: "没有采集到引擎指标，无法判断瓶颈", Suggestion: "确认引擎版本声明了指标，并检查节点代理是否正常上报"}
	}
	return api.Bottleneck{Kind: api.BottleneckConfig, Title: "显存和算力都没用满，却已经压不上去", Suggestion: "检查引擎的批处理参数、节点之间的网络和压测机的负载"}
}

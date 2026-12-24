// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"math"
	"strings"
	"testing"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// profiled 部署一个 want 个副本的部署，并给它的配置配上单副本 per token/秒的档案。
func profiled(t *testing.T, want, devices int, per float64, cards ...int) (*sim, *Deployment, []profileRow) {
	s := newSim(t, cards...)
	d := s.deploy("a", want, devices)
	s.run(4)
	dev := ""
	for _, r := range s.w.Replicas {
		dev = deviceKey(s.w, r)
	}
	return s, d, []profileRow{{ID: "p1", Config: configKey(d.Revisions[1]), Device: dev, Shape: "合成 1024 → 256", Doc: api.CapacityProfile{Deployment: "a", Engine: engineName(d.Revisions[1]), Capacity: api.Capacity{TokenRate: per, RequestRate: per / 100}}}}
}

func TestConfigKey(t *testing.T) {
	base := func() *Revision {
		r := rev("a", 1, 2)
		r.Image = "img@sha256:1"
		r.Spec.Engine, r.Spec.EngineVersion = "vllm", "v1"
		r.Spec.Args, r.Spec.Env = []string{"--max-model-len=4096"}, map[string]string{"OMP_NUM_THREADS": "4", "HF_TOKEN": "x", "HTTP_PROXY": "http://a", "VLLM_PORT": "1"}
		return r
	}
	want := configKey(base())
	for name, c := range map[string]struct {
		edit func(*Revision)
		same bool
	}{
		"修订号": {func(r *Revision) { r.Number, r.Deployment = 9, "b" }, true},
		"端口、密钥、代理": {func(r *Revision) {
			r.Spec.Env = map[string]string{"OMP_NUM_THREADS": "4", "HF_TOKEN": "y", "HTTP_PROXY": "http://b", "VLLM_PORT": "2"}
		}, true},
		"启动参数":  {func(r *Revision) { r.Spec.Args = []string{"--max-model-len=8192"} }, false},
		"环境变量":  {func(r *Revision) { r.Spec.Env["OMP_NUM_THREADS"] = "8" }, false},
		"镜像":    {func(r *Revision) { r.Image = "img@sha256:2" }, false},
		"引擎版本":  {func(r *Revision) { r.Spec.EngineVersion = "v2" }, false},
		"模型版本":  {func(r *Revision) { r.Spec.Model.Revision = "abc" }, false},
		"每副本卡数": {func(r *Revision) { r.Spec.Resources.Devices = 4 }, false},
	} {
		r := base()
		c.edit(r)
		if got := configKey(r) == want; got != c.same {
			t.Errorf("改%s后键相同=%v，应为 %v", name, got, c.same)
		}
	}
}

func TestProfileExpires(t *testing.T) {
	s, d, rows := profiled(t, 1, 2, 1000, 8)
	if v := rows[0].view(inUse(s.w), d.Revisions[1]); v.Expired {
		t.Fatalf("没变就过期了：%s", v.ExpiredReason)
	}
	// 更新参数后，旧副本还在时档案仍有效；换完才过期。
	s.update(d, 2)
	d.Revisions[2].Spec.Args = []string{"--x=1"}
	if rows[0].view(inUse(s.w), d.Revisions[2]).Expired {
		t.Fatal("旧副本还在用这组配置，不应过期")
	}
	s.run(20)
	delete(d.Revisions, 1)
	if v := rows[0].view(inUse(s.w), d.Revisions[2]); !v.Expired || !strings.Contains(v.ExpiredReason, "--x=1") {
		t.Fatalf("换完后应该过期并说明原因：%+v", v)
	}
	// 换了卡型号。
	s, d, rows = profiled(t, 1, 1, 1000, 8)
	rows[0].Device = "NVIDIA A100 × 1"
	if v := rows[0].view(inUse(s.w), d.Revisions[1]); !v.Expired || !strings.Contains(v.ExpiredReason, "加速卡") {
		t.Fatalf("换卡后应该过期：%+v", v)
	}
}

func TestHeadroom(t *testing.T) {
	for _, c := range []struct {
		name    string
		load    float64
		busy    int // 正在压测的副本数
		percent float64
	}{{"空闲", 0, 0, 100}, {"一半", 1500, 0, 50}, {"超载", 4500, 0, -50}, {"一个副本在压测", 1500, 1, 25}} {
		s, d, rows := profiled(t, 3, 1, 1000, 8)
		n := 0
		h := measure(s.w, d, s.w.byDeployment()["a"], rows, c.load, func(string) bool { n++; return n <= c.busy })
		if h.percent == nil || *h.percent != c.percent || h.ready != 3-c.busy {
			t.Errorf("%s：得到 %+v，应为 %v%%", c.name, h, c.percent)
		}
	}
	// 没有档案、或卡型号不同：不算余量，而不是显示 100%。
	s, d, rows := profiled(t, 2, 1, 1000, 8)
	rows[0].Device = "别的卡 × 1"
	if h := measure(s.w, d, s.w.byDeployment()["a"], rows, 1, nil); h.percent != nil || h.unknown != 2 {
		t.Errorf("卡型号不同也算出了余量：%+v", h)
	}
	// 语音按请求数算。
	s, d, rows = profiled(t, 2, 1, 1000, 8)
	d.Kind = "asr"
	if h := measure(s.w, d, s.w.byDeployment()["a"], rows, 5, nil); *h.percent != 75 || h.unit != api.UnitRequests {
		t.Errorf("语音的余量不对：%+v", h)
	}
	// 线上流量形状的档案优先于更新的合成负载。
	s, d, rows = profiled(t, 1, 1, 1000, 8)
	live := rows[0]
	live.Shape, live.Doc.Capacity.TokenRate = "线上流量，中位数约 512 → 128", 500
	if h := measure(s.w, d, s.w.byDeployment()["a"], append(rows, live), 0, nil); h.per != 500 {
		t.Errorf("应该用线上流量形状的档案：%+v", h)
	}
}

func TestAdvice(t *testing.T) {
	s, d, rows := profiled(t, 2, 2, 1000, 8)
	h := measure(s.w, d, s.w.byDeployment()["a"], rows, 0, nil)
	for _, c := range []struct {
		target  float64
		safety  int
		need    int
		placed  int
		waiting bool
		text    string
	}{
		{1600, 0, 2, 0, false, "足够"}, {1601, 0, 3, 1, false, "n1 的卡 4、5"}, {3200, 0, 4, 2, false, "再加 2 个副本"},
		{2000, 100, 2, 0, false, "足够"}, {4000, 80, 5, 2, true, "只放得下 2 个"}, {0, 80, 1, 0, false, "最少需要 1 个"},
	} {
		before := len(s.w.Replicas)
		a := advise(s.w, d, &h, c.target, c.safety)
		if a.Replicas != c.need || len(a.Placements) != c.placed || (a.Waiting != "") != c.waiting || !strings.Contains(a.Message, c.text) {
			t.Errorf("目标 %v 安全系数 %d：得到 %+v", c.target, c.safety, a)
		}
		if len(s.w.Replicas) != before || len(s.w.reserved) != 0 {
			t.Fatal("算建议时占用了资源")
		}
	}
}

func TestDaysToLimit(t *testing.T) {
	line := func(n int, start, step float64) (out [][2]float64) {
		for i := range n {
			out = append(out, [2]float64{float64(i - n + 1), start + step*float64(i)})
		}
		return out
	}
	for _, c := range []struct {
		name string
		days [][2]float64
		want float64 // 负数表示不给出
	}{{"每天涨 100", line(7, 100, 100), 3}, {"不足 7 天", line(6, 100, 100), -1}, {"在下降", line(7, 900, -100), -1}, {"太慢", line(7, 100, 1), -1}, {"已经超过", line(7, 500, 100), 0}} {
		got := daysTo(c.days, 1000)
		if (got == nil) != (c.want < 0) || (got != nil && math.Abs(*got-c.want) > .01) {
			t.Errorf("%s：得到 %v，应为 %v", c.name, got, c.want)
		}
	}
}

func TestCompare(t *testing.T) {
	mk := func(rate, ttft float64) *api.Benchmark {
		at := 0
		return &api.Benchmark{SafeLevel: &at, Capacity: api.Capacity{Concurrency: 8}, Levels: []api.BenchmarkLevel{{TokenRate: rate, Ttft: api.Percentiles{P95: ttft}}}}
	}
	got := map[string]api.BenchmarkComparison{}
	for _, c := range compare(mk(1000, 100), mk(900, 90)) {
		got[c.Metric] = c
	}
	if c := got["tokenRate"]; c.Change != -10 || !c.Worse {
		t.Errorf("吞吐下降 10%% 应算变差：%+v", c)
	}
	if c := got["ttft"]; c.Change != -10 || c.Worse {
		t.Errorf("延迟下降是变好：%+v", c)
	}
	if compare(mk(1, 1), &api.Benchmark{}) != nil {
		t.Error("没有安全容量时不能对比")
	}
}

// SPDX-License-Identifier: Apache-2.0

package bench

import (
	"math"
	"os"
	"strings"
	"testing"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6*math.Max(1, math.Abs(b)) }

func TestSummarize(t *testing.T) {
	slo := DefaultSLO("chat")
	ok := Record{TTFT: .1, Latency: 1.1, In: 100, Out: 101} // TPOT 10 毫秒
	many := func(r Record, n int) (out []Record) {
		for range n {
			out = append(out, r)
		}
		return out
	}
	for _, c := range []struct {
		name          string
		recs          []Record
		meets         bool
		share, good   float64
		reqs, errs    int
		tpot, tokRate float64
	}{
		{"全部达标", many(ok, 20), true, 1, 2, 20, 0, 10, 402},
		{"出错计入分母", append(many(ok, 18), many(Record{Error: "503"}, 2)...), false, .9, 1.8, 20, 2, 10, 361.8},
		{"少量出错仍达标", append(many(ok, 19), Record{Error: "503"}), true, .95, 1.9, 20, 1, 10, 381.9},
		{"首 token 太慢", many(Record{TTFT: .9, Latency: 1, In: 1, Out: 2}, 10), false, 0, 0, 10, 0, 100, 3},
		{"到时间没完成但没有超出目标，不算", append(many(ok, 10), many(Record{Cut: true, Latency: .5}, 5)...), true, 1, 1, 10, 0, 10, 201},
		{"到时间还没等到首 token，算不达标", append(many(ok, 10), many(Record{Cut: true, Latency: 5}, 5)...), false, 10. / 15, 1, 10, 0, 10, 201},
		{"只输出一个 token 时不看间隔", many(Record{TTFT: .1, Latency: .1, In: 9, Out: 1}, 10), true, 1, 1, 10, 0, 0, 10},
		{"全部出错", many(Record{Error: "x"}, 3), false, 0, 0, 3, 3, 0, 0},
	} {
		l := Summarize(&Result{Seconds: 10, Records: c.recs}, slo)
		if l.MeetsSlo != c.meets || !near(l.SloShare, c.share) || !near(l.Goodput, c.good) || l.Requests != c.reqs || l.Errors != c.errs || !near(l.Tpot.P95, c.tpot) || !near(l.TokenRate, c.tokRate) {
			t.Errorf("%s：%+v", c.name, l)
		}
	}
	l := Summarize(&Result{Seconds: 10, Records: []Record{{Latency: 2, Audio: 10}, {Latency: 9, Audio: 10}}}, DefaultSLO("asr"))
	if l.MeetsSlo || !near(l.Rtf.P50, .2) || !near(l.Rtf.P99, .9) || !near(l.SloShare, .5) {
		t.Errorf("实时率：%+v", l)
	}
}

// run 用给定的吞吐曲线模拟一次自动找上限。f 返回某个并发的吞吐和是否达标；第二次压同一档时 again 改变吞吐。
func run(limit int, f func(c float64) (float64, bool), again float64) (done []api.BenchmarkLevel) {
	for len(done) < 50 {
		load, phase, ok := Next(done, limit)
		if !ok {
			return done
		}
		tp, meets := f(load)
		if phase == api.LevelVerify {
			tp *= again
		}
		done = append(done, api.BenchmarkLevel{Load: load, Phase: phase, TokenRate: tp, MeetsSlo: meets})
	}
	return done
}

func TestSearch(t *testing.T) {
	linear := func(top, slo float64) func(float64) (float64, bool) {
		return func(c float64) (float64, bool) { return math.Min(c, top) * 100, c <= slo }
	}
	for _, c := range []struct {
		name            string
		limit           int
		f               func(float64) (float64, bool)
		again           float64
		loads           []float64
		want            float64 // 安全并发
		unstable, bound bool
	}{
		{"超出目标后细分并复测", 512, linear(1000, 50), 1, []float64{1, 2, 4, 8, 16, 32, 64, 48, 56, 48}, 48, false, false},
		{"吞吐不再上升就停", 512, linear(20, 1000), 1, []float64{1, 2, 4, 8, 16, 32, 64, 48, 40, 32}, 32, false, false},
		{"一直达标，压到最大", 10, linear(1000, 1000), 1, []float64{1, 2, 4, 8, 10, 10}, 10, false, true},
		{"第一档就不达标", 512, linear(10, 0), 1, []float64{1}, 0, false, false},
		{"复测差距大", 4, linear(1000, 1000), .8, []float64{1, 2, 4, 4}, 4, true, false},
	} {
		done := run(c.limit, c.f, c.again)
		var got []float64
		for _, l := range done {
			got = append(got, l.Load)
		}
		if len(got) != len(c.loads) {
			t.Errorf("%s：档位 %v，期望 %v", c.name, got, c.loads)
			continue
		}
		for i := range got {
			if got[i] != c.loads[i] {
				t.Errorf("%s：档位 %v，期望 %v", c.name, got, c.loads)
				break
			}
		}
		i, capa := Safe(done)
		if capa.Concurrency != c.want || capa.Unstable != c.unstable || capa.LowerBound != c.bound || (i < 0) != (c.want == 0) {
			t.Errorf("%s：安全容量 %d %+v", c.name, i, capa)
		}
	}
	// 复测变差时取保守的一次。
	done := run(4, linear(1000, 1000), .8)
	if _, c := Safe(done); c.TokenRate != 320 {
		t.Errorf("应取较低的吞吐：%+v", c)
	}
	// 复测没达标时退到低一档。
	done[len(done)-1].MeetsSlo = false
	if _, c := Safe(done); c.Concurrency != 2 || !c.Unstable {
		t.Errorf("应退到低一档：%+v", c)
	}
	// 固定几档时，最高一档是最好的就只是下限。
	fixed := []api.BenchmarkLevel{{Load: 8, Phase: api.LevelFixed, TokenRate: 8, MeetsSlo: true}, {Load: 16, Phase: api.LevelFixed, TokenRate: 16, MeetsSlo: true}}
	if i, c := Safe(fixed); i != 1 || !c.LowerBound {
		t.Errorf("固定档位：%d %+v", i, c)
	}
}

func TestBottleneck(t *testing.T) {
	for _, c := range []struct {
		s    Signals
		met  bool
		want api.BottleneckKind
	}{
		{Signals{Known: true, KV: 99, Waiting: 3, Util: 95}, false, api.BottleneckMemory},
		{Signals{Known: true, KV: 99, Preemptions: 2}, false, api.BottleneckMemory},
		{Signals{Known: true, KV: 40, Util: 97}, false, api.BottleneckCompute},
		{Signals{Known: true, KV: 40, Util: 50}, false, api.BottleneckConfig},
		{Signals{Known: true, KV: 40, Util: 50}, true, api.BottleneckNone},
		{Signals{}, false, api.BottleneckConfig},
	} {
		if b := Bottleneck(c.s, c.met); b.Kind != c.want {
			t.Errorf("%+v：%s，期望 %s", c.s, b.Kind, c.want)
		}
	}
}

func TestParse(t *testing.T) {
	b, err := os.ReadFile("testdata/guidellm.json") // 官方镜像 v0.9.0 的真实输出，截取了几条
	if err != nil {
		t.Fatal(err)
	}
	r, err := Parse(FormatGuideLLM, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Records) != 4 || r.Seconds != 8 || !r.Records[3].Cut {
		t.Fatalf("%+v", r)
	}
	if x := r.Records[0]; x.In != 369 || x.Out != 16 || x.TTFT < .05 || x.TTFT > .07 || x.Latency < .16 || x.Latency > .17 || x.Start < 1.7e9 {
		t.Errorf("%+v", x)
	}
	r, err = Parse(FormatVLLM, []byte(`{"duration":12.5,"input_lens":[1,1,1],"output_lens":[30,0,20],"ttfts":[0.2,0.0,0.3],"itls":[[0.1],[],[NaN]],"latencies":[1.5,0,2.0],"start_times":[10.5,10.6,10.7],"errors":["","Bad \"NaN\" Gateway",""],"median":NaN,"x":-Infinity}`), []float64{5, 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Records) != 3 || r.Records[0].Audio != 5 || r.Records[2].Audio != 5 || r.Records[1].Error != `Bad "NaN" Gateway` {
		t.Errorf("%+v", r)
	}
	r, err = Parse(FormatOmni, []byte(`{"duration":3,"input_lens":[9,9],"output_lens":[0,0],"ttfts":[0,0],"latencies":[2.0,0],"errors":["","boom"],"request_audio_metrics":[{"audio_duration_s":4.0,"audio_latency_s":1.9},null],"audio_stream_details":[{"sample_rate":24000,"channels":1,"sample_width":2,"chunk_arrival_times_s":[0.25,0.5],"chunk_sizes_bytes":[4,4],"response_end_s":2.0},null]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if x := r.Records[0]; x.TTFT != .25 || x.Audio != 4 || x.Latency != 1.9 || r.Records[1].Error != "boom" {
		t.Errorf("%+v", r)
	}
	for _, bad := range []string{`{}`, `not json`, `{"benchmarks":[]}`} {
		if _, err := Parse(FormatGuideLLM, []byte(bad), nil); err == nil {
			t.Errorf("%s 应当报错", bad)
		}
	}
}

func TestBuild(t *testing.T) {
	tools, err := Tools(catalog.Builtin())
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"chat", "embedding", "rerank", "asr", "tts"} {
		tool, err := ToolFor(tools, kind)
		if err != nil {
			t.Fatal(err)
		}
		for _, rate := range []bool{false, true} {
			p := &Plan{Type: kind, Target: "https://gw:8443", Model: "demo", Rate: rate, Load: 8, Seconds: 60, Count: 100, Seed: 7, Input: 512, Output: 64, Language: "zh", Token: "yk-temp"}
			j, err := tool.Build(p)
			if err != nil {
				t.Fatalf("%s：%v", kind, err)
			}
			cmd := strings.Join(j.Args, " ")
			if strings.Contains(cmd, "{{") || strings.Contains(cmd, "yk-temp") || !strings.Contains(cmd, "https://gw:8443") {
				t.Errorf("%s：命令不对或泄露密钥：%s", kind, cmd)
			}
			if tool.KeyFile == (tool.KeyEnv != "") {
				t.Errorf("%s：密钥要有且只有一种传法", tool.Name)
			}
		}
	}
	tool, _ := ToolFor(tools, "chat")
	j, err := tool.Build(&Plan{Type: "chat", Target: "http://g", Model: "m", Load: 1, Seconds: 5, Count: 10, Shape: []Length{{10, 20}, {30, 40}}})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(j.Files["shape.jsonl"])), "\n")
	if len(lines) != 1000 || !strings.Contains(lines[0], `"output_length":`) {
		t.Errorf("流量形状文件不对：%d 行", len(lines))
	}
	if s := ShapeOf(nil, "chat", []Length{{900, 200}, {1100, 260}, {1000, 250}}); s != "线上流量，中位数约 1024 → 256" {
		t.Error(s)
	}
	if n := Count(3.5, 60, 4); n != 210 {
		t.Error(n)
	}
}

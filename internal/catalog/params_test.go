// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"slices"
	"strings"
	"testing"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

func builtin(t *testing.T, engine string) *api.EngineVersionSpec {
	t.Helper()
	all, err := Builtin().Engines()
	if err != nil {
		t.Fatal(err)
	}
	for i := range all {
		if all[i].Spec.Engine == engine {
			return all[i].Spec
		}
	}
	t.Fatalf("没有内置引擎 %s", engine)
	return nil
}

func TestParamArgs(t *testing.T) { // 2-H3
	for _, c := range []struct {
		engine        string
		values        map[string]string
		args, skipped string
	}{
		{"vllm", nil, "", ""},
		{"vllm", map[string]string{"context_length": "32768", "max_concurrency": "16", "performance_mode": "low_latency"}, "--max-model-len=32768 --max-num-seqs=16 --performance-mode=interactivity", ""},
		{"vllm", map[string]string{"performance_mode": "throughput"}, "--performance-mode=throughput", ""},
		{"vllm", map[string]string{"prefix_cache": "false"}, "--no-enable-prefix-caching", ""},
		{"vllm", map[string]string{"prefix_cache": "true"}, "", ""},
		{"vllm", map[string]string{"log_requests": "true"}, "--enable-log-requests", ""},
		{"vllm", map[string]string{"performance_mode": "warp"}, "", "performance_mode"},
		{"sglang", map[string]string{"context_length": "8192", "performance_mode": "throughput"}, "--context-length=8192", "performance_mode"},
		{"sglang", map[string]string{"prefix_cache": "false"}, "--disable-radix-cache", ""},
	} {
		args, skipped := ParamArgs(builtin(t, c.engine), c.values)
		if strings.Join(args, " ") != c.args || strings.Join(skipped, " ") != c.skipped {
			t.Errorf("%s %v：得到 %v，跳过 %v", c.engine, c.values, args, skipped)
		}
	}
}

// 能互换的参数，两个引擎要用同一个 key；预设里的 key 至少有一个引擎认识。
func TestPresets(t *testing.T) { // 2-H4
	all, err := Presets()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 || all[0].Name != "general" {
		t.Fatalf("预设不对：%+v", all)
	}
	vllm, sglang := builtin(t, "vllm"), builtin(t, "sglang")
	has := func(ev *api.EngineVersionSpec, k string) bool {
		return slices.ContainsFunc(ev.Params, func(p api.EngineParam) bool { return p.Key == k })
	}
	for _, p := range all {
		if _, skipped := ParamArgs(vllm, p.Values); len(skipped) > 0 {
			t.Errorf("预设 %s 里有 vLLM 不认识的 %v", p.Name, skipped)
		}
	}
	for _, k := range []string{ParamContext, ParamConcurrency, "memory_fraction", "prefix_cache"} {
		if !has(vllm, k) || !has(sglang, k) {
			t.Errorf("两个引擎没有都声明 %s", k)
		}
	}
}

func TestCheckParams(t *testing.T) {
	head := "kind: EngineVersion\nengine: x\nname: v1\nimage: a/b:v1\nargs: [\"{{port}}\"]\nready: { http: /health }\nendpoints: [chat]\ndevices: [nvidia]\nparams:\n"
	for want, p := range map[string]string{
		"":            "  - { key: a, title: A, flag: --a, type: int }\n",
		"key 和 title": "  - { key: a, flag: --a, type: int }\n",
		"重复":          "  - { key: a, title: A, flag: --a, type: int }\n  - { key: a, title: B, flag: --b, type: int }\n",
		"flag":        "  - { key: a, title: A, flag: a, type: int }\n",
		"不支持":         "  - { key: a, title: A, flag: --a, type: number }\n",
		"options":     "  - { key: a, title: A, flag: --a, type: enum }\n",
		"inverted":    "  - { key: a, title: A, flag: --a, type: int, inverted: true }\n",
		"min 比 max 大": "  - { key: a, title: A, flag: --a, type: int, min: 3, max: 1 }\n",
	} {
		_, err := ParseEngineVersion([]byte(head + p))
		if want == "" && err != nil {
			t.Errorf("合法的写法被拒绝：%v", err)
		}
		if want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s：得到 %v", want, err)
		}
	}
}

// 每组只改一个参数：并发、单批 token 数取现在的值两边最近的，性能侧重只试高吞吐。
func TestTuneCandidates(t *testing.T) { // 2-H10
	for _, c := range []struct {
		engine string
		args   []string
		want   string
	}{
		{"vllm", nil, "最大并发请求 64 | 最大并发请求 256 | 单批 token 数 16384 | 单批 token 数 65536 | 性能侧重 高吞吐"},
		{"vllm", []string{"--max-num-seqs", "64", "--performance-mode=throughput"}, "最大并发请求 16 | 最大并发请求 256 | 单批 token 数 16384 | 单批 token 数 65536"},
		{"vllm", []string{"--max-num-seqs=16", "--max-num-batched-tokens=65536"}, "最大并发请求 64 | 单批 token 数 16384 | 单批 token 数 131072 | 性能侧重 高吞吐"},
		{"vllm", []string{"--max_num_seqs=8", "--max-num-seqs=1000"}, "最大并发请求 256 | 最大并发请求 2000 | 单批 token 数 16384 | 单批 token 数 65536 | 性能侧重 高吞吐"},
		{"sglang", nil, "最大并发请求 64 | 最大并发请求 256 | 单批 token 数 16384 | 单批 token 数 65536"},
		{"vllm-omni", nil, ""},
	} {
		got := TuneCandidates(builtin(t, c.engine), c.args)
		if len(got) == 0 || got[0].Title != "现在的配置" || len(got) > MaxTuning {
			t.Fatalf("%s %v：第一组应是现在的配置：%+v", c.engine, c.args, got)
		}
		var titles []string
		for _, x := range got[1:] {
			titles = append(titles, x.Title)
			if len(x.Values) != 1 {
				t.Errorf("%s 不止改了一个参数：%v", x.Title, x.Values)
			}
		}
		if s := strings.Join(titles, " | "); s != c.want {
			t.Errorf("%s %v：\n得到 %s\n应为 %s", c.engine, c.args, s, c.want)
		}
	}
}

func TestSetParams(t *testing.T) { // 2-H10
	ev := builtin(t, "vllm")
	for _, c := range []struct {
		args          []string
		values        map[string]string
		want, skipped string
	}{
		{[]string{"--max-num-seqs", "64", "--foo", "a", "b"}, map[string]string{"max_concurrency": "16"}, "--foo a b --max-num-seqs=16", ""},
		{[]string{"--max_num_seqs=8", "--foo", "--max-num-seqs=9"}, map[string]string{"max_concurrency": "16"}, "--foo --max-num-seqs=16", ""},
		{[]string{"--performance-mode=interactivity"}, map[string]string{"performance_mode": "throughput"}, "--performance-mode=throughput", ""},
		{[]string{"--no-enable-prefix-caching", "--foo"}, map[string]string{"prefix_cache": "true"}, "--foo", ""},
		{[]string{"--foo"}, nil, "--foo", ""},
		{nil, map[string]string{"warp": "9"}, "", "warp"},
	} {
		before := slices.Clone(c.args)
		out, skipped := SetParams(ev, c.args, c.values)
		if strings.Join(out, " ") != c.want || strings.Join(skipped, " ") != c.skipped {
			t.Errorf("%v %v：得到 %v，跳过 %v", c.args, c.values, out, skipped)
		}
		if !slices.Equal(before, c.args) {
			t.Errorf("改动了传入的参数：%v", c.args)
		}
	}
	for _, c := range []struct {
		key, want string
		args      []string
	}{
		{"max_concurrency", "9", []string{"--max_num_seqs=8", "--max-num-seqs", "9"}},
		{"max_concurrency", "", []string{"--foo"}},
		{"performance_mode", "low_latency", []string{"--performance-mode=interactivity"}},
		{"prefix_cache", "false", []string{"--no-enable-prefix-caching"}},
	} {
		i := slices.IndexFunc(ev.Params, func(p api.EngineParam) bool { return p.Key == c.key })
		if got := ReadParam(ev, c.args, &ev.Params[i]); got != c.want {
			t.Errorf("%s %v 读成 %q，应为 %q", c.key, c.args, got, c.want)
		}
	}
}

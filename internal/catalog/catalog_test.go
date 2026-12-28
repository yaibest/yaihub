// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

const minimal = `kind: EngineVersion
engine: x
name: v1
image: a/b:1
args: ["--model={{model_path}}", --port, "{{port}}", "--size={{tp}}"]
layout_args: { pp: "--pp={{pp}}", dp: "--dp={{dp}}", ep: --ep }
multi_node: { all: ["--n={{nnodes}}", "--rank={{node_rank}}"], non_leader: [--headless] }
aliases: { --size: [-s, --tensor-size] }
remote_code_args: [--allow-code]
memory_budget_args: ["--mem={{memory_fraction}}"]
ready: { http: /health }
devices: [nvidia]
`

func TestParseErrorsNameTheLine(t *testing.T) {
	cases := map[string]struct{ from, to, want string }{
		"未知字段":   {"image: a/b:1", "image: a/b:1\nimagee: x", "第 5 行，imagee：未知字段"},
		"未知占位符":  {"{{port}}", "{{prot}}", "第 5 行，args[2]：未知的占位符 {{prot}}"},
		"类型错误":   {"devices: [nvidia]", "devices: nvidia", "第 12 行，devices：应为列表"},
		"未知布局":   {"{ pp:", "{ xx: a, pp:", "第 6 行，layout_args：只支持"},
		"缺少镜像":   {"image: a/b:1\n", "", "image：必填"},
		"就绪地址":   {"http: /health", "http: health", "第 11 行，ready"},
		"未知接口":   {"devices: [nvidia]", "devices: [nvidia]\nendpoints: [chta]", "第 13 行，endpoints：未知的接口"},
		"未知指标":   {"devices: [nvidia]", "devices: [nvidia]\nmetrics: { path: /m, map: { foo: bar } }", "第 13 行，metrics：未知的统一指标"},
		"缓存目录太浅": {"devices: [nvidia]", "devices: [nvidia]\ncache_dirs: [/root]", "第 13 行，cache_dirs：应为容器里的绝对路径"},
		"缓存目录重复": {"devices: [nvidia]", "devices: [nvidia]\ncache_dirs: [/root/.cache/x, /root/.cache/x]", "写了两遍"},
		"字段重复":   {"name: v1", "name: v1\nname: v2", "字段重复"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseEngineVersion([]byte(strings.Replace(minimal, c.from, c.to, 1)))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("错误 = %v，应包含 %q", err, c.want)
			}
		})
	}
	if _, err := ParseEngineVersion([]byte(minimal)); err != nil {
		t.Fatal(err)
	}
}

func TestBuiltinCatalog(t *testing.T) {
	vs, err := Builtin().Engines()
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) < 3 {
		t.Fatalf("内置引擎版本只有 %d 个", len(vs))
	}
	for _, v := range vs {
		dep := &api.DeploymentSpec{}
		args, err := BuildArgs(v.Spec, dep, Vars{ModelPath: "/model", ServedName: "d", BindAddr: "10.0.0.1", Port: 20000, DistPort: 25000, APIKey: "k", Layout: Layout{TP: 2, PP: 1, DP: 1}, NNodes: 1})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.Join(args, " "), "{{") {
			t.Errorf("%s 有未替换的占位符：%v", v.Spec.Engine, args)
		}
		if slices.ContainsFunc(args, func(s string) bool { return strings.Contains(s, "trust-remote-code") }) {
			t.Errorf("%s 默认打开了远程代码", v.Spec.Engine)
		}
	}
}

// 语音合成分阶段，显存预算只给阶段 0，而且要拼成合法的 JSON。
func TestOmniStageBudget(t *testing.T) { // 2-I3
	vs, err := Builtin().Engines()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(vs, func(v EngineFile) bool { return v.Spec.Engine == "vllm-omni" })
	args, err := BuildArgs(vs[i].Spec, &api.DeploymentSpec{}, Vars{ModelPath: "/model", NNodes: 1, MemoryFraction: 0.25})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]any
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--stage-overrides="); ok {
			if err := json.Unmarshal([]byte(v), &got); err != nil {
				t.Fatalf("%s：%v", v, err)
			}
		}
	}
	if got["0"]["gpu_memory_utilization"] != 0.25 || got["1"]["gpu_memory_utilization"] != 0.02 {
		t.Errorf("%v", args)
	}
}

// 图片生成：不能带上语音合成的分阶段参数，配方只能写这个引擎有的。
func TestImageEngine(t *testing.T) { // 2-I4
	vs, err := Builtin().Engines()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(vs, func(v EngineFile) bool { return v.Spec.Engine == "vllm-omni-image" })
	ev := vs[i].Spec
	if got := Paths(ev); !slices.Equal(got, []string{"/v1/images/generations", "/v1/images/edits"}) {
		t.Errorf("接口 %v", got)
	}
	off, skipped := ParamArgs(ev, map[string]string{ParamOffload: OffloadLayer})
	args, err := BuildArgs(ev, &api.DeploymentSpec{Args: off}, Vars{ModelPath: "/model", ServedName: "img", NNodes: 1})
	if all := strings.Join(args, " "); err != nil || len(skipped) > 0 || !strings.Contains(all, "--vae-use-tiling") || !strings.Contains(all, `={"mode":"layer","components":["dit"]}`) || strings.Contains(all, "stage-overrides") {
		t.Errorf("%v %v %v", args, skipped, err)
	}
	for _, p := range ev.Params {
		for _, o := range p.Options {
			if !json.Valid([]byte(o.Value)) {
				t.Errorf("%s 的 %s 不是合法的 JSON：%s", p.Key, o.Key, o.Value)
			}
		}
	}
	rs, err := Builtin().Recipes()
	if err != nil {
		t.Fatal(err)
	}
	if r := MatchRecipe(rs, "black-forest-labs/FLUX.2-klein-base-4B", ""); r != nil {
		t.Errorf("base 版没有蒸馏过，不能用 4 步：%s", r.Name)
	}
	for repo, want := range map[string]string{"black-forest-labs/FLUX.2-klein-4B": `"num_inference_steps":4`, "Tongyi-MAI/Z-Image-Turbo": `"num_inference_steps":9`} {
		r := MatchRecipe(rs, repo, "")
		if r == nil || r.Engines[0].Engine != ev.Engine {
			t.Fatalf("%s：%+v", repo, r)
		}
		_, v, _ := strings.Cut(r.Engines[0].Args[0], "=")
		if !json.Valid([]byte(v)) || !strings.Contains(v, want) {
			t.Errorf("%s：%s", repo, v)
		}
	}
}

func TestBuildArgs(t *testing.T) {
	ev, err := ParseEngineVersion([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	base := Vars{ModelPath: "/model", Port: 20001, Layout: Layout{TP: 2, PP: 1, DP: 1}, NNodes: 1}
	cases := []struct {
		name string
		vars func(*Vars)
		dep  api.DeploymentSpec
		want string
	}{
		{"基础参数，等于 1 的布局不写", nil, api.DeploymentSpec{}, "--model=/model --port 20001 --size=2"},
		{"大于 1 和为真的布局追加", func(v *Vars) { v.Layout = Layout{TP: 2, PP: 2, DP: 4, EP: true} }, api.DeploymentSpec{}, "--model=/model --port 20001 --size=2 --pp=2 --dp=4 --ep"},
		{"额外参数原样透传", nil, api.DeploymentSpec{Args: []string{"--foo", "a b", "--neg", "-1"}}, "--model=/model --port 20001 --size=2 --foo a b --neg -1"},
		{"重复时以部署为准", nil, api.DeploymentSpec{Args: []string{"--size=8"}}, "--model=/model --port 20001 --size=8"},
		{"别名视为同一个参数", nil, api.DeploymentSpec{Args: []string{"--tensor-size", "8"}}, "--model=/model --port 20001 --tensor-size 8"},
		{"短别名", nil, api.DeploymentSpec{Args: []string{"-s=8"}}, "--model=/model --port 20001 -s=8"},
		{"分开写的参数连值一起被覆盖", nil, api.DeploymentSpec{Args: []string{"--port=9"}}, "--model=/model --size=2 --port=9"},
		{"下划线等价于连字符", nil, api.DeploymentSpec{Args: []string{"--tensor_size=8"}}, "--model=/model --port 20001 --tensor_size=8"},
		{"打开远程代码", nil, api.DeploymentSpec{TrustRemoteCode: true}, "--model=/model --port 20001 --size=2 --allow-code"},
		{"显存预算", func(v *Vars) { v.MemoryFraction = 0.166 }, api.DeploymentSpec{}, "--model=/model --port 20001 --size=2 --mem=0.17"},
		{"0 号成员", func(v *Vars) { v.NNodes = 2 }, api.DeploymentSpec{}, "--model=/model --port 20001 --size=2 --n=2 --rank=0"},
		{"非 0 号成员追加 non_leader", func(v *Vars) { v.NNodes = 2; v.NodeRank = 1 }, api.DeploymentSpec{}, "--model=/model --port 20001 --size=2 --n=2 --rank=1 --headless"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := base
			if c.vars != nil {
				c.vars(&v)
			}
			got, err := BuildArgs(ev, &c.dep, v)
			if err != nil {
				t.Fatal(err)
			}
			if s := strings.Join(got, " "); s != c.want {
				t.Fatalf("\n得到 %s\n应为 %s", s, c.want)
			}
		})
	}
	// 数据并行分到几台机器：换成 dp 这一组参数，每台写清楚负责哪几份；每台放不下完整的几份时仍用原来的。
	dp, err := ParseEngineVersion([]byte(strings.Replace(minimal, "non_leader: [--headless] }", "non_leader: [--headless], dp: { all: [\"--local={{local_dp}}\", \"--start={{start_rank}}\"], serve_from: all } }", 1)))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		l          Layout
		size, rank int
		want       string
		serves     bool
	}{
		{Layout{TP: 1, PP: 1, DP: 16, EP: true}, 2, 1, "--dp=16 --ep --local=8 --start=8", true},
		{Layout{TP: 1, PP: 1, DP: 16, EP: true}, 4, 3, "--dp=16 --ep --local=4 --start=12", true},
		{Layout{TP: 4, PP: 1, DP: 2, EP: true}, 2, 0, "--dp=2 --ep --local=1 --start=0", true},
		{Layout{TP: 1, PP: 2, DP: 3}, 6, 1, "--pp=2 --dp=3 --n=6 --rank=1 --headless", false},
		{Layout{TP: 8, PP: 2, DP: 1}, 2, 1, "--pp=2 --n=2 --rank=1 --headless", false},
	} {
		v := base
		v.Layout, v.NNodes, v.NodeRank = c.l, c.size, c.rank
		got, err := BuildArgs(dp, &api.DeploymentSpec{}, v)
		if s := strings.Join(got, " "); err != nil || !strings.HasSuffix(s, " "+c.want) {
			t.Errorf("%+v：得到 %s %v，应以 %s 结尾", c.l, s, err, c.want)
		}
		r := api.Resources{Layout: api.Layout{Tp: c.l.TP, Pp: c.l.PP, Dp: c.l.DP, Ep: c.l.EP}}
		if s := Serves(dp, r, c.size, c.rank); s != c.serves {
			t.Errorf("%+v：%d 号对外提供接口 %v，应为 %v", c.l, c.rank, s, c.serves)
		}
	}
	v := base
	if _, err := v.expandAll([]string{"--m={{memory_fraction_free}}"}); err == nil {
		t.Error("不知道空闲显存时应报错，不能写成 0")
	}
	v.MemoryFraction, v.MemoryFractionFree = 0.18, 0.75
	if got, err := v.expandAll([]string{"--m={{memory_fraction_free}}"}); err != nil || got[0] != "--m=0.75" {
		t.Errorf("%v %v", got, err)
	}
	if !UsesRemoteCode(ev, []string{"--allow_code"}) {
		t.Error("没有发现额外参数里打开了远程代码")
	}
}

func TestResolveLayout(t *testing.T) {
	cases := []struct {
		r    api.Resources
		want int
		bad  bool
	}{
		{api.Resources{}, 1, false},
		{api.Resources{Devices: 4}, 4, false},
		{api.Resources{Layout: api.Layout{Tp: 4, Pp: 2}}, 8, false},
		{api.Resources{Layout: api.Layout{Tp: 2, Dp: 4, Ep: true}, Devices: 8}, 8, false},
		{api.Resources{Layout: api.Layout{Tp: 2}, Devices: 3}, 0, true},
		{api.Resources{Devices: -1}, 0, true},
		{api.Resources{Layout: api.Layout{Tp: 16, Nodes: 2}}, 16, false},
		{api.Resources{Layout: api.Layout{Tp: 3, Nodes: 2}}, 0, true},
		{api.Resources{Layout: api.Layout{Tp: 2, Nodes: -1}}, 0, true},
	}
	for _, c := range cases {
		l, err := ResolveLayout(c.r)
		if (err != nil) != c.bad || (!c.bad && l.Devices() != c.want) {
			t.Errorf("%+v → %+v, %v", c.r, l, err)
		}
	}
	if l, _ := ResolveLayout(api.Resources{Devices: 4}); l.TP != 4 {
		t.Error("devices: N 应等价于 tp: N")
	}
}

func TestDiagnose(t *testing.T) {
	rules, err := Builtin().Rules()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ source, line, code string }{
		{SourceContainer, "torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 2.00 GiB", "oom"},
		{SourceImage, "manifest unknown", "image_pull"},
		{SourceImage, "write /var/lib/docker: no space left on device", "disk_full"},
		{SourceModel, "401 Client Error: Unauthorized for url", "model_auth"},
		{SourceModel, "Access to model x is restricted. gated repo", "model_auth"},
		{SourceModel, "磁盘空间不足：还缺 3 GB", "disk_full"},
		{SourceModel, "model.safetensors 校验不通过", "model_checksum"},
		{SourceModel, "connection reset by peer", "model_download"},
		{SourceBuild, "No solution found when resolving dependencies", "build_failed"},
		{SourceContainer, "ValueError: Model architectures ['Foo'] are not supported for now", "unsupported_arch"},
		{SourceContainer, "The NVIDIA driver on your system is too old", "driver_mismatch"},
		{SourceContainer, "CUDA driver version is insufficient for CUDA runtime version", "driver_mismatch"},
		{SourceContainer, "RuntimeError: CUDA error: system not yet initialized", "cuda_init"},
		{SourceContainer, "NCCL WARN Timeout waiting for connection", "dist_init"},
		{SourceContainer, "torch.distributed.DistBackendError: NCCL error in: ProcessGroupNCCL.cpp:3690, remote process exited or there was a network error", "dist_init"},
		{SourceDevice, "Xid 79", "device_fault"},
		{SourceContainer, "vllm: error: unrecognized arguments: --foo=1", "bad_argument"},
		{SourceContainer, "OSError: [Errno 98] Address already in use", "port_in_use"},
		{SourceTimeout, "", "startup_timeout"},
		{SourceContainer, "RuntimeError: something odd", "unknown"},
		{SourceContainer, "容器已退出，退出码 137", "killed"},
		// 正常启动时的提示，里面带 NCCL 和 RuntimeError，不是故障。
		{SourceContainer, "INFO 12-24 02:53:15 [__init__.py:99] PP transport: NCCL (PP copy engines are not usable: RuntimeError('no IMEX channel for FABRIC handles'))", "unknown"},
		{SourceContainer, "(EngineCore pid=218) ERROR 12-24 01:57:19 [multiproc_executor.py:405] Worker proc VllmWorker-1 died unexpectedly (exit code: None), shutting down executor.", "worker_died"},
		{SourceContainer, "Subprocess scheduler_0 (pid=74) crashed with exit code -9", "worker_died"},
		{SourceContainer, "容器已退出，退出码 1", "unknown"},
		{SourceContainer, "ValueError: To serve at least one request with the model's max seq len (8192), (0.88 GiB KV cache is needed, which is larger than the available KV cache memory (0.1 GiB).", "oom"},
		{SourceContainer, "Please pass the argument `trust_remote_code=True` to allow custom code to be run.", "remote_code"},
		{SourceContainer, "If the model is a custom model, consider setting `trust_remote_code=True` in LLM", "remote_code"},
		// 引擎启动时会打印全部配置，里面有这个开关，不是故障。
		{SourceContainer, "INFO Initializing a V1 LLM engine (v0.34.0) with config: tokenizer_revision=None, trust_remote_code=True, dtype=torch.bfloat16", "unknown"},
		{SourceContainer, "ModuleNotFoundError: No module named 'timm'", "missing_package"},
	}
	for _, c := range cases {
		d := Diagnose(rules, c.source, api.PhaseLoad, []string{"INFO start", c.line})
		if d.Code != c.code {
			t.Errorf("%q → %s，应为 %s", c.line, d.Code, c.code)
		}
		if c.code == "bad_argument" && !slices.Equal(d.Suggestion.RemoveArgs, []string{"--foo"}) {
			t.Errorf("建议没有指出出错的参数：%+v", d.Suggestion)
		}
	}
	// SGLang 真机日志：参数回显里有 nccl_port 和 timeout，不能当成网络问题。
	if d := Diagnose(rules, SourceContainer, "", []string{
		"[2026-12-23 19:22:49] server_args={'nccl_port': 22016, 'dist_timeout': None, 'dynamic_batch_tokenizer_batch_timeout': 0.002}",
		"ValueError: Loaded weights leave no GPU memory for the KV cache under --mem-fraction-static=0.18. Raise --mem-fraction-static above 0.183",
	}); d.Code != "oom" || len(d.Matched) != 1 {
		t.Errorf("SGLang 显存不够归类成了 %s：%v", d.Code, d.Matched)
	}
	// 有更具体的原因时，不归为“被强制结束”。
	if d := Diagnose(rules, SourceContainer, "", []string{"容器因内存超限被终止", "容器已退出，退出码 137"}); d.Code != "host_oom" {
		t.Errorf("内存超限归类成了 %s", d.Code)
	}
	if d := Diagnose(rules, SourceContainer, "", []string{"Worker proc VllmWorker-1 died unexpectedly", "torch.OutOfMemoryError: CUDA out of memory."}); d.Code != "oom" {
		t.Errorf("显存不足归类成了 %s", d.Code)
	}
	// 引擎有多个进程时，根因在最前面，后面是别的进程跟着退出：根因和它的前后文要留下。
	many := []string{"INFO start"}
	many = append(many, "ValueError: 真正的原因")
	for i := range 600 {
		many = append(many, fmt.Sprintf("ERROR 跟着退出 %d", i))
	}
	d := Diagnose(rules, SourceContainer, api.PhaseLoad, many)
	if len(d.Matched) != 5 || d.Matched[0] != many[1] || d.Matched[4] != many[601] {
		t.Errorf("没有留下最早和最后的报错：%v", d.Matched)
	}
	if len(d.Log) != 200 || d.Log[1] != many[1] || d.Log[199] != many[601] {
		t.Errorf("日志没有留下最早的报错：%d 行，%v", len(d.Log), d.Log[:3])
	}
	long := make([]string, 500)
	if d := Diagnose(rules, SourceContainer, api.PhaseLoad, long); len(d.Log) != 200 {
		t.Errorf("应只保留最后 200 行，实际 %d", len(d.Log))
	}
}

func TestVersionLess(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"12.9", "13.0", true}, {"13.0", "12.9", false}, {"13.0", "13.0", false}, {"12.10", "12.9", false}, {"13", "13.2", true}} {
		if VersionLess(c.a, c.b) != c.want {
			t.Errorf("%s < %s 应为 %v", c.a, c.b, c.want)
		}
	}
}

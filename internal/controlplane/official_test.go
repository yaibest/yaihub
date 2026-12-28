// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/recipes"
)

func builtinEngine(t testing.TB, engine string) *api.EngineVersionSpec {
	t.Helper()
	all, err := catalog.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range all {
		if b.Spec.Engine == engine {
			return b.Spec
		}
	}
	t.Fatal("没有内置的 " + engine)
	return nil
}

var (
	rtx3090 = recipes.Card{Vendor: "nvidia", Model: "NVIDIA GeForce RTX 3090", Compute: "8.6", Memory: 24 << 30}
	rtx4090 = recipes.Card{Vendor: "nvidia", Model: "NVIDIA GeForce RTX 4090", Compute: "8.9", Memory: 24 << 30}
	h200    = recipes.Card{Vendor: "nvidia", Model: "NVIDIA H200", Compute: "9.0", Memory: 141 << 30}
	b200    = recipes.Card{Vendor: "nvidia", Model: "NVIDIA B200", Compute: "10.0", Memory: 180 << 30}
)

func flagsOf(args []string) map[string]string {
	canon := catalog.Canon(nil)
	_, gs := catalog.SplitArgs(args)
	out := map[string]string{}
	for _, g := range gs {
		out[canon(g.Flag)] = strings.Join(g.Vals, " ")
	}
	return out
}

// 用安装包里的全部官方配方，乘以几种卡：每一处不同都要在对照表里；和模型有关的一个都不丢；
// 平台自己管的、只给别的卡写的，一个都不带。
func TestEveryDifferenceIsListed(t *testing.T) { // 2-J3
	snap, err := bundled()
	if err != nil {
		t.Fatal(err)
	}
	ev := builtinEngine(t, "vllm")
	canon := catalog.Canon(nil)
	checked := 0
	for _, entry := range snap.Recipes {
		r, err := recipes.Parse(entry.Data)
		if err != nil {
			t.Fatal(err)
		}
		if r.Recommended == nil {
			continue
		}
		repos := map[string]bool{r.Model.ID: true}
		for _, v := range r.Variants {
			if v.ModelID != "" {
				repos[v.ModelID] = true
			}
		}
		for repo := range repos {
			for _, card := range []recipes.Card{rtx3090, rtx4090, h200, b200} {
				for _, exact := range []bool{false, true} {
					l := newLaunchPlan(ev, repo)
					l.useOfficial(r, snap.Hardware, recipes.OfficialURL, nil)
					hw := recipes.HardwareOf(snap.Hardware, card, 2)
					f := l.fit(hw, exact)
					spec := api.DeploymentSpec{Args: slices.Clone(f.args), Env: f.env, Resources: api.Resources{Layout: api.Layout{Tp: 2}}}
					if !exact {
						spec.Args = append([]string{"--max-model-len=4096"}, spec.Args...)
					}
					ours := flagsOf(spec.Args)
					where := fmt.Sprintf("%s（%s，%s，exact=%v）", r.ID, repo, card.Model, exact)
					checked++

					// 对照表能还原出两边。
					from, to, envFrom, envTo := map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}
					for _, c := range l.changes(&spec, f, card.Model) {
						k := canon(c.Name)
						if c.Reason == "" {
							t.Errorf("%s：%s 没有写原因", where, c.Name)
						}
						switch {
						case c.Env && c.Kind != api.ChangeAdded:
							envFrom[c.Name] = c.From
						case !c.Env && c.Kind != api.ChangeAdded:
							from[k] = c.From
						}
						switch {
						case c.Kind == api.ChangeRemoved, l.kind(c.Name) == catalog.FlagLayout, l.kind(c.Name) == catalog.FlagRemote:
						case c.Env:
							envTo[c.Name] = c.To
						default:
							to[k] = c.To
						}
						if c.Kind == api.ChangeKept && c.From != c.To && l.kind(c.Name) != catalog.FlagRemote {
							t.Errorf("%s：%s 标成没变，其实从 %q 变成了 %q", where, c.Name, c.From, c.To)
						}
					}
					theirs := map[string]string{}
					for _, a := range l.theirs.args {
						theirs[canon(a.Flag)] = strings.Join(a.Vals, " ")
					}
					if fmt.Sprint(from) != fmt.Sprint(theirs) || fmt.Sprint(to) != fmt.Sprint(ours) {
						t.Errorf("%s：对照表不全\n官方 %v\n表里 %v\n现在 %v\n表里 %v", where, theirs, from, ours, to)
					}
					if fmt.Sprint(envFrom) != fmt.Sprint(l.theirs.env) && len(l.theirs.env) > 0 || fmt.Sprint(envTo) != fmt.Sprint(f.env) {
						t.Errorf("%s：环境变量的对照不全\n官方 %v\n表里 %v\n现在 %v\n表里 %v", where, l.theirs.env, envFrom, f.env, envTo)
					}

					// 该带的都带，不该带的都不带。
					c := r.Compose(recipes.Choice{Hardware: hw, Variant: l.variant, Strategy: recipes.SingleNode, Reject: l.reject})
					for _, a := range c.Args {
						_, have := ours[canon(a.Flag)]
						if l.kind(a.Flag) == catalog.FlagOther && !have {
							t.Errorf("%s：丢了 %s", where, a.Flag)
						}
					}
					for flag := range ours {
						switch k := l.kind(flag); {
						case k == catalog.FlagManaged, k == catalog.FlagNodes, k == catalog.FlagLayout, k == catalog.FlagIgnored, k == catalog.FlagRemote:
							t.Errorf("%s：不该有 %s", where, flag)
						case k == catalog.FlagCode && len(f.trust) == 0:
							t.Errorf("%s：%s 会加载别的代码，却不用勾选信任", where, flag)
						case k == catalog.FlagSized && !exact && flag != "--max-model-len":
							t.Errorf("%s：照抄了和卡有关的 %s", where, flag)
						}
					}
					for k := range f.env {
						if _, set := ev.Env[k]; set || slices.Contains(ev.Import.IgnoreEnv, k) || strings.HasPrefix(k, "LD_") {
							t.Errorf("%s：不该有环境变量 %s", where, k)
						}
					}
				}
			}
		}
	}
	if checked < 3000 {
		t.Errorf("只核对了 %d 种情况", checked)
	}
	t.Logf("核对了 %d 种情况", checked)
}

const everyKind = `{"hf_id":"o/m","meta":{"title":"M","date_updated":"2026-12-23"},
 "model":{"model_id":"o/m","base_args":["--trust-remote-code","--tokenizer-mode","special","--max-model-len","262144","--gpu-memory-utilization","0.95","--brand-new-flag","x",
   "--tool-parser-plugin","/p.py","--allowed-local-media-path","/","--host","0.0.0.0","--hf-overrides","{\"a\": 1}"],
  "base_env":{"VLLM_USE_RUST_FRONTEND":"1","VLLM_MEDIA_URL_ALLOW_REDIRECTS":"1","LD_PRELOAD":"/x.so","PYTHONPATH":"/x","HTTPS_PROXY":"http://x","OMP_NUM_THREADS":"4","HF_TOKEN":"abc","IFACE":"$ETH"}},
 "variants":{"default":{"precision":"bf16"}},
 "hardware_overrides":{"hopper":{"extra_args":["--kv-cache-dtype","fp8"],"extra_env":{"HOPPER_ONLY":"1"}},"ampere":{"extra_args":["--attention-backend","old"]}},
 "opt_in_features":["spec_decoding","text_only"],
 "features":{"tool_calling":{"args":["--enable-auto-tool-choice","--tool-call-parser","p"]},"text_only":{"args":["--language-model-only"]},
  "spec_decoding":{"default_mode":"far","modes":{"far":{"args":["--speculative-config","{\"model\":\"x/draft\",\"n\":3}"]},"near":{"args":["--speculative-config","{\"method\":\"mtp\"}"]}}},
  "draft":{"args":["--speculative-config","{\"model\":\"x/draft\"}"]}},
 "recommended_command":{"hardware":"h200","strategy":"single_node_tp","variant":"default","node_count":1,
  "argv":["vllm","serve","o/m","--trust-remote-code","--tokenizer-mode","special","--max-model-len","262144","--gpu-memory-utilization","0.95","--brand-new-flag","x","--tool-parser-plugin","/p.py","--allowed-local-media-path","/","--host","0.0.0.0","--hf-overrides","{\"a\": 1}",
   "--kv-cache-dtype","fp8","--tensor-parallel-size","4","--enable-auto-tool-choice","--tool-call-parser","p","--speculative-config","{\"model\":\"x/draft\"}"],
  "env":{"VLLM_USE_RUST_FRONTEND":"1","VLLM_MEDIA_URL_ALLOW_REDIRECTS":"1","LD_PRELOAD":"/x.so","PYTHONPATH":"/x","HTTPS_PROXY":"http://x","OMP_NUM_THREADS":"4","HF_TOKEN":"abc","IFACE":"$ETH","HOPPER_ONLY":"1"},
  "strategy_spec":{"parallel_flag":"--tensor-parallel-size"},"hardware_profile":{"brand":"NVIDIA","generation":"hopper","compute_arch":"sm90","display_name":"H200","gpu_count":8,"vram_gb":1128}}}`

func parseRecipe(t *testing.T, s string) *recipes.Recipe {
	t.Helper()
	r, err := recipes.Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSplitEveryKind(t *testing.T) { // 2-J3
	snap, err := bundled()
	if err != nil {
		t.Fatal(err)
	}
	ev := builtinEngine(t, "vllm")
	run := func(card recipes.Card, features map[string]bool) (*launchPlan, *fitted, map[string]api.LaunchChange) {
		l := newLaunchPlan(ev, "o/m")
		l.useOfficial(parseRecipe(t, everyKind), snap.Hardware, recipes.OfficialURL, features)
		f := l.fit(recipes.HardwareOf(snap.Hardware, card, 2), false)
		spec := api.DeploymentSpec{Args: append([]string{"--max-model-len=8192", "--performance-mode=balanced"}, f.args...), Env: f.env, Resources: api.Resources{Layout: api.Layout{Tp: 2}}}
		out := map[string]api.LaunchChange{}
		for _, c := range l.changes(&spec, f, card.Model) {
			out[c.Name] = c
		}
		return l, f, out
	}
	l, f, table := run(rtx3090, nil)
	if l.source.Problem != "" || l.source.Url != "https://recipes.vllm.ai/o/m" || l.source.Updated != "2026-12-23" || !strings.HasPrefix(l.source.Command, "vllm serve o/m \\\n  --trust-remote-code") || !strings.Contains(l.source.Command, `--hf-overrides '{"a": 1}'`) {
		t.Errorf("来历：%+v", l.source)
	}
	for _, c := range []struct{ name, kind, to, why string }{
		{"--tokenizer-mode", "kept", "special", "和模型有关"},
		{"--hf-overrides", "kept", `{"a": 1}`, "和模型有关"},
		{"--brand-new-flag", "kept", "x", "和模型有关"}, // 不认识的参数不丢
		{"--tool-call-parser", "kept", "p", "工具调用"},
		{"--max-model-len", "recomputed", "8192", "重新算"},
		{"--tensor-parallel-size", "recomputed", "2", "并行布局"},
		{"--gpu-memory-utilization", "removed", "", "给别的卡"},
		{"--kv-cache-dtype", "removed", "", "只用于 H200"},
		{"--attention-backend", "added", "old", "这种卡要加"},
		{"--performance-mode", "added", "balanced", "按用途"},
		{"--host", "removed", "", "由平台生成"},
		{"--allowed-local-media-path", "removed", "", "放宽"},
		{"--trust-remote-code", "kept", "", "勾选信任"},
		{"--tool-parser-plugin", "kept", "/p.py", "加载别的代码"},
		{"--speculative-config", "removed", "", "x/draft"},
		{"VLLM_USE_RUST_FRONTEND", "removed", "", "核对过"},
		{"VLLM_MEDIA_URL_ALLOW_REDIRECTS", "removed", "", "已经设好"},
		{"LD_PRELOAD", "removed", "", "别的程序"},
		{"PYTHONPATH", "removed", "", "别的程序"},
		{"HTTPS_PROXY", "removed", "", "别的程序"},
		{"HF_TOKEN", "removed", "", "密钥"},
		{"IFACE", "removed", "", "别的变量"},
		{"HOPPER_ONLY", "removed", "", "只用于H200"},
		{"OMP_NUM_THREADS", "kept", "4", "和模型有关"},
	} {
		got, ok := table[c.name]
		if !ok || string(got.Kind) != c.kind || got.To != c.to || !strings.Contains(got.Reason, c.why) {
			t.Errorf("%s：得到 %+v，应为 %s %q %s", c.name, got, c.kind, c.to, c.why)
		}
		delete(table, c.name)
	}
	delete(table, "--enable-auto-tool-choice")
	if len(table) != 0 {
		t.Errorf("表里多了：%v", table)
	}
	if got := fmt.Sprint(f.env); got != "map[OMP_NUM_THREADS:4]" {
		t.Errorf("环境变量：%s", got)
	}
	if len(f.trust) != 2 || !f.pinned {
		t.Errorf("要信任的 %v，用了只适合这种卡的参数 %v", f.trust, f.pinned)
	}
	if from := func() string { _, _, m := run(rtx3090, nil); return m["HF_TOKEN"].From }(); strings.Contains(from, "abc") {
		t.Error("密钥显示出来了")
	}

	// 功能：默认关的列出来；要另外下载模型的不能打开，有别的做法时换一种。
	state := map[string]api.LaunchFeature{}
	for _, o := range l.view(f.options) {
		state[o.Name] = o
	}
	if x := state["draft"]; x.On || !strings.Contains(x.Problem, "x/draft") {
		t.Errorf("要另一个模型的功能：%+v", x)
	}
	if x := state["spec_decoding"]; x.On || x.Default || x.Problem != "" || x.Title != "投机解码 · near" {
		t.Errorf("投机解码：%+v", x)
	}
	_, f, table = run(rtx3090, map[string]bool{"spec_decoding": true, "tool_calling": false})
	if !slices.Contains(f.args, `--speculative-config={"method":"mtp"}`) || slices.Contains(f.args, "--enable-auto-tool-choice") || !strings.Contains(table["--tool-call-parser"].Reason, "没有打开") {
		t.Errorf("开关功能没有生效：%v %+v", f.args, table["--tool-call-parser"])
	}
	// 换成官方那种卡，只给这种卡写的就留下。
	if _, f, table = run(h200, nil); f.env["HOPPER_ONLY"] != "1" || table["--kv-cache-dtype"].Kind != api.ChangeKept || table["--attention-backend"].Name != "" {
		t.Errorf("H200：%v %+v", f.env, table["--kv-cache-dtype"])
	}
}

// 卡的型号和张数正好和官方写的一样时，多一档“官方”，数值照官方的。
func TestOfficialTier(t *testing.T) { // 2-J3
	snap, err := bundled()
	if err != nil {
		t.Fatal(err)
	}
	ev := builtinEngine(t, "vllm")
	run := func(recipe string, cards int, c recipes.Card) api.Recommendation {
		t.Helper()
		s := newSim(t, cards)
		for _, d := range s.w.Nodes["n1"].Devices {
			d.Info.Model, d.Info.MemoryBytes, d.Info.ComputeCapability = c.Model, c.Memory, c.Compute
		}
		h := qwen8
		h.SizeBytes = 300 * gb
		e := &estimator{world: s.w, ev: ev, hints: &h, in: api.RecommendInput{Model: api.ModelRef{Id: "o/m", Source: api.SourceHuggingFace}}, launch: newLaunchPlan(ev, "o/m")}
		e.launch.useOfficial(parseRecipe(t, recipe), snap.Hardware, recipes.OfficialURL, nil)
		var out api.Recommendation
		if err := e.run(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	r := run(everyKind, 4, h200)
	if len(r.Options) == 0 || r.Options[0].Tier != api.TierOfficial {
		t.Fatalf("应有官方一档并排在最前：%s %s", tiers(r), r.Problem)
	}
	o := r.Options[0]
	args := flagsOf(o.Input.Spec.Args)
	if o.Input.Spec.Resources.Layout.Tp != 4 || o.Input.Spec.Resources.DeviceModel != h200.Model || args["--max-model-len"] != "262144" || args["--gpu-memory-utilization"] != "0.95" || args["--kv-cache-dtype"] != "fp8" || o.ContextLength != 262144 {
		t.Errorf("数值应照官方的：%+v %v", o.Input.Spec.Resources, args)
	}
	if len(r.Trust) != 2 || r.Launch.Kind != api.LaunchOfficial || len(o.Changes) == 0 || len(r.Features) != 4 {
		t.Errorf("推荐里缺内容：%+v", r)
	}
	for name, other := range map[string]api.Recommendation{
		"张数不够":     run(everyKind, 2, h200),
		"型号不同":     run(everyKind, 4, b200),
		"和官方那条对不上": run(strings.Replace(everyKind, `"--tensor-parallel-size","4"`, `"--tensor-parallel-size","4","--surprise","1"`, 1), 4, h200),
	} {
		if slices.ContainsFunc(other.Options, func(o api.RecommendOption) bool { return o.Tier == api.TierOfficial }) {
			t.Errorf("%s：不该有官方一档", name)
		}
		if name == "和官方那条对不上" {
			if !strings.Contains(other.Launch.Problem, "--surprise") || len(other.Options) == 0 {
				t.Errorf("应写明原因，并照常推荐：%+v", other.Launch)
			}
			for _, c := range other.Options[0].Changes {
				if c.Name == "--surprise" && (c.Kind != api.ChangeRemoved || !strings.Contains(c.Reason, "没有写明")) {
					t.Errorf("来历不明的参数：%+v", c)
				}
			}
		}
	}
}

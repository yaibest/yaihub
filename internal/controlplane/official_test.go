// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/recipes"
	"github.com/yaibest/yaihub/test/simnode"
)

func builtinEngine(t testing.TB, engine string) *api.EngineVersionSpec {
	t.Helper()
	all, err := catalog.Builtin().Engines()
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

// 官方推荐的命令原样粘贴进来，至少 95% 认得出引擎和模型。
func TestOfficialCommandsImport(t *testing.T) { // 2-J7
	snap, err := bundled()
	if err != nil {
		t.Fatal(err)
	}
	evs := []*api.EngineVersionSpec{builtinEngine(t, "sglang"), builtinEngine(t, "vllm")}
	all, known := 0, 0
	for _, e := range snap.Recipes {
		r, err := recipes.Parse(e.Data)
		if err != nil {
			t.Fatal(err)
		}
		if r.Recommended == nil || len(r.Recommended.Words()) == 0 {
			continue
		}
		all++
		var words []string
		for _, w := range r.Recommended.Words() {
			words = append(words, shellWord(w))
		}
		m, err := catalog.ImportCommand(strings.Join(words, " "), evs)
		if err != nil || m.Engine.Engine != "vllm" || m.Model.Id != official(r.Recommended.Words()) {
			t.Logf("%s：%v %q", e.ID, err, words)
			continue
		}
		known++
	}
	t.Logf("%d 条官方命令，认得出 %d 条", all, known)
	if all < 300 || known*100 < all*95 {
		t.Errorf("应至少认得出 95%%")
	}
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

// 从接口看：粘贴命令、粘贴网页地址、开关功能、选引擎版本，和预设一起用。
func TestRecommendFromOfficial(t *testing.T) { // 2-J3、2-J6
	t.Parallel()
	site := newRecipeSite(t)
	c := newCluster(t, nil)
	hub := newFakeSearch(t)
	a := c.admin
	var g api.GlobalSettings
	a.ok("GET", "/settings", nil, &g)
	g.Env.Huggingface.Endpoint, g.RecipesUrl = hub.URL, site.URL
	a.ok("PUT", "/settings", g, nil)
	c.node(simnode.Config{Name: "gpu-01", Devices: 1, Card: &api.Device{Vendor: rtx3090.Vendor, Model: rtx3090.Model, MemoryBytes: rtx3090.Memory, ComputeCapability: rtx3090.Compute}})
	eventually(t, 20*time.Second, "上报加速卡", func() bool {
		var v api.Node
		a.ok("GET", "/nodes/gpu-01", nil, &v)
		return v.State == api.NodeOnline && len(v.Devices) == 1
	})
	recipe := strings.ReplaceAll(everyKind, "o/m", "org/demo-4B")
	recipe = strings.Replace(recipe, `"base_args"`, `"min_vllm_version":"0.99.0","base_args"`, 1)
	if _, err := c.s.db.Exec(t.Context(), `INSERT INTO upstream_recipes (id, repos, etag, data) VALUES ('org/demo-4B', '{org/demo-4b}', '', $1)`, recipe); err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.db.Exec(t.Context(), `INSERT INTO upstream_state (source, hardware, updated_at, checked_at) SELECT $1, $2, now(), now() ON CONFLICT (one) DO UPDATE SET source=excluded.source, hardware=excluded.hardware, updated_at=now(), checked_at=now()`, site.URL, map[string]recipes.Profile{}); err != nil {
		t.Fatal(err)
	}
	ask := func(in api.RecommendInput) (r api.Recommendation) {
		t.Helper()
		a.ok("POST", "/deployments/recommend", in, &r)
		if len(r.Options) == 0 {
			t.Fatalf("没有推荐：%s", r.Problem)
		}
		return r
	}
	hf := api.ModelRef{Source: api.SourceHuggingFace, Id: "org/demo-4B"}

	r := ask(api.RecommendInput{Model: hf})
	spec := r.Options[0].Input.Spec
	if r.Launch.Kind != api.LaunchOfficial || r.Launch.Url != site.URL+"/org/demo-4B" || spec.Engine != "vllm" || !slices.Contains(spec.Args, "--tokenizer-mode=special") || !slices.Contains(spec.Args, "--max-model-len=8192") || spec.Env["OMP_NUM_THREADS"] != "4" || spec.TrustRemoteCode || len(r.Trust) != 2 {
		t.Errorf("官方配方没有用上：%+v %+v", r.Launch, spec)
	}
	if r.Image.State != api.ImageOld || r.Image.Used || spec.Image != "" || !strings.Contains(r.Image.Text, "登记的最新是 0.35.0") {
		t.Errorf("引擎版本太旧：%+v", r.Image)
	}
	r = ask(api.RecommendInput{Model: hf, UseImage: &yes, Features: map[string]bool{"tool_calling": false}, Preset: "long-context"})
	spec = r.Options[0].Input.Spec
	if spec.Image != "vllm/vllm-openai:latest" || slices.Contains(spec.Args, "--enable-auto-tool-choice") {
		t.Errorf("用官方的镜像、关掉功能：%+v", spec)
	}

	// 登记了够新的引擎版本，就用它；明确选了旧的，就用旧的。
	y, err := os.ReadFile("../../catalog/engines/vllm-v0.35.0.yaml")
	if err != nil {
		t.Fatal(err)
	}
	a.ok("POST", "/engines/vllm/versions", api.EngineVersionInput{Yaml: strings.NewReplacer("name: v0.35.0", "name: corp", "version: 0.35.0", "version: 1.2.0").Replace(string(y))}, nil)
	if r = ask(api.RecommendInput{Model: hf}); r.EngineVersion != "corp" || r.Image.State != api.ImageOK {
		t.Errorf("应选够新的引擎版本：%s %+v", r.EngineVersion, r.Image)
	}
	if r = ask(api.RecommendInput{Model: hf, Engine: "vllm", EngineVersion: "v0.35.0"}); r.EngineVersion != "v0.35.0" || !strings.Contains(r.Image.Text, "现在选的是 0.35.0") {
		t.Errorf("明确选的引擎版本：%s %+v", r.EngineVersion, r.Image)
	}

	// 粘贴官方网页的地址：只取模型名，不去访问。
	for _, link := range []string{"https://recipes.vllm.ai/org/demo-4B?hardware=h100#x", " " + site.URL + "/org/demo-4B.json "} {
		if r = ask(api.RecommendInput{Command: link}); r.Launch.Kind != api.LaunchOfficial || r.Launch.Url != site.URL+"/org/demo-4B" {
			t.Errorf("网页地址没有认出来：%+v", r.Launch)
		}
	}

	// 粘贴命令：参数以命令为准，和卡有关的重新算，来历是命令。
	cmd := "docker run --gpus all vllm/vllm-openai:nightly --model org/demo-4B --max-model-len 200000 --kv-cache-dtype fp8 --my-flag 1 --port 9000 --served-model-name chat"
	r = ask(api.RecommendInput{Command: cmd})
	spec = r.Options[0].Input.Spec
	if r.Launch.Kind != api.LaunchCommand || r.Launch.Command != cmd || spec.Model.Id != "org/demo-4B" || !slices.Contains(spec.Args, "--my-flag=1") || slices.Contains(spec.Args, "--tokenizer-mode=special") || slices.Contains(spec.Args, "--kv-cache-dtype=fp8") || !slices.Contains(spec.Args, "--max-model-len=8192") {
		t.Errorf("粘贴的命令：%+v %+v", r.Launch, spec)
	}
	if r.Service != "chat" || r.Options[0].Input.Name != "chat" {
		t.Errorf("命令里的模型名要沿用：%s %s", r.Service, r.Options[0].Input.Name)
	}
	if r.Image.State != api.ImageNightly || spec.Image != "vllm/vllm-openai:nightly" || len(r.Confirm) != 1 {
		t.Errorf("每天都在变的镜像要勾选确认：%+v %v", r.Image, r.Confirm)
	}
	// 官方没有的模型：保留只适合某些卡的参数，并说明。
	if _, err := c.s.db.Exec(t.Context(), `DELETE FROM upstream_recipes WHERE id='org/demo-4B'`); err != nil {
		t.Fatal(err)
	}
	r = ask(api.RecommendInput{Command: "vllm serve org/demo-4B --kv-cache-dtype fp8"})
	if !slices.Contains(r.Options[0].Input.Spec.Args, "--kv-cache-dtype=fp8") || !strings.Contains(strings.Join(r.Notes, ""), "可能是给别的卡写的") {
		t.Errorf("官方没有的模型：%+v %v", r.Options[0].Input.Spec, r.Notes)
	}
	if r.Image.State != "" {
		t.Errorf("没有要求时不该有：%+v", r.Image)
	}
	// 哪里都没有时，列出模型说明里的命令。
	r = ask(api.RecommendInput{Model: hf})
	if r.Launch.Kind != api.LaunchNone || len(r.Commands) != 1 || r.Commands[0].Command != "vllm serve org/demo-4B --reasoning-parser demo" || r.Ref.Id != hf.Id {
		t.Errorf("没有列出模型说明里的命令：%+v %+v", r.Launch, r.Commands)
	}

	if got := site.take(); len(got) != 0 {
		t.Errorf("访问了官方的网站：%v", got)
	}
	for _, bad := range []api.RecommendInput{{}, {Command: "rm -rf /"}, {Command: "https://example.com/a/b"}, {Model: hf, Replicas: 1000}} {
		if code, _ := a.do("POST", "/deployments/recommend", bad); code != http.StatusBadRequest {
			t.Errorf("应拒绝 %+v：%d", bad, code)
		}
	}
}

// 官方的跨节点命令换算成一个副本的布局：机器数、总卡数不变。
func TestOfficialAcrossNodes(t *testing.T) { // 2-J5
	snap, err := bundled()
	if err != nil {
		t.Fatal(err)
	}
	ev := builtinEngine(t, "vllm")
	args := func(s string) []catalog.Arg { _, gs := catalog.SplitArgs(strings.Fields(s)); return gs }
	l := newLaunchPlan(ev, "o/m")
	for cmd, want := range map[string]string{
		"--tensor-parallel-size 16 --nnodes 2 --node-rank 0": "{TP:8 PP:2 DP:1 EP:false Nodes:0} 2",
		"-tp 32 -n 4": "{TP:8 PP:4 DP:1 EP:false Nodes:0} 4",
		"--data-parallel-size 16 --data-parallel-size-local 8 --enable-expert-parallel": "{TP:1 PP:1 DP:16 EP:true Nodes:2} 2",
		"--data-parallel-size 2 --data-parallel-size-local 1 --tensor-parallel-size 4":  "{TP:4 PP:1 DP:2 EP:false Nodes:2} 2",
		"--tensor-parallel-size 8 --pipeline-parallel-size 2 --nnodes 2":                "{TP:8 PP:2 DP:1 EP:false Nodes:0} 2",
		"--tensor-parallel-size 8":                            "{TP:8 PP:1 DP:1 EP:false Nodes:0} 1",
		"--data-parallel-size 8 --data-parallel-size-local 8": "{TP:1 PP:1 DP:8 EP:false Nodes:0} 1",
		"--tensor-parallel-size 3 --nnodes 2":                 "{TP:3 PP:1 DP:1 EP:false Nodes:0} 2",
	} {
		x, n, problem := l.layoutOf(args(cmd))
		if got := fmt.Sprintf("%+v %d", x, n); got != want || (problem != "") != strings.HasPrefix(cmd, "--tensor-parallel-size 3 ") {
			t.Errorf("%s：得到 %s %s，应为 %s", cmd, got, problem, want)
		}
	}
	// 全部官方的跨节点命令都换算得了。
	n := 0
	for repo, rs := range snap.repos {
		rc := rs[0].Recommended
		if rc == nil || rc.Profile.Brand != "NVIDIA" || len(rc.HeadArgv) == 0 {
			continue
		}
		n++
		_, gs := catalog.SplitArgs(rc.HeadArgv)
		if x, nodes, problem := l.layoutOf(gs); problem != "" || nodes != rc.Nodes || x.Devices() != rc.Nodes*rc.Profile.GPUs {
			t.Errorf("%s：%+v 分到 %d 台 %s，官方是 %d 台 %d 张", repo, x, nodes, problem, rc.Nodes, rc.Profile.GPUs)
		}
	}
	if n < 15 {
		t.Errorf("只核对了 %d 条", n)
	}

	run := func(model, command string, in api.RecommendInput, c recipes.Card, nodes ...int) api.Recommendation {
		t.Helper()
		s := newSim(t, nodes...)
		for _, n := range s.w.Nodes {
			for _, d := range n.Devices {
				d.Info.Model, d.Info.MemoryBytes, d.Info.ComputeCapability = c.Model, c.Memory, c.Compute
			}
		}
		h := qwen8
		h.SizeBytes, h.AttentionHeads = 900*gb, 64
		in.Model = api.ModelRef{Id: model, Source: api.SourceHuggingFace}
		e := &estimator{world: s.w, ev: ev, hints: &h, in: in, launch: newLaunchPlan(ev, model)}
		if command == "" {
			e.launch.useOfficial(snap.repos[strings.ToLower(model)][0], snap.Hardware, recipes.OfficialURL, nil)
		} else {
			m, err := catalog.ImportCommand(command, []*api.EngineVersionSpec{ev})
			if err != nil {
				t.Fatal(err)
			}
			e.launch.usePasted(m, command, nil, nil)
		}
		var out api.Recommendation
		if err := e.run(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	show := func(r api.Recommendation) string {
		var out []string
		for _, o := range r.Options {
			x := o.Input.Spec.Resources.Layout
			out = append(out, fmt.Sprintf("%s tp%d pp%d dp%d 台%d", o.Tier, x.Tp, max(x.Pp, 1), max(x.Dp, 1), max(len(o.Placement.Members), 1)))
		}
		return strings.Join(out, "，")
	}
	r := run("moonshotai/Kimi-K2-Instruct", "", api.RecommendInput{}, h200, 8, 8)
	if got := show(r); !strings.HasPrefix(got, "official tp8 pp2 dp1 台2，") || !strings.Contains(strings.Join(r.Options[0].Reasons, ""), "2 台机器，每台 8 张 H200") {
		t.Errorf("两台 H200：%s %s %+v", got, r.Problem, r.Launch)
	}
	if got := show(run("moonshotai/Kimi-K2-Instruct", "", api.RecommendInput{}, h200, 8)); strings.Contains(got, "official") {
		t.Errorf("只有一台时不该有官方一档：%s", got)
	}
	cmd := "vllm serve o/moe --enable-expert-parallel --data-parallel-size 16 --data-parallel-size-local 8 --data-parallel-address $HEAD_IP --data-parallel-hybrid-lb --x 1"
	r = run("o/moe", cmd, api.RecommendInput{}, h200, 8, 8)
	if got := show(r); !strings.Contains(got, "balanced tp1 pp1 dp16 台2") || !strings.Contains(strings.Join(r.Options[len(r.Options)-1].Reasons, ""), "每台 8 份，各自对外服务") {
		t.Errorf("粘贴的数据并行命令：%s %s", got, r.Problem)
	}
	for _, c := range r.Options[len(r.Options)-1].Changes {
		if strings.HasPrefix(c.Name, "--data-parallel-") && c.Name != "--data-parallel-size" && (c.Kind != api.ChangeRemoved || c.Reason != "由平台生成") {
			t.Errorf("跨节点的参数由平台生成：%+v", c)
		}
	}
	// 机器不够时不照命令，按现有的卡算。
	if got := show(run("o/moe", cmd, api.RecommendInput{}, h200, 8)); strings.Contains(got, "dp16") || got == "" {
		t.Errorf("只有一台：%s", got)
	}
	// 用户可以指定分到几台。
	r = run("o/m", "vllm serve o/m", api.RecommendInput{Nodes: 2, Devices: 16}, h200, 8, 8, 16)
	if got := show(r); got != "balanced tp8 pp2 dp1 台2" || r.Options[0].Input.Spec.Resources.Layout.Nodes != 2 {
		t.Errorf("指定两台：%s %s", got, r.Problem)
	}
}

// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/test/simnode"
)

const gb = int64(1) << 30

func TestKVBytes(t *testing.T) { // 2-H6
	for name, c := range map[string]struct {
		config string
		want   int64
	}{
		"Qwen3-8B":  {`{"num_hidden_layers":36,"num_attention_heads":32,"num_key_value_heads":8,"head_dim":128,"hidden_size":4096,"sliding_window":null,"use_sliding_window":false}`, 2 * 36 * 8 * 128 * 2},
		"没有 KV 头数":  {`{"num_hidden_layers":2,"num_attention_heads":4,"hidden_size":64}`, 2 * 2 * 4 * 16 * 2},
		"多模态":       {`{"num_hidden_layers":9,"text_config":{"num_hidden_layers":2,"num_attention_heads":4,"hidden_size":64}}`, 2 * 2 * 4 * 16 * 2},
		"MLA":       {`{"num_hidden_layers":2,"num_attention_heads":4,"hidden_size":64,"kv_lora_rank":512}`, 0},
		"滑动窗口":      {`{"num_hidden_layers":2,"num_attention_heads":4,"hidden_size":64,"sliding_window":4096}`, 0},
		"关掉的滑动窗口":   {`{"num_hidden_layers":2,"num_attention_heads":4,"hidden_size":64,"sliding_window":4096,"use_sliding_window":false}`, 2 * 2 * 4 * 16 * 2},
		"混合注意力":     {`{"num_hidden_layers":2,"num_attention_heads":4,"hidden_size":64,"layer_types":["full_attention","linear_attention"]}`, 0},
		"没有 config": {`{}`, 0},
	} {
		var h api.ModelHints
		if readConfig([]byte(c.config), &h); h.KvBytesPerToken != c.want {
			t.Errorf("%s：得到 %d，应为 %d", name, h.KvBytesPerToken, c.want)
		}
	}
}

func setMemory(n *Node, bytes int64) {
	for _, d := range n.Devices {
		d.Info.MemoryBytes, d.Info.Model = bytes, fmt.Sprintf("GPU %d", bytes/gb)
	}
}

func TestFit(t *testing.T) { // 2-H5
	for name, c := range map[string]struct {
		size   int64
		cards  int
		memory int64
		other  int64
		want   api.HubFitState
		vision bool
	}{
		"没有大小":     {0, 1, 24 * gb, 0, api.FitUnknown, false},
		"没有卡":      {gb, 0, 0, 0, api.FitUnknown, false},
		"一张卡放得下":   {16 * gb, 1, 24 * gb, 0, api.FitCard, false},
		"别人占着放不下":  {16 * gb, 1, 24 * gb, 12 * gb, api.FitNone, false},
		"别人占着也放得下": {4 * gb, 1, 24 * gb, 12 * gb, api.FitCard, false},
		"能看图要多留":   {16 * gb, 1, 24 * gb, 4 * gb, api.FitNone, true},
		"不能看图就放得下": {16 * gb, 1, 24 * gb, 4 * gb, api.FitCard, false},
		"要四张卡":     {70 * gb, 4, 24 * gb, 0, api.FitCards, false},
		"四张卡也放不下":  {200 * gb, 4, 24 * gb, 0, api.FitNone, false},
	} {
		s := newSim(t, c.cards)
		setMemory(s.w.Nodes["n1"], c.memory)
		for _, d := range s.w.Nodes["n1"].Devices {
			d.other = c.other
		}
		if f := fit(c.size, c.vision, s.w.cards(Request{})); f.State != c.want || f.Text == "" {
			t.Errorf("%s：得到 %+v", name, f)
		}
	}
}

func estimate(t *testing.T, w *World, h api.ModelHints, preset string, engine string) api.Recommendation {
	t.Helper()
	all, err := catalog.Builtin().Engines()
	if err != nil {
		t.Fatal(err)
	}
	ps, err := catalog.Presets()
	if err != nil {
		t.Fatal(err)
	}
	e := &estimator{world: w, hints: &h, in: api.RecommendInput{Model: api.ModelRef{Source: api.SourceModelScope, Id: "Qwen/Qwen3-8B"}}}
	for _, b := range all {
		if b.Spec.Engine == engine {
			e.ev = b.Spec
		}
	}
	for _, p := range ps {
		if p.Name == preset {
			e.preset = p
		}
	}
	e.launch = newLaunchPlan(e.ev, e.in.Model.Id)
	for _, r := range h.Recipe.Engines {
		if r.Engine == engine {
			e.launch.useBuiltin(&h.Recipe, r.Args)
		}
	}
	var out api.Recommendation
	if err := e.run(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func tiers(r api.Recommendation) string {
	var out []string
	for _, o := range r.Options {
		how := fmt.Sprintf("%d卡", o.Input.Spec.Resources.Layout.Tp)
		if b := o.Input.Spec.Resources.MemoryBudget; b != "" {
			how = b
		}
		out = append(out, fmt.Sprintf("%s=%s/%d", o.Tier, how, o.ContextLength))
	}
	return strings.Join(out, " ")
}

// Qwen3-8B：权重 16.4 GB，每个 token 的 KV 是 144 KiB。
var qwen8 = api.ModelHints{Type: "chat", SizeBytes: 16_400_000_000, KvBytesPerToken: 147456, ContextLength: 40960, AttentionHeads: 32}

var yes = true

// Qwen3-VL-2B-Instruct-FP8：权重 3.23 GiB。
var vl2 = api.ModelHints{Type: "chat", SizeBytes: 3_468_000_000, KvBytesPerToken: 114688, ContextLength: 262144, AttentionHeads: 16, Vision: &yes}

// Qwen3-VL-8B-Instruct：权重 16.33 GiB。
var vl8 = api.ModelHints{Type: "chat", SizeBytes: 17_534_000_000, KvBytesPerToken: 147456, ContextLength: 262144, AttentionHeads: 32, Vision: &yes}

// 每一档都用真正的调度规则放过一遍；不管怎么变，给出的都要放得下。
func TestRecommendTiers(t *testing.T) { // 2-H6
	small := api.ModelHints{Type: "chat", SizeBytes: 1_500_000_000, KvBytesPerToken: 114688, ContextLength: 40960, AttentionHeads: 16}
	for name, c := range map[string]struct {
		hints   api.ModelHints
		preset  string
		engine  string
		edit    func(*sim)
		cards   int
		memory  int64
		want    string // 各档：放法/上下文
		problem string
	}{
		"空卡放得下":     {hints: qwen8, cards: 1, memory: 80 * gb, want: "lean=19.5Gi/8192 balanced=36.5Gi/32768 performance=1卡/32768"},
		"过六成就给整卡":   {hints: qwen8, cards: 1, memory: 48 * gb, want: "lean=19Gi/8192 balanced=1卡/32768"},
		"剩余少就减配置":   {hints: qwen8, cards: 1, memory: 24 * gb, want: "lean=18.5Gi/8192 balanced=1卡/32768"},
		"小模型共享":     {hints: small, cards: 1, memory: 24 * gb, edit: other(16 * gb), want: "lean=4.5Gi/8192 balanced=6.7Gi/32768"},
		"两张卡才放得下":   {hints: qwen8, cards: 2, memory: 12 * gb, want: "balanced=2卡/16384"},
		"放不下说出还差多少": {hints: qwen8, cards: 1, memory: 16 * gb, edit: other(10 * gb), problem: "平台外的程序占着 10"},
		"没有可用的卡":    {hints: qwen8, cards: 1, memory: 80 * gb, edit: func(s *sim) { s.w.Nodes["n1"].State = api.NodeLost }, problem: "没有能用的加速卡"},
		"不知道大小":     {hints: api.ModelHints{Type: "chat"}, cards: 1, memory: 80 * gb, problem: "读不到模型大小"},
		// 真机上量过：Qwen3-VL-2B-FP8 用 8K 上下文，权重和 KV 以外要 3 GiB，见设计 16。
		// 真机上量过：24 GiB 的 3090 上，Qwen3-VL-8B 用 16K 上下文差 0.2 GiB 起不来，8K 可以。
		"预算换成比例有损失": {hints: vl8, cards: 1, memory: 24 * gb, want: "balanced=1卡/8192"},
		"能看图的多留":    {hints: vl2, cards: 1, memory: 24 * gb, edit: other(14 * gb), want: "lean=8Gi/8192"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSim(t, c.cards)
			setMemory(s.w.Nodes["n1"], c.memory)
			if c.edit != nil {
				c.edit(s)
			}
			r := estimate(t, s.w, c.hints, defaultPreset, "vllm")
			if got := tiers(r); got != c.want || !strings.Contains(r.Problem, c.problem) || (r.Problem == "") != (c.problem == "") {
				t.Errorf("得到 %q，原因 %q；应为 %q，原因 %q", got, r.Problem, c.want, c.problem)
			}
			for _, o := range r.Options {
				if o.Placement.Node == "" || o.MemoryBytes <= 0 || len(o.Reasons) == 0 {
					t.Errorf("缺少信息：%+v", o)
				}
				if want := fmt.Sprintf("--max-model-len=%d", o.ContextLength); o.Input.Spec.Args[0] != want {
					t.Errorf("参数 %v 里没有 %s", o.Input.Spec.Args, want)
				}
			}
		})
	}
}

// 向量、重排：按真机上量过的三个模型写，见 docs/plan/verification.md#常用模型逐个。
func TestRecommendPooling(t *testing.T) {
	t.Parallel()
	qwen := api.ModelHints{Type: "embedding", Architecture: "Qwen3ForCausalLM", Dtype: "bfloat16", SizeBytes: 1_192_000_000, KvBytesPerToken: 114688, ContextLength: 32768, AttentionHeads: 16}
	bge := api.ModelHints{Type: "rerank", Architecture: "XLMRobertaForSequenceClassification", Dtype: "float32", SizeBytes: 2_271_000_000, KvBytesPerToken: 98304, ContextLength: 8194, AttentionHeads: 16}
	half := bge
	half.Dtype = "float16"
	for name, c := range map[string]struct {
		hints api.ModelHints
		other int64
		want  string
		args  int
		why   string
	}{
		"给最长的请求留 KV 缓存": {qwen, 0, "lean=6.5Gi/0 performance=1卡/0", 0, "占用最少"},
		"放不下就减上下文":      {qwen, 17 * gb, "balanced=5Gi/16384", 1, "从 32K 减到 16K"},
		"编码器不留，32 位减半":  {bge, 0, "lean=2.1Gi/0 performance=1卡/0", 0, "占用最少"},
		"16 位的不减半":      {half, 0, "lean=3.2Gi/0 performance=1卡/0", 0, "占用最少"},
	} {
		s := newSim(t, 1)
		setMemory(s.w.Nodes["n1"], 24*gb)
		if c.other > 0 {
			other(c.other)(s)
		}
		r := estimate(t, s.w, c.hints, defaultPreset, "vllm")
		if got := tiers(r); got != c.want {
			t.Errorf("%s：得到 %q（%s），应为 %q", name, got, r.Problem, c.want)
			continue
		}
		o := r.Options[0]
		if len(o.Input.Spec.Args) != c.args || o.Concurrency != 0 || !strings.Contains(strings.Join(o.Reasons, " "), c.why) {
			t.Errorf("%s：参数 %v，并发 %v，原因 %v", name, o.Input.Spec.Args, o.Concurrency, o.Reasons)
		}
	}
}

func other(n int64) func(*sim) {
	return func(s *sim) {
		for _, d := range s.w.Nodes["n1"].Devices {
			d.other = n
		}
	}
}

func TestRecommendDetails(t *testing.T) {
	s := newSim(t, 1)
	s.deploy("qwen3-8b", 0, 1)
	// 引擎没有的参数跳过并说明；名字不和现有部署重复。
	r := estimate(t, s.w, qwen8, "low-latency", "sglang")
	if len(r.Options) == 0 || r.Options[0].Input.Name != "qwen3-8b-2" {
		t.Fatalf("名字不对：%+v", r.Options)
	}
	if !strings.Contains(strings.Join(r.Notes, ""), "性能侧重") {
		t.Errorf("没有说明跳过了什么：%v", r.Notes)
	}
	// 模型支持的上下文比预设短时，按模型的来。
	r = estimate(t, s.w, qwen8, "long-context", "vllm")
	for _, o := range r.Options {
		if o.ContextLength > 40960 {
			t.Errorf("上下文 %d 超过了模型的上限", o.ContextLength)
		}
	}
	// 向量模型没有上下文和并发的说法。
	emb := api.ModelHints{Type: "embedding", SizeBytes: 2 * gb, ContextLength: 8192}
	r = estimate(t, s.w, emb, defaultPreset, "vllm")
	if len(r.Options) == 0 || len(r.Options[0].Input.Spec.Args) != 0 || r.Options[0].ContextLength != 0 {
		t.Errorf("向量模型：%+v", r)
	}
}

// 假的上游：两种搜索接口，外加识别要用的模型信息。
type fakeSearch struct {
	*httptest.Server
	calls atomic.Int32
	auth  atomic.Bool
	down  atomic.Bool
}

func newFakeSearch(t *testing.T) *fakeSearch {
	f := &fakeSearch{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		if r.URL.Path == "/api/models" || r.URL.Path == "/openapi/v1/models" {
			f.calls.Add(1)
			f.auth.Store(f.auth.Load() || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "")
			if f.down.Load() {
				http.Error(w, "down", http.StatusBadGateway)
				return
			}
		}
		switch {
		case r.URL.Path == "/api/models":
			var rows []map[string]any
			for i := range 25 {
				rows = append(rows, map[string]any{"id": fmt.Sprintf("org/demo-%dB", i+1), "pipeline_tag": "text-generation", "downloads": 100 - i, "gated": map[bool]any{true: "manual", false: false}[i == 1], "tags": []string{"license:mit"},
					"safetensors": map[string]any{"total": 1000, "totalFileSize": int64(i+1) * 2 * gb}})
			}
			var limit int
			_, _ = fmt.Sscan(q.Get("limit"), &limit)
			_ = json.NewEncoder(w).Encode(rows[:min(limit, len(rows))])
		case r.URL.Path == "/openapi/v1/models" && q.Get("filter.task") == "text-to-image-synthesis":
			_, _ = fmt.Fprintf(w, `{"success":true,"data":{"total_count":2,"models":[{"id":"black-forest-labs/FLUX.2-klein-4B","tasks":["text-to-image-synthesis"],"downloads":9,"file_size":%d,"tags":["library:diffusers"]},{"id":"Comfy-Org/flux","tasks":["text-to-image-synthesis"],"downloads":8,"file_size":%d,"tags":["library:safetensors"]}]}}`, 24*gb, 8*gb)
		case r.URL.Path == "/openapi/v1/models" && q.Get("filter.task") == "image-to-image":
			_, _ = fmt.Fprint(w, `{"success":true,"data":{"total_count":0,"models":[]}}`)
		case r.URL.Path == "/api/models/black-forest-labs/FLUX.2-klein-4B", strings.HasPrefix(r.URL.Path, "/api/models/black-forest-labs/FLUX.2-klein-4B/"):
			_, _ = fmt.Fprintf(w, `{"sha":%q,"pipeline_tag":"text-to-image","siblings":[{"rfilename":"model_index.json","size":400},{"rfilename":"flux-2-klein-4b.safetensors","size":%d},{"rfilename":"transformer/config.json","size":9},{"rfilename":"text_encoder/config.json","size":9},{"rfilename":"transformer/diffusion_pytorch_model.safetensors","size":%d},{"rfilename":"text_encoder/model.safetensors","size":%d}]}`, strings.Repeat("c", 40), 8*gb, 8*gb, 8*gb)
		case strings.HasSuffix(r.URL.Path, "/FLUX.2-klein-4B/resolve/"+strings.Repeat("c", 40)+"/model_index.json"), strings.HasSuffix(r.URL.Path, "/FLUX.2-klein-4B/resolve/main/model_index.json"):
			_, _ = fmt.Fprint(w, `{"_class_name":"Flux2KleinPipeline"}`)
		case strings.Contains(r.URL.Path, "FLUX.2-klein-4B") && strings.HasSuffix(r.URL.Path, "/config.json"):
			http.NotFound(w, r)
		case r.URL.Path == "/openapi/v1/models" && q.Get("filter.task") == "image-text-to-text":
			_, _ = fmt.Fprintf(w, `{"success":true,"data":{"total_count":3,"models":[{"id":"Qwen/Qwen3-VL-8B","tasks":["image-text-to-text"],"downloads":9,"file_size":%d,"tags":["library:safetensors"]}]}}`, 16*gb)
		case r.URL.Path == "/openapi/v1/models":
			_, _ = fmt.Fprintf(w, `{"success":true,"data":{"total_count":41,"models":[{"id":"Qwen/Qwen3-8B","display_name":"通义千问3","tasks":["text-generation"],"file_size":%d,"tags":["library:safetensors"]},{"id":"Qwen/Qwen3-8B-GGUF","tasks":["text-generation"],"file_size":%d,"tags":["library:gguf"]}]}}`, 16*gb, 400*gb)
		case strings.HasPrefix(r.URL.Path, "/api/models/org/demo-200B"):
			_, _ = fmt.Fprintf(w, `{"sha":%q,"pipeline_tag":"text-generation","siblings":[{"rfilename":"model.safetensors","size":%d}]}`, strings.Repeat("a", 40), 400*gb)
		case strings.HasPrefix(r.URL.Path, "/api/models/org/demo-4B"):
			_, _ = fmt.Fprintf(w, `{"sha":%q,"pipeline_tag":"text-generation","siblings":[{"rfilename":"model.safetensors","size":%d}]}`, strings.Repeat("a", 40), 8*gb)
		case r.URL.Path == "/api/v1/models/org/dup/revisions", r.URL.Path == "/api/v1/models/org/quants/revisions":
			_, _ = fmt.Fprintf(w, `{"Data":{"RevisionMap":{"Branches":[{"Revision":"master","Sha":%q}]}}}`, strings.Repeat("b", 40))
		case r.URL.Path == "/api/v1/models/org/dup", r.URL.Path == "/api/v1/models/org/quants":
			_, _ = fmt.Fprintf(w, `{"Data":{"Tasks":[{"Name":"text-generation"}],"StorageSize":%d}}`, 400*gb)
		case r.URL.Path == "/api/v1/models/org/dup/repo/files":
			_, _ = fmt.Fprintf(w, `{"Data":{"Files":[{"Path":"model.safetensors","Size":%d},{"Path":"original/consolidated.00.pth","Size":%d}]}}`, 8*gb, 392*gb)
		case r.URL.Path == "/api/v1/models/org/quants/repo/files":
			_, _ = fmt.Fprintf(w, `{"Data":{"Files":[{"Path":"m-Q4_K_M.gguf","Size":%d},{"Path":"m-Q8_0.gguf","Size":%d}]}}`, 100*gb, 300*gb)
		case strings.HasPrefix(r.URL.Path, "/org/demo-4B/") && strings.HasSuffix(r.URL.Path, "/README.md"):
			_, _ = fmt.Fprint(w, "# demo\n```bash\nvllm serve org/demo-4B --reasoning-parser demo\n```\n")
		case strings.HasSuffix(r.URL.Path, "/config.json"):
			_, _ = fmt.Fprint(w, `{"architectures":["LlamaForCausalLM"],"num_hidden_layers":36,"num_attention_heads":32,"num_key_value_heads":8,"head_dim":128,"max_position_embeddings":40960}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func TestHubAndRecommend(t *testing.T) { // 2-H5、2-H6
	t.Parallel()
	c := newCluster(t, nil)
	hub := newFakeSearch(t)
	c.fakeEngine()
	a := c.admin
	var g api.GlobalSettings
	a.ok("GET", "/settings", nil, &g)
	g.Env.Huggingface.Endpoint, g.Env.Modelscope.Endpoint = hub.URL, hub.URL
	a.ok("PUT", "/settings", g, nil)
	c.node(simnode.Config{Name: "gpu-01", Devices: 1, Engines: true})
	eventually(t, 20*time.Second, "上报加速卡", func() bool {
		var v api.Node
		a.ok("GET", "/nodes/gpu-01", nil, &v)
		return v.State == api.NodeOnline && len(v.Devices) == 1
	})

	var p api.HubPage
	a.ok("GET", "/hub/models?q=qwen", nil, &p) // 默认是 ModelScope
	if len(p.Items) != 2 || p.Items[1].Fit.State != api.FitUnknown || p.Total != 41 || !p.More || p.Items[0].Title != "通义千问3" || p.Items[0].Type != "chat" || !p.Items[0].Safetensors || p.Items[0].Fit.State != api.FitCard || p.Items[0].Recipe == "" {
		t.Errorf("ModelScope 的结果不对：%+v", p)
	}
	a.ok("GET", "/hub/models?source=huggingface&q=demo", nil, &p)
	if len(p.Items) != 20 || !p.More || p.Total != -1 || p.Items[0].License != "mit" || p.Items[0].Gated || !p.Items[1].Gated {
		t.Errorf("Hugging Face 第一页不对：%+v", p)
	}
	n := hub.calls.Load()
	a.ok("GET", "/hub/models?source=huggingface&q=demo", nil, &p)
	if hub.calls.Load() != n {
		t.Error("同样的搜索没有用缓存")
	}
	a.ok("GET", "/hub/models?source=huggingface&q=demo&page=2", nil, &p)
	if len(p.Items) != 5 || p.More || p.Total != 25 || p.Items[0].Id != "org/demo-21B" {
		t.Errorf("Hugging Face 第二页不对：%+v", p)
	}
	if hub.auth.Load() {
		t.Error("搜索时带上了平台的令牌")
	}
	// 能看图的对话模型在上游单独归一类，按“对话”筛选时也要有。
	a.ok("GET", "/hub/models?type=chat&sort=downloads", nil, &p)
	if len(p.Items) != 3 || p.Items[0].Id != "Qwen/Qwen3-VL-8B" || p.Items[0].Type != "chat" || !p.Items[0].Vision || p.Items[1].Vision || p.Total != 44 || !p.More {
		t.Errorf("对话模型里没有合并看图的：%+v", p)
	}
	a.fails(http.StatusBadRequest, "GET", "/hub/models?type=video", nil)
	a.fails(http.StatusBadRequest, "GET", "/hub/models?page=51", nil)
	hub.down.Store(true)
	if msg := a.fails(http.StatusBadGateway, "GET", "/hub/models?q=other", nil); !strings.Contains(msg, "Hugging Face") || !strings.Contains(msg, hub.URL) {
		t.Errorf("连不上时没有说清楚：%s", msg)
	}
	hub.down.Store(false)

	var ps []api.Preset
	if a.ok("GET", "/presets", nil, &ps); len(ps) != 5 {
		t.Errorf("预设：%+v", ps)
	}

	in := api.RecommendInput{Model: api.ModelRef{Source: api.SourceHuggingFace, Id: "org/demo-4B"}, Engine: "fake", EngineVersion: "v1"}
	var r api.Recommendation
	a.ok("POST", "/deployments/recommend", in, &r)
	if len(r.Options) != 3 || r.Model.KvBytesPerToken == 0 || r.Preset != defaultPreset || r.Problem != "" {
		t.Fatalf("推荐不对：%+v", r)
	}
	in.Model = api.ModelRef{Source: api.SourceModelScope, Id: "org/dup"}
	var ms api.Recommendation
	if a.ok("POST", "/deployments/recommend", in, &ms); ms.Model.SizeBytes != 8*gb || len(ms.Options) != 3 {
		t.Errorf("重复的权重应只算一份：%+v", ms)
	}
	in.Model.Id = "org/quants"
	ms = api.Recommendation{}
	if a.ok("POST", "/deployments/recommend", in, &ms); ms.Model.SizeBytes != 0 || ms.Problem == "" || !strings.Contains(strings.Join(ms.Model.Warnings, ""), "GGUF") {
		t.Errorf("应说明只有 GGUF 权重：%+v", ms)
	}
	in.Model = api.ModelRef{Source: api.SourceHuggingFace, Id: "org/demo-4B"}
	// 推荐的内容原样提交就能运行，预览也放在同一张卡上。
	dep := r.Options[1].Input
	var pv api.DeploymentPreview
	a.ok("POST", "/deployments/preview", dep, &pv)
	if len(pv.Placements) != 1 || pv.Placements[0].Node != r.Options[1].Placement.Node {
		t.Errorf("预览放在 %v，推荐放在 %v", pv.Placements, r.Options[1].Placement)
	}
	a.ok("POST", "/deployments", dep, nil)
	c.waitState(dep.Name, api.DepRunning)
	// 已经占掉一部分：再推荐一次，名字和放置都避开。
	a.ok("POST", "/deployments/recommend", in, &r)
	if len(r.Options) == 0 || r.Options[0].Input.Name != dep.Name+"-2" {
		t.Errorf("第二次推荐：%+v", r)
	}

	in.Model.Id = "org/demo-200B"
	a.ok("POST", "/deployments/recommend", in, &r)
	if len(r.Options) != 0 || !strings.Contains(r.Problem, "放不下") || len(r.Alternatives) == 0 {
		t.Errorf("放不下时应说明原因并给出小一些的模型：%+v", r)
	}
	for _, m := range r.Alternatives {
		if m.Fit.State != api.FitCard {
			t.Errorf("推荐了放不下的 %+v", m)
		}
	}
	// 连不上上游也不报错，只是没有推荐。
	in.Model.Id = "org/missing"
	if a.ok("POST", "/deployments/recommend", in, &r); len(r.Options) != 0 || r.Problem == "" {
		t.Errorf("读不到模型信息：%+v", r)
	}
	in.Model.TokenSecret = "other"
	a.fails(http.StatusNotFound, "POST", "/deployments/recommend", in)
	in.Model.TokenSecret, in.Preset = "", "nope"
	a.fails(http.StatusNotFound, "POST", "/deployments/recommend", in)
}

func TestVision(t *testing.T) { // 2-I2
	t.Parallel()
	for name, c := range map[string]struct {
		config string
		want   bool
	}{
		"Qwen3-VL":   {`{"architectures":["Qwen3VLForConditionalGeneration"],"vision_config":{"depth":24},"text_config":{}}`, true},
		"Qwen3-Omni": {`{"thinker_config":{"vision_config":{"depth":24}}}`, true},
		"Qwen-VL":    {`{"visual":{"layers":1}}`, true},
		"LLaVA":      {`{"mm_vision_tower":"openai/clip"}`, true},
		"只有文字":       {`{"architectures":["Qwen3ForCausalLM"],"num_hidden_layers":2}`, false},
		"空的视觉配置":     {`{"vision_config":null}`, false},
	} {
		var h api.ModelHints
		if readConfig([]byte(c.config), &h); h.Vision == nil || *h.Vision != c.want {
			t.Errorf("%s：得到 %v，应为 %v", name, h.Vision, c.want)
		}
	}
	var h api.ModelHints
	if readConfig([]byte(`<html>`), &h); h.Vision != nil {
		t.Error("读不懂时应该是不知道")
	}
}

// 部署和服务上标明模型能不能看图；读不到 config.json 时是不知道，不影响部署。
func TestVisionOnService(t *testing.T) { // 2-I2
	t.Parallel()
	c := newCluster(t, nil)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/models/org/"):
			_, _ = fmt.Fprintf(w, `{"sha":%q,"pipeline_tag":"text-generation"}`, strings.Repeat("a", 40))
		case strings.HasPrefix(r.URL.Path, "/org/see/"):
			_, _ = fmt.Fprint(w, `{"vision_config":{"depth":1}}`)
		case strings.HasPrefix(r.URL.Path, "/org/text/"):
			_, _ = fmt.Fprint(w, `{"num_hidden_layers":1}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	c.fakeEngine()
	a := c.admin
	var g api.GlobalSettings
	a.ok("GET", "/settings", nil, &g)
	g.Env.Huggingface.Endpoint = hub.URL
	a.ok("PUT", "/settings", g, nil)
	yes, no := true, false
	same := func(x, y *bool) bool { return (x == nil) == (y == nil) && (x == nil || *x == *y) }
	check := func(name string, want *bool) {
		t.Helper()
		var d api.Deployment
		a.ok("GET", "/deployments/"+name, nil, &d)
		var vs []api.Service
		a.ok("GET", "/services", nil, &vs)
		i := slices.IndexFunc(vs, func(v api.Service) bool { return v.Name == name })
		if !same(d.Vision, want) || i < 0 || !same(vs[i].Vision, want) {
			t.Errorf("%s：部署 %v，服务 %+v", name, d.Vision, vs)
		}
	}
	for name, want := range map[string]*bool{"see": &yes, "text": &no, "missing": nil} {
		spec := localSpec()
		spec.Model = api.ModelRef{Source: api.SourceHuggingFace, Id: "org/" + name}
		a.ok("POST", "/deployments", api.DeploymentInput{Name: name, Replicas: ptr(0), Spec: spec}, nil)
		a.ok("POST", "/services", api.ServiceInput{Name: name, Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: name, Weight: 1}}}}, nil)
		check(name, want)
	}
	// 只改参数时保留，换模型时重新识别。
	var d api.Deployment
	a.ok("GET", "/deployments/see", nil, &d)
	d.Spec.Args = append(d.Spec.Args, "--x=1")
	a.ok("PUT", "/deployments/see", api.DeploymentInput{Name: "see", Version: d.Version, Replicas: ptr(0), Spec: d.Spec}, &d)
	check("see", &yes)
	d.Spec.Model.Id = "org/text"
	a.ok("PUT", "/deployments/see", api.DeploymentInput{Name: "see", Version: d.Version, Replicas: ptr(0), Spec: d.Spec}, nil)
	check("see", &no)
}

func TestWeightSize(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		files map[string]int64
		size  int64
		gguf  bool
	}{
		"原始格式不重复算": {map[string]int64{"model-1.safetensors": 5, "model-2.safetensors": 4, "original/consolidated.00.pth": 9, "tokenizer.json": 1}, 9, false},
		"原始格式自带配置": {map[string]int64{"model-1.safetensors": 9, "config.json": 1, "original/config.json": 1, "original/model.safetensors": 9, "metal/model.bin": 9}, 9, false},
		"子目录里的组件":  {map[string]int64{"model.safetensors": 5, "config.json": 1, "speech_tokenizer/config.json": 1, "speech_tokenizer/model.safetensors": 2, "onnx/model.safetensors": 9}, 7, false},
		"其他精度不重复算": {map[string]int64{"model.safetensors": 3, "model.fp32-00001-of-00002.safetensors": 6, "pytorch_model.bin": 3}, 3, false},
		"只有一种精度":   {map[string]int64{"model.fp16.safetensors": 3}, 3, false},
		"没有新格式":    {map[string]int64{"model.pt": 7}, 7, false},
		"多种量化不相加":  {map[string]int64{"m-Q4_K_M.gguf": 5, "m-Q8_0.gguf": 8}, 0, true},
		"附带 GGUF":  {map[string]int64{"model.safetensors": 3, "m-Q8_0.gguf": 8}, 3, false},
	} {
		if w := weightSize(c.files); w.Size != c.size || w.GGUF != c.gguf || w.Pipeline {
			t.Errorf("%s：得到 %+v", name, w)
		}
	}
	// 组件式仓库：FLUX.2-klein-4B 的根目录有合成一个文件的同一份权重，SDXL 每个组件还有 fp16。
	w := weightSize(map[string]int64{
		"model_index.json": 1, "flux.safetensors": 77, "transformer/config.json": 1, "transformer/diffusion_pytorch_model.safetensors": 77, "transformer/diffusion_pytorch_model.fp16.safetensors": 38,
		"text_encoder/config.json": 1, "text_encoder/model-1.safetensors": 50, "text_encoder/model-2.safetensors": 30, "vae/config.json": 1, "vae/diffusion_pytorch_model.safetensors": 2,
	})
	if w != (weights{Size: 159, Denoiser: 77, Pipeline: true}) {
		t.Errorf("%+v", w)
	}
}

// 图片模型：FLUX.2-klein-4B，真机上峰值 19.5 GiB；生成部分逐层放到内存后 13.6 GiB。
// 几种卡混用：推荐的放置和写出来的部署，都不能落到放不下的卡上。
func TestRecommendMixedCards(t *testing.T) { // 2-H6
	t.Parallel()
	mixed := []int64{24, 48, 80, 141}
	check := func(name string, cards []int64, h api.ModelHints, engine string, floor func(devices int) int64) (pinned, free int) {
		t.Helper()
		s := newSim(t, 2, 4, 2, 2)
		for i, m := range cards {
			setMemory(s.w.Nodes[fmt.Sprintf("n%d", i+1)], m*gb)
		}
		r := estimate(t, s.w, h, defaultPreset, engine)
		if len(r.Options) == 0 {
			t.Errorf("%s：没有推荐：%s", name, r.Problem)
		}
		for _, o := range r.Options {
			res := o.Input.Spec.Resources
			if res.MemoryBudget != "" {
				continue // 共享一张卡时，调度按预算找卡
			}
			need := floor(max(res.Layout.Tp, 1) * max(res.Layout.Pp, 1))
			if o.Placement.Node == "n1" && cards[0]*gb*9/10 < need {
				t.Errorf("%s：%s 每张卡至少要 %s，放到了 %d GiB 的卡上", name, o.Tier, gib(need), cards[0])
			}
			switch {
			case res.DeviceModel != "":
				pinned++
				if !strings.Contains(strings.Join(o.Reasons, " "), "只用 "+res.DeviceModel) {
					t.Errorf("%s：%s 限定了型号，没有说明", name, o.Tier)
				}
			case cards[0]*gb*9/10 < need:
				t.Errorf("%s：%s 没有限定型号，以后可能放到 %d GiB 的卡上", name, o.Tier, cards[0])
			default:
				free++
			}
		}
		return pinned, free
	}
	pinned, free := 0, 0
	for size := int64(4); size <= 200; size += 7 {
		h := qwen8
		h.SizeBytes = size * gb
		p, _ := check(fmt.Sprintf("对话 %d GiB", size), mixed, h, "vllm", func(n int) int64 { return h.SizeBytes / int64(n) })
		pinned += p
		// 卡都一样大时不限定，坏了一张还能换到别的卡。
		same, f := check(fmt.Sprintf("一种卡，%d GiB", size), []int64{80, 80, 80, 80}, h, "vllm", func(n int) int64 { return h.SizeBytes / int64(n) })
		if same > 0 {
			t.Errorf("只有一种卡，不该限定型号：%d GiB", size)
		}
		free += f
	}
	h := api.ModelHints{Type: "image", SizeBytes: 40 * gb}
	p, _ := check("图片", mixed, h, "vllm-omni-image", func(int) int64 { return h.SizeBytes })
	if pinned == 0 || free == 0 || p != 1 {
		t.Errorf("限定型号的 %d 个，不限定的 %d 个，图片 %d 个", pinned, free, p)
	}
}

func TestRecommendImage(t *testing.T) { // 2-I4
	t.Parallel()
	klein := api.ModelHints{Type: "image", SizeBytes: 15_964_000_000, DenoiserBytes: 7_751_000_000}
	unknown := klein
	unknown.DenoiserBytes = 0
	for name, c := range map[string]struct {
		hints   api.ModelHints
		memory  int64
		edit    func(*sim)
		want    string
		need    float64 // GiB
		offload bool
		problem string
	}{
		"整卡放得下":     {hints: klein, memory: 24 * gb, want: "balanced=1卡/0", need: 19.9},
		"放不下就放到内存":  {hints: klein, memory: 16 * gb, want: "lean=1卡/0", need: 13.6, offload: true},
		"分不出生成部分":   {hints: unknown, memory: 16 * gb, problem: "至少要约 19.9 GiB 显存；"},
		"放到内存也放不下":  {hints: klein, memory: 12 * gb, problem: "至少要约 13.7 GiB 显存，这已经把生成部分放到了内存"},
		"有人占着就不能整卡": {hints: klein, memory: 24 * gb, edit: other(4 * gb), problem: "现在没有空闲的卡"},
	} {
		s := newSim(t, 1)
		setMemory(s.w.Nodes["n1"], c.memory)
		if c.edit != nil {
			c.edit(s)
		}
		r := estimate(t, s.w, c.hints, defaultPreset, "vllm-omni-image")
		if got := tiers(r); got != c.want || !strings.Contains(r.Problem, c.problem) || (r.Problem == "") != (c.problem == "") {
			t.Errorf("%s：得到 %q，原因 %q", name, got, r.Problem)
			continue
		}
		for _, o := range r.Options {
			args := strings.Join(o.Input.Spec.Args, " ")
			if m := float64(o.MemoryBytes) / float64(gb); math.Abs(m-c.need) > 0.1 || o.Concurrency != 0 || strings.Contains(args, `"mode":"layer"`) != c.offload {
				t.Errorf("%s：%.1f GiB，%s", name, m, args)
			}
		}
	}
	for size, want := range map[int64]api.HubFitState{0: api.FitUnknown, 14 * gb: api.FitCard, 40 * gb: api.FitUnknown, 80 * gb: api.FitNone} {
		s := newSim(t, 1)
		setMemory(s.w.Nodes["n1"], 24*gb)
		if f := hubFit(&api.HubModel{Type: "image", SizeBytes: size}, s.w.cards(Request{})); f.State != want {
			t.Errorf("%d：%+v", size/gb, f)
		}
	}
}

func TestHubFit(t *testing.T) {
	t.Parallel()
	cards := []card{{free: 24 * gb}}
	for name, c := range map[string]struct {
		m    api.HubModel
		want api.HubFitState
	}{
		"放得下":         {api.HubModel{SizeBytes: 16 * gb, Params: 8 * gb}, api.FitCard},
		"可能含重复的权重":    {api.HubModel{SizeBytes: 32 * gb, Params: 8 * gb}, api.FitUnknown},
		"按参数量算也放不下":   {api.HubModel{SizeBytes: 120 * gb, Params: 32 * gb}, api.FitNone},
		"没有参数量":       {api.HubModel{SizeBytes: 32 * gb}, api.FitNone},
		"GGUF 不按总大小算": {api.HubModel{SizeBytes: 32 * gb, Fit: ggufFit}, api.FitUnknown},
	} {
		if f := hubFit(&c.m, cards); f.State != c.want {
			t.Errorf("%s：得到 %+v", name, f)
		}
	}
}

func TestMergePages(t *testing.T) {
	t.Parallel()
	page := func(total int64, more bool, ids ...string) api.HubPage {
		p := api.HubPage{Total: total, More: more}
		for i, id := range ids {
			p.Items = append(p.Items, api.HubModel{Id: id, Downloads: int64(len(id)*10 - i)})
		}
		return p
	}
	ids := func(p api.HubPage) (out []string) {
		for _, m := range p.Items {
			out = append(out, m.Id)
		}
		return out
	}
	a, b := page(30, true, "a", "bbb", "both"), page(5, false, "both", "cc")
	if got := mergePages([]api.HubPage{a, b}, ""); !slices.Equal(ids(got), []string{"a", "both", "bbb", "cc"}) || got.Total != 35 || !got.More {
		t.Errorf("交错排列不对：%+v", got)
	}
	if got := mergePages([]api.HubPage{a, b}, "downloads"); !slices.Equal(ids(got), []string{"both", "bbb", "cc", "a"}) {
		t.Errorf("按下载量排得不对：%v", ids(got))
	}
	if got := mergePages([]api.HubPage{page(-1, false), b}, ""); got.Total != -1 || got.More || len(got.Items) != 2 {
		t.Errorf("总数不知道时应是 -1：%+v", got)
	}
}

// 说放不下时，写出来的“需要”一定比“剩余”大。
func TestShortageText(t *testing.T) {
	t.Parallel()
	numbers := regexp.MustCompile(`([\d.]+) GiB.*?([\d.]+) GiB`)
	check := func(text string) {
		t.Helper()
		var need, free float64
		if m := numbers.FindStringSubmatch(text); m != nil {
			_, _ = fmt.Sscan(m[1]+" "+m[2], &need, &free)
		}
		if need <= free {
			t.Errorf("前后矛盾：%s", text)
		}
	}
	s := newSim(t, 1)
	setMemory(s.w.Nodes["n1"], 24*gb)
	s.w.Nodes["n1"].Devices[0].other = 16 * gb
	short := 0
	for size := 3 * gb; size < 7*gb; size += gb / 50 {
		h := qwen8
		h.SizeBytes = size
		if r := estimate(t, s.w, h, defaultPreset, "vllm"); r.Problem != "" {
			short++
			check(r.Problem)
		}
		if f := fit(size, false, s.w.cards(Request{})); f.State == api.FitNone {
			check(f.Text)
		}
	}
	if short == 0 || short == 200 {
		t.Fatalf("应跨过放得下和放不下的分界：%d", short)
	}
}

// 仓库带有自己的代码时，在下载之前就提醒。
func TestRemoteCodeHint(t *testing.T) {
	for config, want := range map[string]bool{
		`{"architectures":["NanbeigeForCausalLM"],"auto_map":{"AutoConfig":"configuration_nanbeige.NanbeigeConfig"}}`: true,
		`{"architectures":["Qwen3ForCausalLM"]}`:                 false,
		`{"architectures":["Qwen3ForCausalLM"],"auto_map":null}`: false,
		`{"architectures":["Qwen3ForCausalLM"],"auto_map":{}}`:   false,
	} {
		var h api.ModelHints
		if readConfig([]byte(config), &h); h.RemoteCode != want || (len(h.Warnings) > 0) != want {
			t.Errorf("%s：%v %v", config, h.RemoteCode, h.Warnings)
		}
	}
}

// 用户可以改每个副本几张卡、几个副本；一台机器放不下时自动分到几台。
func TestRecommendCounts(t *testing.T) { // 2-J4
	h := qwen8
	run := func(size int64, in api.RecommendInput, engine string, nodes ...int) api.Recommendation {
		t.Helper()
		s := newSim(t, nodes...)
		for _, n := range s.w.Nodes {
			setMemory(n, 24*gb)
		}
		h := h
		h.SizeBytes = size
		in.Model = api.ModelRef{Source: api.SourceHuggingFace, Id: "o/m"}
		e := &estimator{world: s.w, ev: builtinEngine(t, engine), hints: &h, in: in, preset: api.Preset{Title: "通用", Values: map[string]string{"context_length": "32768"}, Concurrency: 4}}
		e.launch = newLaunchPlan(e.ev, "o/m")
		var out api.Recommendation
		if err := e.run(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	layouts := func(r api.Recommendation) string {
		var out []string
		for _, o := range r.Options {
			l := o.Input.Spec.Resources.Layout
			out = append(out, fmt.Sprintf("%s tp%d pp%d 台%d", o.Tier, l.Tp, max(l.Pp, 1), max(len(o.Placement.Members), 1)))
		}
		return strings.Join(out, "，")
	}
	for name, c := range map[string]struct {
		got  api.Recommendation
		want string
		text string
	}{
		"一台放得下就不拆":   {run(60*gb, api.RecommendInput{}, "vllm", 4, 4), "balanced tp4 pp1 台1", ""},
		"一台放不下，分到两台": {run(60*gb, api.RecommendInput{}, "vllm", 2, 2), "balanced tp2 pp2 台2", "分到 2 台，每台 2 张"},
		"分到三台":       {run(50*gb, api.RecommendInput{}, "vllm", 1, 1, 1), "balanced tp1 pp3 台3", "分到 3 台"},
		"几台加起来也放不下":  {run(400*gb, api.RecommendInput{}, "vllm", 2, 2), "", "放不下"},
		"指定四张":       {run(16*gb, api.RecommendInput{Devices: 4}, "vllm", 4), "balanced tp4 pp1 台1", "按你选的，用 4 张"},
		"指定的张数一台不够":  {run(16*gb, api.RecommendInput{Devices: 4}, "vllm", 2, 2), "balanced tp2 pp2 台2", ""},
		"张数除不尽注意力头":  {run(16*gb, api.RecommendInput{Devices: 3}, "vllm", 4), "", "32 个注意力头"},
		"卡不够":        {run(16*gb, api.RecommendInput{Devices: 8}, "vllm", 4), "", "要 8 张空闲的同型号卡"},
		"指定一张":       {run(60*gb, api.RecommendInput{Devices: 1}, "vllm", 4), "", "放不下"},
	} {
		if got := layouts(c.got); !strings.HasPrefix(got, c.want) || c.want == "" && got != "" {
			t.Errorf("%s：得到 %s，应为 %s", name, got, c.want)
		}
		text := c.got.Problem
		for _, o := range c.got.Options {
			text += strings.Join(o.Reasons, " ")
		}
		if !strings.Contains(text, c.text) {
			t.Errorf("%s：没有说明“%s”：%s", name, c.text, text)
		}
	}
	r := run(16*gb, api.RecommendInput{Replicas: 3, Devices: 2}, "vllm", 4)
	if len(r.Options) == 0 || *r.Options[0].Input.Replicas != 3 || !strings.Contains(strings.Join(r.Options[0].Reasons, " "), "只放得下 2 个副本，其余 1 个会等") {
		t.Errorf("副本数：%+v", r.Options)
	}
	if r = run(16*gb, api.RecommendInput{Replicas: 2, Devices: 2}, "vllm", 4); strings.Contains(strings.Join(r.Options[0].Reasons, " "), "只放得下") {
		t.Errorf("放得下时不该提醒：%v", r.Options[0].Reasons)
	}
}

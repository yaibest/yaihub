// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/recipes"
	"github.com/yaibest/yaihub/internal/store"
)

// 估算用的常数，见 docs/design/15-easy-deploy.md#怎么算。
const (
	baseOverhead    = 3 << 29   // 每张卡的额外显存：CUDA 上下文、图捕获、激活值，至少 1.5 GiB
	visionExtra     = 2 << 30   // 能看图的模型每张卡再加这么多：引擎启动时按最大的图片预留
	encoderOverhead = 3 << 28   // 编码器结构的向量、重排模型每张卡的额外显存：没有 KV 缓存，激活值也小
	imageOverhead   = 5 << 30   // 图片模型生成时另占的显存，实测 4.6 GiB。见 docs/design/16-modalities.md#3-生成图片
	offloadOverhead = 6 << 30   // 生成部分逐层放到内存时，卡上还要留几层，实测 5.9 GiB
	minPool         = 512 << 20 // KV 缓存至少留这么多，否则引擎起不来
	leanContext     = 8192
	defaultContext  = 32768
	wholeUse        = 0.9 // 整卡副本，引擎默认大约用掉整张卡的九成
	budgetStep      = 512 << 20
	defaultPreset   = "general"
)

// card 是一张能用的卡和它现在剩多少显存。
type card struct {
	*Device
	free  int64 // 能分给一个共享副本的显存
	whole bool  // 现在能整卡分配
}

// cards 列出满足放置要求的卡和剩余显存。
func (w *World) cards(req Request) []card {
	u := w.usage(nil)
	var out []card
	for _, name := range catalog.SortedKeys(w.Nodes) {
		n := w.Nodes[name]
		if nodeReject(n, req) != "" {
			continue
		}
		for _, d := range n.Devices {
			if deviceReject(d, req) != "" || d.measuring {
				continue
			}
			c := card{Device: d, whole: !u.taken(d.UUID) && !w.outsideFull(d)}
			if !u.whole[d.UUID] {
				c.free = max(w.sharedLimit(d)-u.shared[d.UUID]-d.other, 0)
			}
			out = append(out, c)
		}
	}
	return out
}

// wholeGroup 找一组同一节点、同一型号、现在就空着的卡，perCard 是 n 张卡时每张卡要用的显存。
func wholeGroup(cards []card, heads int, perCard func(n int) int64) (n int, memory int64) {
	g := groupOf(cards, heads, 0, perCard)
	return g.devices, g.memory
}

// groupOf 同 wholeGroup；only 不为 0 时只考虑正好这么多张。
func groupOf(cards []card, heads, only int, perCard func(n int) int64) (best group) {
	type key struct {
		node, model string
		memory      int64
	}
	free := map[key]int{}
	most := 0
	for _, c := range cards {
		if c.whole {
			k := key{c.Node, c.Info.Model, c.Info.MemoryBytes}
			free[k]++
			most = max(most, free[k])
		}
	}
	for n := max(only, 1); n <= most && (only == 0 || n == only); n *= 2 {
		if heads > 0 && heads%n != 0 {
			continue
		}
		need := perCard(n)
		for k, count := range free {
			// 几种卡都放得下时用显存小的，把大卡留给大模型；一样大时按型号的名字，每次结果相同。
			if count >= n && float64(need) <= float64(k.memory)*wholeUse && (best.devices == 0 || cmp.Or(cmp.Compare(k.memory, best.memory), cmp.Compare(k.model, best.model)) < 0) {
				best = group{n, 1, k.memory, k.model, need}
			}
		}
		if best.devices > 0 {
			return best
		}
	}
	return group{}
}

// group 是一个副本用的一组整卡。devices 是总数，平均分在 nodes 台机器上；memory、model 是每张卡的显存和型号，need 是每张卡至少要用多少。
type group struct {
	devices, nodes int
	memory         int64
	model          string
	need           int64
}

// across 找分在几台机器上的一组卡：每台张数相同、型号相同，总数最少；一台放不下时才用。
// only、count 不为 0 时，只考虑正好这么多张、这么多台。
func across(cards []card, heads, only, count int, perCard func(n int) int64) (best group) {
	type key struct {
		model  string
		memory int64
	}
	free := map[key]map[string]int{}
	for _, c := range cards {
		if c.whole {
			k := key{c.Info.Model, c.Info.MemoryBytes}
			if free[k] == nil {
				free[k] = map[string]int{}
			}
			free[k][c.Node]++
		}
	}
	for k, nodes := range free {
		for m := 2; m <= len(nodes); m++ {
			if count > 0 && m != count {
				continue
			}
			counts := slices.Sorted(maps.Values(nodes))
			most := counts[len(counts)-m] // 有 m 台机器至少空着这么多张
			for per := 1; per <= most; per++ {
				n := per * m
				if only > 0 && n != only || only == 0 && per&(per-1) != 0 || heads > 0 && heads%per != 0 {
					continue
				}
				if float64(perCard(n)) <= float64(k.memory)*wholeUse && (best.devices == 0 || n < best.devices || n == best.devices && cmp.Or(cmp.Compare(m, best.nodes), cmp.Compare(k.memory, best.memory), cmp.Compare(k.model, best.model)) < 0) {
					best = group{n, m, k.memory, k.model, perCard(n)}
				}
			}
		}
	}
	return best
}

// group 找放得下的一组整卡：先在一台机器里找，放不下再分到几台机器上。
func (e *estimator) group(perCard func(n int) int64) group {
	if e.in.Nodes <= 1 {
		if g := groupOf(e.cards, e.hints.AttentionHeads, e.in.Devices, perCard); g.devices > 0 {
			return g
		}
	}
	if e.ev.MultiNode == nil || !e.chat || e.in.Nodes == 1 {
		return group{}
	}
	return across(e.cards, e.hints.AttentionHeads, e.in.Devices, e.in.Nodes, perCard)
}

// slack 是共享一张卡时多留的显存：预算换算成比例参数时舍到整张卡的百分之一；
// 引擎能用的总量又比驱动报的少约百分之二，预算也按比例少拿到这么多。
func (c card) slack(need int64) int64 {
	if c.Device == nil {
		return 0
	}
	return c.Info.MemoryBytes/100 + need/50
}

func maxFree(cards []card) (best card) {
	for _, c := range cards {
		if best.Device == nil || c.free > best.free {
			best = c
		}
	}
	return best
}

// overheadOf 是每张卡除权重和 KV 缓存以外要留的显存。
func overheadOf(vision bool) int64 {
	if vision {
		return baseOverhead + visionExtra
	}
	return baseOverhead
}

// fit 只按权重粗略判断放不放得下，用在搜索结果里。
func fit(size int64, vision bool, cards []card) api.HubFit {
	switch {
	case size <= 0:
		return api.HubFit{State: api.FitUnknown, Text: "上游没有给出大小"}
	case len(cards) == 0:
		return api.HubFit{State: api.FitUnknown, Text: "现在没有可用的加速卡"}
	}
	need := func(n int) int64 { return size/int64(n) + overheadOf(vision) + minPool }
	best := maxFree(cards)
	if best.free >= need(1)+best.slack(need(1)) {
		return api.HubFit{State: api.FitCard, Text: "一张卡放得下"}
	}
	if n, _ := wholeGroup(cards, 0, need); n == 1 {
		return api.HubFit{State: api.FitCard, Text: "一张卡放得下"}
	} else if n > 1 {
		return api.HubFit{State: api.FitCards, Text: fmt.Sprintf("要 %d 张空闲的卡", n)}
	}
	return api.HubFit{State: api.FitNone, Text: fmt.Sprintf("放不下：约需 %s，单张卡最多剩 %s", gibUp(need(1)+best.slack(need(1))), gibDown(best.free))}
}

// imageFit 判断图片模型：只能放在一张空闲的整卡上，放不下时还可以把生成部分放到内存。
func imageFit(size int64, cards []card) api.HubFit {
	switch {
	case size <= 0:
		return api.HubFit{State: api.FitUnknown, Text: "上游没有给出大小"}
	case len(cards) == 0:
		return api.HubFit{State: api.FitUnknown, Text: "现在没有可用的加速卡"}
	case !slices.ContainsFunc(cards, func(c card) bool { return c.whole }):
		return api.HubFit{State: api.FitNone, Text: "要一张空闲的整卡，现在没有"}
	case wholeCard(cards, size+imageOverhead).devices > 0:
		return api.HubFit{State: api.FitCard, Text: "一张卡放得下"}
	case wholeCard(cards, size/3+offloadOverhead).devices > 0: // 生成部分通常占一半以上，仓库里还可能有重复的权重
		return api.HubFit{State: api.FitUnknown, Text: "可能要把部分权重放到内存"}
	}
	return api.HubFit{State: api.FitNone, Text: fmt.Sprintf("放不下：约需 %s", gibUp(size+imageOverhead))}
}

// 说明放不下时，需要的往上取、剩下的往下取，免得四舍五入后看起来放得下。
func gibUp(n int64) string   { return fmt.Sprintf("%.1f GiB", math.Ceil(float64(n)/(1<<30)*10)/10) }
func gibDown(n int64) string { return fmt.Sprintf("%.1f GiB", math.Floor(float64(n)/(1<<30)*10)/10) }

// 模型类型对应的推理接口，用来挑引擎。
var typeEndpoints = map[string]string{"chat": "chat", "embedding": "embeddings", "rerank": "rerank", "asr": "transcriptions", "tts": "speech", "image": "images"}

// pickEngine 选引擎：能提供这类接口的里面，优先模型配方里写在前面的，再优先接口最全的。
func (s *Server) pickEngine(ctx context.Context, in api.RecommendInput, h *api.ModelHints) (*engineVersion, error) {
	if in.Engine != "" && in.EngineVersion != "" {
		return getEngineVersion(ctx, s.db, in.Engine, in.EngineVersion)
	}
	all, err := store.Many[engineVersion](ctx, s.db, `SELECT DISTINCT ON (engine) * FROM engine_versions WHERE $1='' OR engine=$1 ORDER BY engine, created_at DESC, name DESC`, in.Engine)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, notFound("引擎", in.Engine)
	}
	want := typeEndpoints[cmp.Or(string(h.Type), "chat")]
	rank := func(e *engineVersion) [3]int {
		k := [3]int{1, len(h.Recipe.Engines), -len(e.Spec.Endpoints)}
		if slices.Contains(e.Spec.Endpoints, want) {
			k[0] = 0
		}
		if i := slices.IndexFunc(h.Recipe.Engines, func(r api.RecipeArgs) bool { return r.Engine == e.Engine }); i >= 0 {
			k[1] = i
		}
		return k
	}
	best := slices.MinFunc(all, func(a, b engineVersion) int {
		x, y := rank(&a), rank(&b)
		return slices.Compare(x[:], y[:])
	})
	return &best, nil
}

// RecommendDeployment 给出几档配置。只推荐，不拦截：算不出来时说明原因，用户仍可以自定义部署。
func (s *Server) RecommendDeployment(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.Recommendation, error) {
		var in api.RecommendInput
		if err := readJSON(w, r, &in); err != nil {
			return api.Recommendation{}, err
		}
		return s.recommendDeployment(r.Context(), in)
	}()
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) recommendDeployment(ctx context.Context, in api.RecommendInput) (api.Recommendation, error) {
	out := api.Recommendation{Options: []api.RecommendOption{}, Notes: []string{}, Alternatives: []api.HubModel{}}
	in.Preset = cmp.Or(in.Preset, defaultPreset)
	pasted, err := s.readCommand(ctx, &in)
	if err != nil {
		return out, err
	}
	switch {
	case in.Model.Id == "":
		return out, invalid("model 和 command 要写一个")
	case in.Nodes < 0 || in.Nodes > 64 || in.Nodes > 1 && in.Devices > 0 && in.Devices%in.Nodes != 0:
		return out, invalid("每个副本 %d 张卡，不能平均分到 %d 台机器", in.Devices, in.Nodes)
	case in.Replicas < 0 || in.Replicas > 64 || in.Devices < 0 || in.Devices > 1024:
		return out, invalid("副本数应在 1 到 64 之间，每个副本的卡数应在 1 到 1024 之间")
	}
	if err := checkSecret(ctx, s.db, in.Model.TokenSecret, api.SecretToken); err != nil {
		return out, err
	}
	project, err := resolveProject(ctx, s.db, in.Project, "")
	if err != nil {
		return out, err
	}
	preset, err := s.presetIn(ctx, in.Preset, project)
	if err != nil {
		return out, err
	}
	if err := checkSecretProject(ctx, s.db, project, &api.DeploymentSpec{Model: in.Model}); err != nil {
		return out, err
	}
	env, _ := s.effective(nil, nil)
	h := s.identify(ctx, in.Model, env, "")
	matched, profiles, err := s.officialRecipe(ctx, in.Model.Id)
	if err != nil {
		return out, err
	}
	var official *recipes.Recipe
	if len(matched) > 0 {
		official = matched[0]
	}
	builtin := s.builtinRecipe(&h, in.Model)
	if official != nil && (in.Engine == "" || in.Engine == officialEngine) && (builtin == nil || !builtin.Override) {
		h.Recipe = api.Recipe{Name: official.ID, Title: modelTitle(official), Source: "vLLM 官方配方", Engines: []api.RecipeArgs{{Engine: officialEngine, Args: []string{}}}}
	} else {
		official = nil
		if builtin != nil {
			h.Recipe = *builtin
		}
	}
	if in.Model.Source == api.SourceImported && h.SizeBytes == 0 {
		if err := s.db.QueryRow(ctx, `SELECT coalesce(max(size_bytes), 0) FROM models WHERE source=$1 AND name=$2 AND revision=$3`, in.Model.Source, in.Model.Id, in.Model.Revision).Scan(&h.SizeBytes); err != nil {
			return out, err
		}
	}
	ev, err := s.pickEngine(ctx, in, &h)
	if err != nil {
		return out, err
	}
	if official != nil && ev.Engine == officialEngine && in.EngineVersion == "" {
		if ev, err = s.newEnough(ctx, ev, official, in.Model.Id); err != nil {
			return out, err
		}
	}
	world, err := s.loadWorld(ctx, s.db)
	if err != nil {
		return out, err
	}
	h.SuggestedDevices = suggestDevices(&h, world)
	out.Model, out.Ref, out.Engine, out.EngineVersion, out.Preset = h, in.Model, ev.Engine, ev.Name, in.Preset
	plan := newLaunchPlan(&ev.Spec, in.Model.Id)
	plan.useImage, plan.chosen = in.UseImage, in.EngineVersion != ""
	switch {
	case pasted != nil:
		if ev.Engine != officialEngine {
			official = nil
		}
		plan.usePasted(pasted, in.Command, official, profiles)
		out.Service = pasted.Served
		out.Notes = append(out.Notes, pasted.General...)
		if official == nil {
			out.Notes = append(out.Notes, "官方配方里没有这个模型，分不清命令里哪些参数只适合某些卡。命令可能是给别的卡写的，起不来时先看这些参数")
		}
	case official != nil && ev.Engine == officialEngine:
		plan.useOfficial(official, profiles, s.recipesURL(), in.Features)
	default:
		if i := slices.IndexFunc(h.Recipe.Engines, func(r api.RecipeArgs) bool { return r.Engine == ev.Engine }); i >= 0 {
			plan.useBuiltin(&h.Recipe, h.Recipe.Engines[i].Args)
			if n := h.Recipe.Engines[i].Note; n != "" {
				out.Notes = append(out.Notes, n)
			}
		}
	}
	e := &estimator{world: world, ev: &ev.Spec, hints: &h, preset: preset, in: in, project: project, launch: plan}
	if err := e.run(&out); err != nil {
		return out, err
	}
	if out.Problem != "" && h.SizeBytes > 0 && len(e.cards) > 0 {
		out.Alternatives = s.smaller(ctx, in.Model, string(h.Type), h.SizeBytes, e.cards)
	}
	if out.Launch.Kind == api.LaunchNone {
		out.Commands = s.readmeCommands(ctx, in.Model, env, h.Revision)
	}
	if in.Model.Source == api.SourceHuggingFace || in.Model.Source == api.SourceModelScope {
		out.Siblings = plan.siblings(matched, e.cards, len(out.Options) == 0)
	}
	return out, nil
}

// estimator 按公式算出几档配置，不访问数据库和网络。
type estimator struct {
	world   *World
	ev      *api.EngineVersionSpec
	hints   *api.ModelHints
	preset  api.Preset
	in      api.RecommendInput
	project string

	cards    []card
	size     int64 // 权重载入后占的显存
	overhead int64
	kv       int64 // 每个 token 的 KV；0 表示不知道，或这类模型不需要
	pooled   bool  // 向量、重排
	encoder  bool  // 编码器结构，没有 KV 缓存
	chat     bool
	image    bool
	name     string
	launch   *launchPlan
	values   map[string]string
}

// plan 是一档还没放置的配置。
type plan struct {
	tier        api.RecommendOptionTier
	title       string
	devices     int   // 整卡时的卡数；0 表示共享一张卡
	budget      int64 // 共享一张卡时的显存预算
	memory      int64 // 每张卡预计占用
	context     int
	concurrency float64
	offload     bool            // 把生成部分逐层放到内存
	model       string          // 只用这种型号的卡
	card        string          // 整卡时，按哪种卡算的
	need        int64           // 整卡时，每张卡至少要用多少显存
	layout      *catalog.Layout // 不为空时照它，否则用 devices 张卡做张量并行
	reasons     []string
}

// pool 是放下 n 个用满上下文的请求要多少 KV 缓存；不知道结构时按权重的三成留。
func (e *estimator) pool(context int, n float64) int64 {
	if e.encoder {
		return 0
	}
	if e.kv == 0 {
		return max(e.size*3/10, minPool)
	}
	return max(int64(float64(e.kv)*float64(context)*n), minPool)
}

func (e *estimator) need(devices, context int, n float64) int64 {
	return (e.size+e.pool(context, n))/int64(devices) + e.overhead
}

// holds 反过来算：每张卡给 memory 时，能放下几个用满上下文的请求。
func (e *estimator) holds(devices, context int, memory int64) float64 {
	if e.kv == 0 || context == 0 {
		return 0
	}
	left := (memory-e.overhead)*int64(devices) - e.size
	return math.Floor(float64(left)/float64(e.kv*int64(context))*10) / 10
}

func (e *estimator) run(out *api.Recommendation) error {
	h := e.hints
	rev := &Revision{Deployment: "", Engine: *e.ev, Project: e.world.Projects[e.project]}
	req, err := NewRequest(rev)
	if err != nil {
		return err
	}
	e.cards = e.world.cards(req)
	e.chat = h.Type == "" || h.Type == "chat"
	e.pooled = h.Type == "embedding" || h.Type == "rerank"
	e.image = h.Type == "image"
	e.size = h.SizeBytes
	vision := h.Vision != nil && *h.Vision
	e.overhead = overheadOf(vision)
	if vision {
		out.Notes = append(out.Notes, fmt.Sprintf("模型能看图，每张卡多留了 %s 处理图片", gib(visionExtra)))
	}
	if e.pooled {
		// 32 位的权重，引擎默认转成 16 位再加载。
		if h.Dtype == "float32" {
			e.size /= 2
			out.Notes = append(out.Notes, "仓库里是 32 位权重，引擎按 16 位加载，显存按文件大小的一半算")
		}
		if e.encoder = strings.Contains(strings.ToLower(h.Architecture), "bert"); e.encoder {
			e.overhead = encoderOverhead
		}
	}
	if e.ev.MemoryOverhead != "" {
		if x, err := catalog.ParseSize(e.ev.MemoryOverhead); err == nil {
			e.overhead = max(e.overhead, x)
		}
	}
	limit := 0
	if e.pooled && !e.encoder && h.ContextLength > 0 {
		// 引擎启动时要求 KV 缓存放得下一个最长的请求。
		e.kv, limit = h.KvBytesPerToken, h.ContextLength
	}
	if e.chat {
		e.kv = h.KvBytesPerToken
		if limit, _ = strconv.Atoi(e.preset.Values[catalog.ParamContext]); limit <= 0 {
			limit = defaultContext // 用户存的预设可以不写上下文，或写成引擎自己的格式
		}
		if h.ContextLength > 0 && h.ContextLength < limit {
			limit = h.ContextLength
			out.Notes = append(out.Notes, fmt.Sprintf("模型最长支持 %s token，上下文长度按它来", kilo(limit)))
		}
		if e.kv == 0 {
			out.Notes = append(out.Notes, "这个模型的 KV 缓存结构特殊，或读不到配置，无法估算并发")
		}
	}
	e.name = e.world.freeName(e.in.Name, e.in.Model.Id)
	e.values = map[string]string{}
	if e.chat {
		for k, v := range e.preset.Values {
			e.values[k] = v
		}
		if _, skipped := catalog.ParamArgs(e.ev, e.values); len(skipped) > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%s 没有这个预设里的 %s，已跳过", cmp.Or(e.ev.Title, e.ev.Engine), paramTitles(skipped)))
		}
	}
	e.describe(out)
	switch {
	case h.SizeBytes <= 0:
		out.Problem = "读不到模型大小，算不出推荐配置。可以自定义部署，由引擎判断能不能运行"
		return nil
	case len(e.cards) == 0:
		out.Problem = "现在没有能用的加速卡：节点不在线、已封锁，或和引擎要求的驱动、型号不匹配"
		return nil
	}
	plans := e.plans(limit)
	if p, ok := e.pasted(limit); ok {
		plans = append(slices.DeleteFunc(plans, func(p plan) bool { return p.tier == api.TierBalanced }), p)
	}
	if p, ok := e.official(); ok {
		plans = append([]plan{p}, plans...)
	}
	for _, p := range plans {
		o, wait, err := e.place(p)
		if err != nil {
			return err
		}
		if o == nil {
			if len(out.Options) == 0 {
				out.Problem = wait
			}
			continue
		}
		out.Problem = ""
		out.Options = append(out.Options, *o)
	}
	if len(out.Options) == 0 && out.Problem == "" {
		out.Problem = e.shortage()
	}
	return nil
}

func (e *estimator) shortage() string {
	if e.image {
		return e.imageShortage()
	}
	best := maxFree(e.cards)
	low := min(leanContext, cmp.Or(e.hints.ContextLength, leanContext))
	if m := e.in.Nodes; m > 1 {
		switch {
		case e.ev.MultiNode == nil:
			return fmt.Sprintf("引擎版本 %s %s 没有声明 multi_node，不能跨节点", e.ev.Engine, e.ev.Name)
		case !e.chat:
			return "这类模型不大，不用分到几台机器上"
		case e.in.Devices > 0:
			return fmt.Sprintf("放不下：要 %d 台机器，每台 %d 张空闲的同型号卡，每张至少约 %s 显存，现在没有", m, e.in.Devices/m, gibUp(e.need(e.in.Devices, low, 1)))
		}
		return fmt.Sprintf("放不下：没有 %d 台机器空着同型号、加起来够用的卡", m)
	}
	if d := e.in.Devices; d > 1 {
		msg := fmt.Sprintf("放不下：要 %d 张空闲的同型号卡，每张至少约 %s 显存，现在没有", d, gibUp(e.need(d, low, 1)))
		if h := e.hints.AttentionHeads; h > 0 && h%d != 0 {
			msg += fmt.Sprintf("。模型有 %d 个注意力头，一台机器里用的张数要能整除它", h)
		}
		return msg
	}
	need := e.need(1, low, 1)
	need += best.slack(need)
	msg := fmt.Sprintf("放不下：至少要约 %s 显存，现在单张卡最多剩 %s（%s 的卡 %d）", gibUp(need), gibDown(best.free), best.Node, best.Index)
	if best.other > 0 {
		msg += fmt.Sprintf("，平台外的程序占着 %s", gib(best.other))
	}
	if len(e.ev.MemoryBudgetArgs) == 0 {
		msg += "。这个引擎不能限制显存，要一张空闲的整卡"
	}
	return msg
}

// plans 算出要尝试的各档，从省到多。
func (e *estimator) plans(limit int) []plan {
	if e.image {
		return e.imagePlans()
	}
	var out []plan
	best := maxFree(e.cards)
	free := int64(0) // 不能限制显存的引擎不推荐共享
	if len(e.ev.MemoryBudgetArgs) > 0 && best.Device != nil && e.in.Devices <= 1 && e.in.Nodes <= 1 {
		free = min(best.free, int64(float64(best.Info.MemoryBytes)*wholeUse)) // 共享给的不会比整张卡能用的还多
	}
	round := func(n int64) int64 {
		step := int64(budgetStep)
		if n < 4<<30 {
			step = 100 << 20 // 小模型按半 GiB 取整会多占很多
		}
		return min((n+step-1)/step*step, free/(100<<20)*(100<<20))
	}
	share := func(tier api.RecommendOptionTier, title string, context int, n float64) (plan, bool) {
		need := e.need(1, context, n)
		need += best.slack(need)
		if need > free {
			return plan{}, false
		}
		b := round(need)
		return plan{tier: tier, title: title, budget: b, memory: b, context: context, concurrency: e.holds(1, context, b)}, true
	}

	low := min(leanContext, limit)
	if e.pooled {
		low = limit // 默认不缩短模型支持的长度
	}
	lean, hasLean := share(api.TierLean, "省资源", low, 1)
	if hasLean {
		lean.reasons = []string{"占用最少，能跑起来，适合试用"}
		out = append(out, lean)
	}

	// 均衡：先按预设的目标；放不下时先减并发，再减上下文。
	target := e.preset.Concurrency
	if e.pooled {
		target = 1
	}
	context, n := limit, target
	try := func() (plan, bool) {
		p, ok := share(api.TierBalanced, "均衡", context, n)
		g := e.group(func(d int) int64 { return e.need(d, context, n) })
		// 需要的显存过了整卡的六成，再共享也放不下别的，不如给整张卡。
		if g.devices > 0 && (!ok || float64(e.need(1, context, n)) > 0.6*float64(g.memory)) {
			return e.whole(api.TierBalanced, "均衡", g, context), true
		}
		return p, ok
	}
	balanced, ok := try()
	for !ok && (n > 1 || context > leanContext) {
		if n > 1 {
			n = max(n/2, 1)
		} else {
			context = max(context/2, leanContext)
		}
		if balanced, ok = try(); ok && (e.chat || e.pooled && context < limit) {
			why := fmt.Sprintf("显存不够“%s”的目标", e.preset.Title)
			if e.pooled {
				why = "显存放不下一个最长的请求"
			}
			if context < limit {
				why += fmt.Sprintf("，上下文从 %s 减到 %s", kilo(limit), kilo(context))
			} else {
				why += "，并发减少了"
			}
			balanced.reasons = append(balanced.reasons, why)
		}
	}
	if ok && (!hasLean || balanced.memory > lean.memory || balanced.context > lean.context || balanced.devices > 0) {
		if balanced.context == limit && n == target && e.chat {
			balanced.reasons = append(balanced.reasons, fmt.Sprintf("满足“%s”：%s", e.preset.Title, e.preset.Description))
		}
		out = append(out, balanced)
	}

	// 高并发：一组空闲的整卡；没有就用完剩余最多的那张卡。
	var perf plan
	if g := e.group(func(d int) int64 { return e.need(d, cmp.Or(balanced.context, limit), 1) }); g.devices > 0 {
		perf = e.whole(api.TierPerformance, "高并发", g, cmp.Or(balanced.context, limit))
	} else if ok {
		perf = plan{tier: api.TierPerformance, title: "高并发", budget: free / (100 << 20) * (100 << 20), context: balanced.context}
		perf.memory, perf.concurrency = perf.budget, e.holds(1, perf.context, perf.budget)
		perf.reasons = []string{"用完剩余显存最多的那张卡，之后同卡放不下别的副本"}
	}
	if perf.memory*int64(max(perf.devices, 1)) > balanced.memory*int64(max(balanced.devices, 1))*5/4 {
		out = append(out, perf)
	}
	return out
}

// wholeCard 找一张空闲的整卡；没有放得下的返回空的 group。
func wholeCard(cards []card, need int64) group {
	return groupOf(cards, 0, 1, func(int) int64 { return need })
}

// offloaded 是把生成部分逐层放到内存后要的显存；分不出生成部分，或引擎没有这个参数时返回 0。
func (e *estimator) offloaded() int64 {
	args, _ := catalog.ParamArgs(e.ev, map[string]string{catalog.ParamOffload: catalog.OffloadLayer})
	if e.hints.DenoiserBytes <= 0 || len(args) == 0 {
		return 0
	}
	return e.size - e.hints.DenoiserBytes + offloadOverhead
}

// imagePlans 是图片模型的配置。没有 KV 缓存；引擎不能限制显存，所以只用一张整卡，放不下时把生成部分放到内存。
func (e *estimator) imagePlans() []plan {
	need := e.size + imageOverhead
	if g := wholeCard(e.cards, need); g.devices > 0 {
		return []plan{{tier: api.TierBalanced, title: "均衡", devices: 1, card: g.model, need: need, memory: need, reasons: []string{"独占一张空闲的卡，不受别的副本影响"}}}
	}
	need = e.offloaded()
	if g := wholeCard(e.cards, need); need > 0 && g.devices > 0 {
		return []plan{{tier: api.TierLean, title: "省显存", devices: 1, card: g.model, need: need, memory: need, offload: true, reasons: []string{
			fmt.Sprintf("一张卡放不下全部权重，生成部分（%s）逐层放到内存，生成会慢一些", gib(e.hints.DenoiserBytes)),
			"独占一张空闲的卡，不受别的副本影响",
		}}}
	}
	return nil
}

func (e *estimator) imageShortage() string {
	var best card
	for _, c := range e.cards {
		if c.whole && (best.Device == nil || c.Info.MemoryBytes > best.Info.MemoryBytes) {
			best = c
		}
	}
	need, how := e.size+imageOverhead, ""
	if n := e.offloaded(); n > 0 && n < need {
		need, how = n, "，这已经把生成部分放到了内存"
	}
	if best.Device == nil {
		return fmt.Sprintf("图片模型要一张空闲的整卡，至少约 %s 显存，现在没有空闲的卡", gibUp(need))
	}
	return fmt.Sprintf("放不下：至少要约 %s 显存%s；现在最大的空闲卡能用 %s（%s 的卡 %d）", gibUp(need), how, gibDown(int64(float64(best.Info.MemoryBytes)*wholeUse)), best.Node, best.Index)
}

func (e *estimator) whole(tier api.RecommendOptionTier, title string, g group, context int) plan {
	use := int64(float64(g.memory) * wholeUse)
	p := plan{tier: tier, title: title, devices: g.devices, card: g.model, need: g.need, memory: use, context: context, concurrency: e.holds(g.devices, context, use)}
	switch {
	case g.nodes > 1:
		p.layout = &catalog.Layout{TP: g.devices / g.nodes, PP: g.nodes, DP: 1, Nodes: e.in.Nodes}
		why := "一台机器放不下"
		if e.in.Nodes > 0 {
			why = "按你选的"
		}
		p.reasons = append(p.reasons, fmt.Sprintf("%s，分到 %d 台，每台 %d 张：机器内张量并行，机器之间流水线并行", why, g.nodes, g.devices/g.nodes))
	case g.devices > 1 && e.in.Devices > 0:
		p.reasons = append(p.reasons, fmt.Sprintf("按你选的，用 %d 张同型号的空闲卡做张量并行", g.devices))
	case g.devices > 1:
		p.reasons = append(p.reasons, fmt.Sprintf("一张卡放不下，用 %d 张同型号的空闲卡做张量并行", g.devices))
	default:
		p.reasons = append(p.reasons, "独占一张空闲的卡，不受别的副本影响")
	}
	return p
}

// describe 填好启动方式的来历，和还没选卡时就能确定的内容。
func (e *estimator) describe(out *api.Recommendation) {
	var c recipes.Card
	if best := maxFree(e.cards); best.Device != nil {
		c = cardOf(best.Device)
	}
	hw := recipes.HardwareOf(e.launch.profiles, c, 1)
	f := e.launch.fit(hw, false)
	if r := e.launch.recipe; r != nil && c.Model != "" && !r.Listed(e.launch.variant, hw) {
		out.Notes = append(out.Notes, fmt.Sprintf("官方配方没有写明这个仓库能用在 %s 上，不保证能启动", c.Model))
	}
	out.Launch, out.Features, out.Trust, out.RemoteCode = e.launch.source, e.launch.view(f.options), f.trust, f.remote
	if f.image != nil {
		out.Image = *f.image
	}
	if f.image != nil && f.image.State == api.ImageNightly && f.image.Used {
		out.Confirm = append(out.Confirm, "镜像 "+f.image.Image+" 每天都在变，官方没有完整测过")
	}
}

// official 是照官方原样的一档：卡的型号和张数正好和官方写的一样时才有。
func (e *estimator) official() (plan, bool) {
	rc := e.launch.theirs.exact
	if rc == nil {
		return plan{}, false
	}
	x, nodes, problem := e.launch.layoutOf(e.launch.theirs.args)
	n := x.Devices()
	if problem != "" || nodes == 1 && rc.Nodes > 1 || e.in.Devices > 0 && e.in.Devices != n || e.in.Nodes > 0 && e.in.Nodes != nodes {
		return plan{}, false
	}
	var same []card
	for _, c := range e.cards {
		if rc.Profile.Is(cardOf(c.Device)) {
			same = append(same, c)
		}
	}
	if free(same, n/nodes) < nodes {
		return plan{}, false
	}
	p := e.whole(api.TierOfficial, "官方", group{devices: n, nodes: nodes, memory: same[0].Info.MemoryBytes}, 0)
	p.model, p.layout = same[0].Info.Model, &x
	p.context = e.hints.ContextLength
	if args, _ := catalog.ParamArgs(e.ev, map[string]string{catalog.ParamContext: "1"}); len(args) > 0 {
		_, gs := catalog.SplitArgs(rc.Words())
		for _, g := range gs {
			if v, err := strconv.Atoi(strings.Join(g.Vals, "")); err == nil && strings.HasPrefix(args[0], g.Flag+"=") {
				p.context = v
			}
		}
	}
	p.concurrency = e.holds(n, p.context, p.memory)
	what := fmt.Sprintf("%d 张 %s", n, rc.Profile.Name)
	if nodes > 1 {
		what = fmt.Sprintf("%d 台机器，每台 %d 张 %s", nodes, n/nodes, rc.Profile.Name)
	}
	p.reasons = []string{"和官方写的一样：" + what + "，数值全部照官方的"}
	if s := split(x, nodes); s != "" {
		p.reasons = append(p.reasons, s)
	}
	return p, true
}

// free 数一数有几台机器空着至少 per 张卡。
func free(cards []card, per int) int {
	count := map[string]int{}
	for _, c := range cards {
		if c.whole {
			count[c.Node]++
		}
	}
	n := 0
	for _, x := range count {
		if x >= per {
			n++
		}
	}
	return n
}

// split 说明跨节点时怎么拆。
func split(x catalog.Layout, nodes int) string {
	switch {
	case nodes <= 1:
		return ""
	case x.DP > 1:
		return fmt.Sprintf("数据并行分到 %d 台机器，每台 %d 份，各自对外服务", nodes, x.DP/nodes)
	}
	return "机器内张量并行，机器之间流水线并行，对网络的要求低"
}

// pasted 是粘贴的命令写明跨节点时的一档：用户有这么多台机器，就按命令的布局来。
func (e *estimator) pasted(limit int) (plan, bool) {
	l := e.launch
	if l.pasted == nil || e.in.Devices > 0 || e.in.Nodes > 0 {
		return plan{}, false
	}
	x, nodes, _ := l.layoutOf(l.theirs.args)
	n := x.Devices()
	if nodes <= 1 || n%nodes != 0 {
		return plan{}, false
	}
	models := map[string][]card{}
	for _, c := range e.cards {
		models[c.Info.Model] = append(models[c.Info.Model], c)
	}
	for _, m := range catalog.SortedKeys(models) {
		same := models[m]
		if free(same, n/nodes) < nodes || float64(e.need(n, min(leanContext, limit), 1)) > float64(same[0].Info.MemoryBytes)*wholeUse {
			continue
		}
		context := limit
		for context > leanContext && float64(e.need(n, context, 1)) > float64(same[0].Info.MemoryBytes)*wholeUse {
			context = max(context/2, leanContext)
		}
		p := e.whole(api.TierBalanced, "均衡", group{devices: n, nodes: nodes, memory: same[0].Info.MemoryBytes}, context)
		p.layout, p.model = &x, m
		p.reasons = []string{fmt.Sprintf("按命令写的，用 %d 台机器，每台 %d 张", nodes, n/nodes), split(x, nodes)}
		return p, true
	}
	return plan{}, false
}

// place 用真正的调度规则放一遍，放不下的不推荐。
func (e *estimator) place(p plan) (*api.RecommendOption, string, error) {
	spec := api.DeploymentSpec{Model: e.in.Model, Engine: e.ev.Engine, EngineVersion: e.ev.Name}
	switch {
	case p.budget > 0:
		spec.Resources = api.Resources{Layout: api.Layout{Tp: 1}, MemoryBudget: strconv.FormatFloat(math.Floor(float64(p.budget)/(1<<30)*10)/10, 'f', -1, 64) + "Gi"}
	case p.layout != nil:
		spec.Resources.Layout = api.Layout{Tp: p.layout.TP, Pp: p.layout.PP, Dp: p.layout.DP, Ep: p.layout.EP, Nodes: p.layout.Nodes}
	default:
		spec.Resources.Layout.Tp = p.devices
	}
	spec.Resources.DeviceModel = p.model
	// 是按这种卡算的。有的卡放不下时写明型号，否则现在或以后可能被放到那种卡上。
	if p.card != "" && p.model == "" && slices.ContainsFunc(e.cards, func(c card) bool { return float64(c.Info.MemoryBytes)*wholeUse < float64(p.need) }) {
		spec.Resources.DeviceModel = p.card
		p.reasons = append(slices.Clone(p.reasons), "只用 "+p.card+"，因为有的卡放不下它")
	}
	values := map[string]string{}
	exact := p.tier == api.TierOfficial
	for k, v := range e.values {
		if !exact {
			values[k] = v
		}
	}
	if e.pooled && p.context >= e.hints.ContextLength {
		p.context = 0 // 没有缩短时不写，用模型自己的长度
	}
	if e.pooled {
		p.concurrency = 0 // 实际请求远比最大长度短，按最长的算没有意义
	}
	if p.context > 0 && !exact {
		values[catalog.ParamContext] = strconv.Itoa(p.context)
	}
	if p.offload {
		values[catalog.ParamOffload] = catalog.OffloadLayer
	}
	params, _ := catalog.ParamArgs(e.ev, values)
	at, wait, err := e.put(&spec)
	if at == nil || err != nil {
		return nil, wait, err
	}
	// 放在哪种卡上定下来以后，才知道官方写给这种卡的参数用不用得上。
	d := at.Members[0].Devices[0]
	f := e.launch.fit(recipes.HardwareOf(e.launch.profiles, cardOf(d), len(at.Members[0].Devices)), exact)
	spec.Args = catalog.MergeArgs(params, f.args, e.ev.Aliases)
	if len(f.env) > 0 {
		spec.Env = f.env
	}
	if f.image != nil && f.image.Used {
		spec.Image = f.image.Image
	}
	if f.pinned && slices.ContainsFunc(e.cards, func(c card) bool { return c.Info.Model != d.Info.Model }) {
		spec.Resources.DeviceModel = d.Info.Model
		if at, wait, err = e.put(&spec); at == nil || err != nil {
			return nil, wait, err
		}
	}
	view, _ := at.view()
	replicas := max(e.in.Replicas, 1)
	if n, err := e.room(&spec, replicas); err != nil {
		return nil, "", err
	} else if n < replicas {
		p.reasons = append(slices.Clone(p.reasons), fmt.Sprintf("现在只放得下 %d 个副本，其余 %d 个会等有空的卡", n, replicas-n))
	}
	return &api.RecommendOption{
		Tier: p.tier, Title: p.title, Placement: view, MemoryBytes: p.memory, ContextLength: p.context, Concurrency: max(p.concurrency, 0),
		Input:   api.DeploymentInput{Project: e.project, Name: e.name, Replicas: &replicas, Spec: spec},
		Reasons: append([]string{}, p.reasons...), Changes: e.launch.changes(&spec, f, d.Info.Model),
	}, "", nil
}

// room 是现在放得下几个这样的副本，最多数到 want。
func (e *estimator) room(spec *api.DeploymentSpec, want int) (int, error) {
	if want == 1 {
		return 1, nil // 前面已经放过一次
	}
	req, err := NewRequest(&Revision{Deployment: e.name, Spec: *spec, Engine: *e.ev, Project: e.world.Projects[e.project]})
	if err != nil {
		return 0, err
	}
	w := *e.world
	w.Replicas = slices.Clone(w.Replicas)
	return fill(&w, req, e.name, want, nil), nil
}

func (e *estimator) put(spec *api.DeploymentSpec) (*Placement, string, error) {
	req, err := NewRequest(&Revision{Deployment: e.name, Spec: *spec, Engine: *e.ev, Project: e.world.Projects[e.project]})
	if err != nil {
		return nil, "", err
	}
	at, wait := Place(e.world, req)
	return at, wait, nil
}

var notName = regexp.MustCompile(`[^a-z0-9.-]+`)

// freeName 由模型名得到一个还没被占用的部署名。
func (w *World) freeName(want, model string) string {
	if want == "" {
		parts := strings.FieldsFunc(model, func(r rune) bool { return r == '/' })
		if len(parts) > 0 {
			want = parts[len(parts)-1]
		}
		want = strings.Trim(notName.ReplaceAllString(strings.ToLower(want), "-"), ".-")
		want = cmp.Or(strings.TrimRight(want[:min(len(want), 58)], ".-"), "model")
	}
	name := want
	for i := 2; w.deployment(name) != nil; i++ {
		name = fmt.Sprintf("%s-%d", want, i)
	}
	return name
}

// 平台认识的几个用途，引擎没有这个字段时用来说明跳过了什么。
var keyTitles = map[string]string{catalog.ParamContext: "上下文长度", catalog.ParamConcurrency: "最大并发请求", catalog.ParamMode: "性能侧重"}

func paramTitles(keys []string) string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = cmp.Or(keyTitles[k], k)
	}
	return strings.Join(out, "、")
}

func kilo(n int) string {
	if n >= 1024 && n%1024 == 0 {
		return fmt.Sprintf("%dK", n/1024)
	}
	return strconv.Itoa(n)
}

var sizeInName = regexp.MustCompile(`(?i)[-_]\d+(\.\d+)?[bm]([-_.].*)?$`)

// smaller 在同一组织的同系列里找放得下的模型；找不到或连不上时返回空，不影响推荐结果。
func (s *Server) smaller(ctx context.Context, ref api.ModelRef, typ string, size int64, cards []card) []api.HubModel {
	out := []api.HubModel{}
	owner, base, ok := strings.Cut(ref.Id, "/")
	if !ok || (ref.Source != api.SourceHuggingFace && ref.Source != api.SourceModelScope) {
		return out
	}
	page, err := s.searchHub(ctx, api.SearchHubParams{Source: ref.Source, Owner: owner, Q: sizeInName.ReplaceAllString(base, ""), Sort: "downloads"})
	if err != nil {
		return out
	}
	for _, m := range page.Items {
		m.Fit = hubFit(&m, cards)
		if m.Safetensors && m.SizeBytes < size && (typ == "" || m.Type == typ) && (m.Fit.State == api.FitCard || m.Fit.State == api.FitCards) {
			out = append(out, m)
		}
	}
	slices.SortStableFunc(out, func(a, b api.HubModel) int { return cmp.Compare(b.SizeBytes, a.SizeBytes) })
	return out[:min(len(out), 3)]
}

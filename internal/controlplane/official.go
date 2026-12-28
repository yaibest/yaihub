// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/recipes"
	"github.com/yaibest/yaihub/internal/store"
)

// officialEngine 是官方配方写给哪个引擎的。
const officialEngine = "vllm"

// launchPlan 是一个模型的启动方式：参数从哪里来，原来是什么样。
// 怎么拆见 docs/design/15-easy-deploy.md#命令怎么拆；哪个参数属于哪一类，全部来自引擎版本。
type launchPlan struct {
	ev     *api.EngineVersionSpec
	kind   func(string) catalog.FlagKind
	model  string // 正在部署的仓库
	source api.LaunchSource

	recipe   *recipes.Recipe // 官方配方；没有时为空
	profiles map[string]recipes.Profile
	variant  string
	features map[string]bool
	pasted   *catalog.Imported
	builtin  []string // 内置配方的参数
	useImage *bool    // 用户选了用不用官方写的镜像；空表示按默认
	chosen   bool     // 引擎版本是用户指定的

	theirs reference
}

// reference 是用来对照的那条命令。
type reference struct {
	args  []catalog.Arg
	env   map[string]string
	from  map[string]recipes.Arg // 参数 → 官方配方里的来历
	card  string                 // 是给哪种卡写的
	exact *recipes.Command       // 官方推荐的就是这个仓库，并且拼得对，数值可以照用
}

// fitted 是在某种卡上的启动方式。
type fitted struct {
	args    []string
	env     map[string]string
	options []recipes.Option
	trust   []string // 要用户勾选信任的原因
	remote  bool     // 要执行仓库自带的代码
	pinned  bool     // 用了只适合这种卡的参数，不能换别的卡
	image   *api.LaunchImage
	why     map[string]string
}

func newLaunchPlan(ev *api.EngineVersionSpec, model string) *launchPlan {
	return &launchPlan{ev: ev, kind: catalog.FlagKinds(ev), model: model, source: api.LaunchSource{Kind: api.LaunchNone, Title: "没有找到官方的启动方式，用引擎的默认参数"}}
}

// useBuiltin 用内置配方。
func (l *launchPlan) useBuiltin(r *api.Recipe, args []string) {
	l.builtin = args
	l.source = api.LaunchSource{Kind: api.LaunchBuiltin, Title: "内置的模型配方“" + r.Title + "”"}
}

// useOfficial 用官方配方。
func (l *launchPlan) useOfficial(r *recipes.Recipe, profiles map[string]recipes.Profile, base string, features map[string]bool) {
	l.recipe, l.profiles, l.variant, l.features = r, profiles, r.VariantOf(l.model), features
	rc := r.Recommended
	l.source = api.LaunchSource{Kind: api.LaunchOfficial, Title: "vLLM 官方配方", Url: base + "/" + r.ID, Updated: r.Meta.Updated}
	hw := recipes.Hardware{ID: rc.Hardware, Arch: rc.Profile.Arch, Generation: rc.Profile.Generation, Brand: strings.ToLower(rc.Profile.Brand)}
	card, usable := rc.Profile.Name, slices.Contains(l.ev.Devices, hw.Brand)
	if !usable { // 官方推荐的那条是给别的厂商的卡写的，照它对照没有意义
		hw, card = recipes.Hardware{Brand: l.ev.Devices[0]}, "别的卡"
		l.source.Problem = "官方推荐的命令是给 " + rc.Profile.Name + " 写的，这里只用了和模型有关的参数"
	}
	// 官方推荐的可能是另一个精度的仓库。这时按同样的规则，拼出这个仓库在官方那种卡上的命令来对照。
	mine := r.Compose(recipes.Choice{Hardware: hw, Variant: l.variant, Strategy: rc.Strategy})
	l.theirs = reference{env: map[string]string{}, from: map[string]recipes.Arg{}, card: card}
	for _, a := range mine.Args {
		l.theirs.args = append(l.theirs.args, a.Arg)
		l.theirs.from[a.Flag] = a
	}
	for _, e := range mine.Env {
		l.theirs.env[e.Name] = e.Value
	}
	if rc.Strategy == recipes.Disaggregated {
		l.source.Problem = "官方推荐把预填充和解码分到两组机器上，平台还不支持；这里用一个副本跑完整个请求的方式"
	}
	argv := rc.Words()
	if usable && len(argv) > 0 && strings.EqualFold(mine.Model, l.model) && r.VariantOf(official(argv)) == l.variant {
		_, l.theirs.args = catalog.SplitArgs(argv)
		l.theirs.env = rc.Env
		if diff := r.Check(l.platform); len(diff) == 0 {
			l.theirs.exact = rc
		} else {
			l.source.Problem = "平台按官方的规则拼出来的，和官方那条命令对不上：" + strings.Join(diff, "，") + "。请对照官方网页确认"
		}
	}
	l.source.Command = l.command(l.model, l.theirs.args)
}

// official 从官方的命令里取出模型：它写在程序名后面、参数前面。
func official(argv []string) string {
	pos, _ := catalog.SplitArgs(argv)
	if len(pos) == 0 {
		return ""
	}
	return pos[len(pos)-1]
}

// usePasted 用粘贴的命令；命令里的模型有官方配方时，对照它来分哪些参数只适合某些卡。
func (l *launchPlan) usePasted(m *catalog.Imported, text string, r *recipes.Recipe, profiles map[string]recipes.Profile) {
	l.pasted, l.recipe, l.profiles = m, r, profiles
	l.source = api.LaunchSource{Kind: api.LaunchCommand, Title: "粘贴的命令", Command: strings.TrimSpace(text)}
	l.theirs = reference{args: m.Raw, env: m.RawEnv}
	if r != nil {
		l.variant = r.VariantOf(l.model)
	}
}

// command 把参数写成一条能看的命令。
func (l *launchPlan) command(model string, args []catalog.Arg) string {
	prefix := l.ev.Engine
	if m := l.ev.Import; m != nil && len(m.Commands) > 0 {
		prefix = m.Commands[0]
	}
	lines := []string{prefix + " " + model}
	for _, a := range args {
		s := a.Flag
		for _, v := range a.Vals {
			s += " " + shellWord(v)
		}
		lines = append(lines, s)
	}
	return strings.Join(lines, " \\\n  ")
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shellWord(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// platform 判断一个参数或环境变量是不是由平台决定，核对官方命令时不用比。
func (l *launchPlan) platform(name string) bool {
	if !strings.HasPrefix(name, "-") {
		return l.dropEnv(name, "") != ""
	}
	switch l.kind(name) {
	case catalog.FlagManaged, catalog.FlagNodes, catalog.FlagLayout:
		return true
	}
	return false
}

// 这些环境变量会加载别的程序、把流量引到别处，或者写的是某一台机器的情况。
var hostEnv = regexp.MustCompile(`(?i)^(LD_|PATH$|ENV$|BASH_ENV$|PYTHON(PATH|HOME|STARTUP|INSPECT|BREAKPOINT|USERBASE|PLATLIBDIR|WARNINGS)|PERL5(LIB|OPT)$|GCONV_PATH$|CUDA_INJECTION|NCCL_IB_HCA$|UCX_NET_DEVICES$|(PIP|UV|HF|HUGGING_FACE|HUGGINGFACE|MODELSCOPE|TRANSFORMERS)_)|_PROXY$|_PLUGIN$|_VISIBLE_DEVICES$|_IF_?NAME$`)

// dropEnv 说明一个环境变量为什么不带过来；空表示带过来。
func (l *launchPlan) dropEnv(name, value string) string {
	im := cmp.Or(l.ev.Import, &api.EngineImport{})
	_, set := l.ev.Env[name]
	switch {
	case set:
		return "引擎版本已经设好，以它为准"
	case slices.Contains(im.IgnoreEnv, name):
		return "会改变平台核对过的行为，引擎版本标明要去掉"
	case slices.Contains(im.ModelscopeEnv, name):
		return "模型从哪里下载由平台决定"
	case catalog.SecretEnv(name):
		return "是密钥，请先存成凭据再引用"
	case hostEnv.MatchString(name):
		return "由平台管理，或会加载别的程序"
	case strings.Contains(value, "$"):
		return "引用了别的变量"
	}
	return ""
}

// reject 说明一个功能的参数为什么不能用。
func (l *launchPlan) reject(args []string) string {
	_, gs := catalog.SplitArgs(args)
	for _, g := range gs {
		if x := catalog.OtherModel(l.ev, g, l.model); x != "" {
			return "需要另一个模型 " + x + "，暂不支持"
		}
	}
	return ""
}

// fit 给出在某种卡上的参数。exact 为真时，和卡有关的数值也照官方的。
func (l *launchPlan) fit(hw recipes.Hardware, exact bool) *fitted {
	out := &fitted{env: map[string]string{}, why: map[string]string{}}
	var args []recipes.Arg
	env := map[string]string{}
	hardwareEnv := map[string]bool{}
	var c *recipes.Composed
	if l.recipe != nil {
		c = l.recipe.Compose(recipes.Choice{Hardware: hw, Variant: l.variant, Strategy: recipes.SingleNode, Features: l.features, Reject: l.reject})
	}
	out.image = l.image(c)
	switch {
	case l.pasted != nil:
		for _, a := range l.pasted.Raw {
			args = append(args, recipes.Arg{Arg: a, From: recipes.FromModel})
		}
		env = l.pasted.RawEnv
	case c != nil:
		args, out.options = c.Args, c.Options
		for _, e := range c.Env {
			env[e.Name], hardwareEnv[e.Name] = e.Value, e.From == recipes.FromHardware
		}
	default:
		_, gs := catalog.SplitArgs(l.builtin)
		for _, a := range gs {
			args = append(args, recipes.Arg{Arg: a, From: recipes.FromModel})
		}
	}
	other := l.others(hw)
	trust := func(why string) {
		if !slices.Contains(out.trust, why) {
			out.trust = append(out.trust, why)
		}
	}
	for _, a := range args {
		switch l.kind(a.Flag) {
		case catalog.FlagManaged, catalog.FlagNodes, catalog.FlagLayout, catalog.FlagIgnored:
			continue
		case catalog.FlagSized:
			if !exact {
				continue
			}
		case catalog.FlagRemote:
			trust("启动时要执行模型仓库里的代码")
			out.remote = true
			out.why[a.Flag] = "模型仓库带有自己的代码；勾选信任后才打开"
			continue
		case catalog.FlagCode:
			trust("参数 " + a.Flag + " 会加载别的代码")
			out.why[a.Flag] = "会加载别的代码；部署前要勾选信任"
		}
		if other[a.Flag] {
			continue
		}
		if x := catalog.OtherModel(l.ev, a.Arg, l.model); x != "" {
			out.why[a.Flag] = "引擎启动时还要自己下载 " + x
		}
		if out.why[a.Flag] == "" {
			out.why[a.Flag] = l.reason(&a)
		}
		out.pinned = out.pinned || a.From == recipes.FromHardware
		out.args = append(out.args, words(a.Arg)...)
	}
	for k, v := range env {
		if l.dropEnv(k, v) == "" && !other[k] {
			out.env[k] = v
			out.pinned = out.pinned || hardwareEnv[k]
			out.why[k] = "和模型有关，照官方的"
			if hardwareEnv[k] {
				out.why[k] = "官方写明这种卡要加"
			}
			if l.pasted != nil {
				out.why[k] = "照原来的命令"
			}
		}
	}
	return out
}

// others 找出粘贴的命令里，官方写明只用于别的卡的参数和环境变量。
func (l *launchPlan) others(hw recipes.Hardware) map[string]bool {
	out := map[string]bool{}
	if l.pasted == nil || l.recipe == nil {
		return out
	}
	have := map[string]bool{}
	c := l.recipe.Compose(recipes.Choice{Hardware: hw, Variant: l.variant})
	for _, a := range c.Args {
		have[a.Flag] = true
	}
	for _, e := range c.Env {
		have[e.Name] = true
	}
	check := func(n string) { out[n] = !have[n] && l.recipe.OnlyFor(n) }
	for _, a := range l.pasted.Raw {
		check(a.Flag)
	}
	for k := range l.pasted.RawEnv {
		check(k)
	}
	return out
}

// words 把一个参数写成启动参数的样子。
func words(a catalog.Arg) []string {
	if len(a.Vals) == 1 {
		return []string{a.Flag + "=" + a.Vals[0]}
	}
	return append([]string{a.Flag}, a.Vals...)
}

func (l *launchPlan) reason(a *recipes.Arg) string {
	switch {
	case l.pasted != nil:
		return "照原来的命令"
	case l.recipe == nil:
		return "内置配方的建议"
	case a.From == recipes.FromHardware:
		return "官方写明这种卡要加"
	case a.From == recipes.FromVariant:
		return "这个精度的仓库要加，照官方的"
	case a.From == recipes.FromFeature:
		return "功能“" + l.feature(a.Feature) + "”"
	}
	return "和模型有关，照官方的"
}

func (l *launchPlan) feature(name string) string {
	for i := range l.recipe.Features {
		if f := &l.recipe.Features[i]; f.Name == name {
			return cmp.Or(f.Label, featureTitles[name], name)
		}
	}
	return name
}

// featureTitles 是官方常用的几个功能的中文名。
var featureTitles = map[string]string{
	"tool_calling": "工具调用", "reasoning": "推理解析", "spec_decoding": "投机解码", "text_only": "只处理文字", "long_context": "超长上下文",
}

// changes 把部署配置和原来的命令逐项对照。每一处不同都会列出来。
func (l *launchPlan) changes(spec *api.DeploymentSpec, f *fitted, hw string) []api.LaunchChange {
	if l.source.Kind == api.LaunchNone || l.source.Kind == api.LaunchBuiltin {
		return nil
	}
	canon := catalog.Canon(l.ev.Aliases)
	_, gs := catalog.SplitArgs(spec.Args)
	ours := map[string]catalog.Arg{}
	for _, g := range gs {
		ours[canon(g.Flag)] = g
	}
	layout := l.layout(spec, canon)
	var out []api.LaunchChange
	seen := map[string]bool{}
	for _, a := range l.theirs.args {
		k := canon(a.Flag)
		c := api.LaunchChange{Name: a.Flag, From: strings.Join(a.Vals, " ")}
		mine, ok := ours[k]
		seen[k] = true
		switch kind := l.kind(a.Flag); {
		case ok:
			c.To = strings.Join(mine.Vals, " ")
			c.Kind, c.Reason = api.ChangeKept, cmp.Or(f.why[mine.Flag], f.why[a.Flag])
			if c.To != c.From {
				c.Kind = api.ChangeRecomputed
				c.Reason = "官方对这种卡写的是另一个值"
			}
			if kind == catalog.FlagSized {
				c.Reason = "按现有的卡重新算"
				if c.To == c.From {
					c.Reason = "和现有的卡算出来的一样"
				}
			}
		case kind == catalog.FlagLayout:
			to, on := layout[k]
			c.To, c.Kind, c.Reason = to, api.ChangeRecomputed, "并行布局按现有的卡重新算"
			if to == c.From && on {
				c.Kind, c.Reason = api.ChangeKept, "和现有的卡算出来的一样"
			} else if !on {
				c.Kind = api.ChangeRemoved
			}
		case kind == catalog.FlagRemote:
			c.Kind, c.Reason = api.ChangeKept, f.why[a.Flag]
		default:
			c.Kind, c.Reason = api.ChangeRemoved, l.removed(a, kind, f, hw)
		}
		out = append(out, c)
	}
	for _, g := range gs {
		k := canon(g.Flag)
		if seen[k] {
			continue
		}
		seen[k] = true
		c := api.LaunchChange{Name: g.Flag, To: strings.Join(g.Vals, " "), Kind: api.ChangeAdded, Reason: cmp.Or(f.why[g.Flag], "按用途加的")}
		if l.kind(g.Flag) == catalog.FlagSized {
			c.Reason = "按现有的卡算出来的"
		}
		out = append(out, c)
	}
	for _, k := range slices.Sorted(maps.Keys(l.theirs.env)) {
		from := l.theirs.env[k]
		to, ok := spec.Env[k]
		c := api.LaunchChange{Name: k, Env: true, From: from, To: to, Kind: api.ChangeKept, Reason: f.why[k]}
		switch {
		case !ok:
			c.Kind, c.Reason = api.ChangeRemoved, cmp.Or(l.dropEnv(k, from), "只用于"+cmp.Or(l.theirs.card, "别的卡")+"，现在的卡是 "+hw)
			if catalog.SecretEnv(k) {
				c.From = "（密钥）"
			}
		case to != from:
			c.Kind = api.ChangeRecomputed
		}
		out = append(out, c)
	}
	for _, k := range slices.Sorted(maps.Keys(spec.Env)) {
		if _, ok := l.theirs.env[k]; !ok {
			out = append(out, api.LaunchChange{Name: k, Env: true, To: spec.Env[k], Kind: api.ChangeAdded, Reason: f.why[k]})
		}
	}
	return out
}

// removed 说明一个参数为什么去掉了。
func (l *launchPlan) removed(a catalog.Arg, kind catalog.FlagKind, f *fitted, hw string) string {
	switch kind {
	case catalog.FlagManaged, catalog.FlagNodes:
		return "由平台生成"
	case catalog.FlagSized:
		return "取值是给别的卡写的，改用引擎的默认值"
	case catalog.FlagIgnored:
		return "由平台管理，或会放宽平台的限制"
	}
	from, known := l.theirs.from[a.Flag]
	switch {
	case l.pasted != nil:
		return "官方配方写明只用于某些卡，现在的卡是 " + hw
	case !known:
		return "官方没有写明它适用哪些卡"
	case from.From == recipes.FromHardware:
		return "只用于 " + l.theirs.card + "，现在的卡是 " + hw
	case from.From == recipes.FromFeature:
		for _, o := range f.options {
			if o.Name == from.Feature && o.Problem != "" {
				return "功能“" + l.feature(o.Name) + "”没有打开：" + o.Problem
			}
		}
		return "功能“" + l.feature(from.Feature) + "”没有打开"
	}
	return "官方没有写明它适用哪些卡"
}

// layout 是并行布局换算成的参数值；on 表示布局里用到了它。
func (l *launchPlan) layout(spec *api.DeploymentSpec, canon func(string) string) map[string]string {
	x, err := catalog.ResolveLayout(spec.Resources)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for k, tpl := range l.ev.LayoutArgs {
		if k == "ep" && !x.EP {
			continue
		}
		s, err := catalog.Vars{Layout: x}.Expand(tpl)
		if err != nil {
			continue
		}
		if _, gs := catalog.SplitArgs([]string{s}); len(gs) == 1 {
			out[canon(gs[0].Flag)] = strings.Join(gs[0].Vals, " ")
		}
	}
	return out
}

// layoutOf 把一条命令里的并行布局换成平台的，nodes 是分到几台机器。换不了时 problem 说明原因。
// 官方的跨节点命令要一台一台地执行，这里换算成一个副本的布局，见 docs/design/15-easy-deploy.md#和多卡副本多节点结合。
func (l *launchPlan) layoutOf(args []catalog.Arg) (out catalog.Layout, nodes int, problem string) {
	out, nodes = catalog.Layout{TP: 1, PP: 1, DP: 1}, 1
	canon := catalog.Canon(l.ev.Aliases)
	by := map[string]string{}
	for k, tpl := range l.ev.LayoutArgs {
		by[canon(catalog.FlagName(tpl))] = k
	}
	if m := l.ev.MultiNode; m != nil {
		for _, a := range slices.Concat(m.All, m.Dp.All) {
			for _, k := range []string{"nnodes", "local_dp"} {
				if strings.Contains(a, "{{"+k+"}}") {
					by[canon(catalog.FlagName(a))] = k
				}
			}
		}
	}
	local := 0
	for _, g := range args {
		n, err := strconv.Atoi(strings.Join(g.Vals, ""))
		switch k := by[canon(g.Flag)]; {
		case k == "ep":
			out.EP = true
		case err != nil || n < 1:
		case k == "tp":
			out.TP = n
		case k == "pp":
			out.PP = n
		case k == "dp":
			out.DP = n
		case k == "nnodes":
			nodes = n
		case k == "local_dp":
			local = n
		}
	}
	if local > 0 && out.DP > local && out.DP%local == 0 {
		nodes = out.DP / local
		out.Nodes = nodes // 每台几份是固定的，不能让一台机器全放下
		return out, nodes, ""
	}
	if nodes == 1 || out.PP >= nodes {
		return out, nodes, ""
	}
	if out.TP%nodes != 0 {
		return out, nodes, "张量并行 " + strconv.Itoa(out.TP) + " 不能平均分到 " + strconv.Itoa(nodes) + " 台机器"
	}
	out.TP, out.PP = out.TP/nodes, out.PP*nodes
	return out, nodes, ""
}

// view 把功能的状态换成接口的格式。
func (l *launchPlan) view(os []recipes.Option) []api.LaunchFeature {
	var out []api.LaunchFeature
	for _, o := range os {
		title := l.feature(o.Name)
		if _, mode, ok := strings.Cut(o.Title, " · "); ok {
			title += " · " + mode
		}
		out = append(out, api.LaunchFeature{Name: o.Name, Title: title, Description: o.Description, On: o.On, Default: o.Default, Problem: o.Problem})
	}
	return out
}

// officialRecipe 找到一个仓库的官方配方，最对得上的在最前面；没有拼好的命令的不算，那是写给别的引擎的。
func (s *Server) officialRecipe(ctx context.Context, repo string) ([]*recipes.Recipe, map[string]recipes.Profile, error) {
	rs, profiles, err := s.upstreamRecipes(ctx, repo)
	if err != nil {
		return nil, nil, err
	}
	return slices.DeleteFunc(slices.Clone(rs), func(r *recipes.Recipe) bool { return r.Recommended == nil }), profiles, nil
}

// recipeLink 从官方配方的网页地址里取出模型名。只看文字，不访问这个地址。
func (s *Server) recipeLink(text string) string {
	u, err := url.Parse(strings.TrimSpace(text))
	if err != nil || u.Scheme != "https" && u.Scheme != "http" {
		return ""
	}
	for _, base := range []string{recipes.OfficialURL, s.recipesURL()} {
		b, err := url.Parse(base)
		if err != nil || !strings.EqualFold(b.Host, u.Host) {
			continue
		}
		p := strings.Split(strings.Trim(strings.TrimPrefix(u.Path, b.Path), "/"), "/")
		if len(p) >= 2 && p[0] != "" && p[1] != "" {
			return p[0] + "/" + strings.TrimSuffix(p[1], ".json")
		}
	}
	return ""
}

// latestEngine 是一个引擎最新登记的版本；没有时返回空。
func (s *Server) latestEngine(ctx context.Context, engine string) (*engineVersion, error) {
	all, err := store.Many[engineVersion](ctx, s.db, `SELECT * FROM engine_versions WHERE engine=$1 ORDER BY created_at DESC, name DESC LIMIT 1`, engine)
	if err != nil || len(all) == 0 {
		return nil, err
	}
	return &all[0], nil
}

func modelTitle(r *recipes.Recipe) string { return cmp.Or(r.Meta.Title, r.ID) }

func cardOf(d *Device) recipes.Card {
	return recipes.Card{Vendor: d.Info.Vendor, Model: d.Info.Model, Compute: d.Info.ComputeCapability, Memory: d.Info.MemoryBytes}
}

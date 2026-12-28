// SPDX-License-Identifier: Apache-2.0

package recipes

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/yaibest/yaihub/internal/catalog"
)

// Hardware 是一种卡在官方配方里的几个名字，从具体到笼统。不知道的留空。
type Hardware struct {
	ID         string // 官方登记的编号，例如 h200
	Arch       string // 芯片架构，例如 sm90
	Generation string // 例如 hopper
	Brand      string // 小写，例如 nvidia
}

// family 是同一类卡的键，官方规定只取最具体的一个。
func (h Hardware) family() []string {
	out := make([]string, 0, 4)
	if h.Arch != "" {
		out = append(out, "arch:"+h.Arch)
	}
	for _, k := range []string{h.Generation, h.Brand} {
		if k != "" {
			out = append(out, k)
		}
	}
	return append(out, "default")
}

// layers 依次返回同类卡和这一种卡的内容，后面的优先。
func layers[T any](m map[string]T, h Hardware) []T {
	var out []T
	for _, k := range h.family() {
		if v, ok := m[k]; ok {
			out = append(out, v)
			break
		}
	}
	if v, ok := m[h.ID]; ok && h.ID != "" {
		out = append(out, v)
	}
	return out
}

// closest 只取最具体的一个。
func closest[T any](m map[string]T, h Hardware) (v T, ok bool) {
	if ls := layers(m, h); len(ls) > 0 {
		return ls[len(ls)-1], true
	}
	return v, false
}

// Origin 是一个参数为什么会出现。
type Origin string

// 参数的几种来历。
const (
	FromModel    Origin = "model"    // 这个模型都要
	FromVariant  Origin = "variant"  // 只有这个精度的仓库要
	FromHardware Origin = "hardware" // 只有某些卡要
	FromFeature  Origin = "feature"  // 打开了某个功能
)

// Arg 是拼出来的一个参数。
type Arg struct {
	catalog.Arg
	From    Origin
	Feature string // From 是 feature 时，是哪个功能
}

// Env 是拼出来的一个环境变量。
type Env struct {
	Name, Value string
	From        Origin
}

// Option 是一个功能现在的状态。
type Option struct {
	Name        string
	Title       string
	Description string
	On          bool
	Default     bool // 官方默认开不开
	Args        []string
	Env         map[string]string
	Problem     string // 不能打开的原因
}

// Choice 是要拼哪一种。
type Choice struct {
	Hardware Hardware
	Variant  string
	Strategy string          // 官方的并行方式，只影响哪些功能能用；空表示不限
	Features map[string]bool // 和默认不同的功能
	// Reject 说明一个功能的参数为什么不能用，空表示能用。有几种做法时，先挑能用的。
	Reject func(args []string) string
}

// SingleNode 是官方对“一台机器、张量并行”的叫法。
const SingleNode = "single_node_tp"

// Disaggregated 是官方对“预填充和解码分离”的叫法。
const Disaggregated = "pd_cluster"

// Composed 是拼出来的启动方式，还没有并行布局。
type Composed struct {
	Model   string
	Args    []Arg
	Env     []Env
	Options []Option
	Image   string // 官方写的镜像，空表示没写
	Version string // 最低要求的引擎版本
	Nightly bool
}

// Compose 按官方的规则拼：模型 → 精度 → 卡 → 功能，同一个参数后面的说了算。
func (r *Recipe) Compose(c Choice) *Composed {
	name := c.Variant
	if _, ok := r.Variants[name]; !ok {
		name = defaultVariant // 单独列出来的那种配方，内容已经并进默认的版本
	}
	v := r.Variants[name]
	out := &Composed{
		Model:   cmp.Or(v.ModelID, r.Model.ID),
		Version: cmp.Or(v.MinVersion, r.Model.MinVersion),
		Nightly: r.Model.Nightly,
		Image:   cmp.Or(v.DockerImage.For(c.Hardware.Brand), r.Model.DockerImage.For(c.Hardware.Brand)),
	}
	if v.Nightly != nil {
		out.Nightly = *v.Nightly
	}
	b := builder{canon: catalog.Canon(nil), out: out}
	if len(v.BaseArgs) > 0 {
		b.args(v.BaseArgs, FromVariant, "")
	} else {
		b.args(r.Model.BaseArgs, FromModel, "")
	}
	b.env(r.Model.BaseEnv, FromModel)
	b.args(v.ExtraArgs, FromVariant, "")
	b.env(v.ExtraEnv, FromVariant)
	b.unset(v.RemoveEnv)
	for _, m := range []map[string]Override{r.HardwareOverrides, v.HardwareOverrides} {
		for _, o := range layers(m, c.Hardware) {
			b.args(o.ExtraArgs, FromHardware, "")
			b.env(o.ExtraEnv, FromHardware)
			b.unset(o.RemoveEnv)
			out.Image = cmp.Or(o.DockerImage.For(c.Hardware.Brand), out.Image)
		}
	}
	for i := range r.Features {
		o, ok := r.option(&r.Features[i], &v, name, c)
		if !ok {
			continue
		}
		out.Options = append(out.Options, o)
		if o.On {
			b.args(o.Args, FromFeature, o.Name)
			b.env(o.Env, FromFeature)
		}
	}
	return out
}

// option 算出一个功能的状态；这个精度没有这个功能时 ok 为假。
func (r *Recipe) option(f *Feature, v *Variant, variant string, c Choice) (o Option, ok bool) {
	if v.SupportedFeatures != nil && !slices.Contains(*v.SupportedFeatures, f.Name) {
		return o, false
	}
	o = Option{Name: f.Name, Title: cmp.Or(f.Label, f.Name), Description: f.Description, Args: f.Args, Env: f.Env}
	swap := func(m map[string]Swap) {
		s, _ := closest(m, c.Hardware)
		if s.Args != nil {
			o.Args = *s.Args
		}
		if s.Env != nil {
			o.Env = *s.Env
		}
	}
	swap(f.Overrides)
	unsupported := func(m map[string]string) bool {
		s, _ := closest(m, c.Hardware)
		return s == "unsupported"
	}
	switch {
	case unsupported(f.Hardware):
		o.Problem = "官方写明这种卡不支持"
	case c.Strategy != "" && len(f.Strategies) > 0 && !slices.Contains(f.Strategies, c.Strategy):
		o.Problem = "官方写明这种并行方式不支持"
	case len(f.KVConnector) > 0:
		o.Problem = "需要单独的 KV 缓存组件，暂不支持"
	}
	reject := func(args []string) string {
		if c.Reject == nil {
			return ""
		}
		return c.Reject(args)
	}
	if len(f.Modes) > 0 {
		var usable []*Mode
		for i := range f.Modes {
			m := &f.Modes[i]
			if (len(m.Variants) == 0 || slices.Contains(m.Variants, variant) || slices.Contains(m.Variants, r.Meta.Variant)) && !unsupported(m.Hardware) {
				usable = append(usable, m)
			}
		}
		if len(usable) == 0 {
			return o, false
		}
		ours := func(m *Mode) []string { // 这种卡上的参数
			if s, ok := closest(m.Overrides, c.Hardware); ok && s.Args != nil {
				return *s.Args
			}
			return m.Args
		}
		if ok := slices.DeleteFunc(slices.Clone(usable), func(m *Mode) bool { return reject(ours(m)) != "" }); len(ok) > 0 {
			usable = ok
		}
		m := usable[0]
		for _, want := range []string{f.DefaultMode, v.DefaultModes[f.Name]} {
			if i := slices.IndexFunc(usable, func(m *Mode) bool { return m.Name == want }); i >= 0 {
				m = usable[i]
			}
		}
		o.Args, o.Title = m.Args, cmp.Or(f.Label, f.Name)+" · "+cmp.Or(m.Label, m.Name)
		if m.Env != nil {
			o.Env = m.Env
		}
		swap(m.Overrides)
	}
	o.Problem = cmp.Or(o.Problem, reject(o.Args))
	_, forced := v.DefaultModes[f.Name]
	o.Default = forced || !slices.Contains(r.OptIn, f.Name) && !slices.Contains(r.HardwareOptIn[c.Hardware.ID], f.Name)
	o.On = o.Default
	if on, set := c.Features[f.Name]; set {
		o.On = on
	}
	o.On = o.On && o.Problem == ""
	return o, true
}

type builder struct {
	canon func(string) string
	out   *Composed
}

func (b *builder) args(words []string, from Origin, feature string) {
	_, gs := catalog.SplitArgs(words)
	for _, g := range gs {
		b.out.Args = slices.DeleteFunc(b.out.Args, func(a Arg) bool { return b.canon(a.Flag) == b.canon(g.Flag) })
		b.out.Args = append(b.out.Args, Arg{Arg: g, From: from, Feature: feature})
	}
}

func (b *builder) env(m map[string]string, from Origin) {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		b.unset([]string{k})
		b.out.Env = append(b.out.Env, Env{k, m[k], from})
	}
}

func (b *builder) unset(names []string) {
	b.out.Env = slices.DeleteFunc(b.out.Env, func(e Env) bool { return slices.Contains(names, e.Name) })
}

// OnlyFor 判断一个参数或环境变量是不是只写给某些卡的；模型和功能本身也写了的不算。
func (r *Recipe) OnlyFor(name string) bool {
	canon := catalog.Canon(nil)
	name = canon(name)
	has := func(args []string) bool {
		_, gs := catalog.SplitArgs(args)
		return slices.ContainsFunc(gs, func(g catalog.Arg) bool { return canon(g.Flag) == name })
	}
	named := func(m map[string]string) bool {
		for k := range m {
			if canon(k) == name {
				return true
			}
		}
		return false
	}
	some := false
	over := func(m map[string]Override) {
		for _, o := range m {
			some = some || has(o.ExtraArgs) || named(o.ExtraEnv)
		}
	}
	if has(r.Model.BaseArgs) || named(r.Model.BaseEnv) {
		return false
	}
	over(r.HardwareOverrides)
	for _, v := range r.Variants {
		if has(v.BaseArgs) || has(v.ExtraArgs) || named(v.ExtraEnv) {
			return false
		}
		over(v.HardwareOverrides)
	}
	for i := range r.Features {
		f := &r.Features[i]
		if has(f.Args) || named(f.Env) || slices.ContainsFunc(f.Modes, func(m Mode) bool { return has(m.Args) || named(m.Env) }) {
			return false
		}
	}
	return some
}

// Check 按官方推荐的那一种拼一遍，返回和官方那条命令不同的地方；空表示一致。
// skip 是由平台决定的参数和环境变量，例如并行布局，不用比。
func (r *Recipe) Check(skip func(name string) bool) []string {
	rc := r.Recommended
	if rc == nil {
		return []string{"官方没有给出拼好的命令"}
	}
	argv := rc.Argv
	if len(argv) == 0 {
		argv = rc.HeadArgv
	}
	if len(argv) == 0 {
		return []string{"官方的命令要分成几条启动"}
	}
	hw := Hardware{ID: rc.Hardware, Arch: rc.Profile.Arch, Generation: rc.Profile.Generation, Brand: strings.ToLower(rc.Profile.Brand)}
	mine := r.Compose(Choice{Hardware: hw, Variant: rc.Variant, Strategy: rc.Strategy})
	canon := catalog.Canon(nil)
	index := func(gs []catalog.Arg) map[string]string {
		out := map[string]string{}
		for _, g := range gs {
			if k := canon(g.Flag); !skip(g.Flag) && !skip(k) {
				out[k] = strings.Join(g.Vals, " ")
			}
		}
		return out
	}
	_, theirs := catalog.SplitArgs(argv)
	ours := make([]catalog.Arg, len(mine.Args))
	for i, a := range mine.Args {
		ours[i] = a.Arg
	}
	want, got := index(theirs), index(ours)
	for f := range index(func() []catalog.Arg { _, gs := catalog.SplitArgs(rc.Spec.Args); return gs }()) {
		if _, ok := got[f]; !ok {
			delete(want, f) // 只和并行方式有关
		}
	}
	var out []string
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if v, ok := got[k]; !ok {
			out = append(out, "少了 "+k)
		} else if v != want[k] {
			out = append(out, k+" 的取值不同")
		}
	}
	for _, k := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[k]; !ok {
			out = append(out, "多了 "+k)
		}
	}
	env := map[string]string{}
	for _, e := range mine.Env {
		env[e.Name] = e.Value
		if v, ok := rc.Env[e.Name]; !skip(e.Name) && (!ok || v != e.Value) {
			out = append(out, "环境变量 "+e.Name+" 不同")
		}
	}
	for _, k := range slices.Sorted(maps.Keys(rc.Env)) {
		_, ours := env[k]
		_, strategy := rc.Spec.Env[k]
		if !ours && !strategy && !skip(k) {
			out = append(out, "少了环境变量 "+k)
		}
	}
	return out
}

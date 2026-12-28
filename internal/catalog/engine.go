// SPDX-License-Identifier: Apache-2.0

// Package catalog 加载和校验引擎版本与诊断规则，并把引擎版本加部署渲染成启动参数。
// 引擎的参数名、指标名、日志标志只来自配置，这里不出现任何引擎专有的名字。
package catalog

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/yamlx"
)

// 统一指标名。
const (
	MetricWaiting     = "waiting"
	MetricRunning     = "running"
	MetricKVUsage     = "kv_usage"
	MetricTTFT        = "ttft_seconds"
	MetricGenerated   = "generated_tokens"
	MetricPreemptions = "preemptions"
)

var knownMetrics = map[string]bool{MetricWaiting: true, MetricRunning: true, MetricKVUsage: true, MetricTTFT: true, MetricGenerated: true, MetricPreemptions: true}

// 启动进度标志。
const (
	MarkerLoading = "loading_weights"
	MarkerLoaded  = "weights_loaded"
	// MarkerProgress 是带一个捕获组的正则，捕获已加载的百分比。
	MarkerProgress = "progress"
)

var knownMarkers = map[string]bool{MarkerLoading: true, MarkerLoaded: true, MarkerProgress: true}

// EndpointPaths 是 endpoints 里的名字对应的标准推理路径。
var EndpointPaths = map[string][]string{
	"chat":           {"/v1/chat/completions"},
	"completions":    {"/v1/completions"},
	"embeddings":     {"/v1/embeddings"},
	"rerank":         {"/v1/rerank"},
	"transcriptions": {"/v1/audio/transcriptions"},
	"speech":         {"/v1/audio/speech"},
	"images":         {"/v1/images/generations", "/v1/images/edits"},
	"realtime":       {"/v1/realtime"},
	"responses":      {"/v1/responses"},
	"messages":       {"/v1/messages", "/v1/messages/count_tokens"},
}

// Paths 展开接口白名单。以 / 开头的条目按原样作为路径。
func Paths(ev *api.EngineVersionSpec) []string {
	var out []string
	for _, e := range ev.Endpoints {
		if strings.HasPrefix(e, "/") {
			out = append(out, e)
			continue
		}
		out = append(out, EndpointPaths[e]...)
	}
	return out
}

var placeholderRe = regexp.MustCompile(`\{\{\s*([^{}]*?)\s*\}\}`)

var knownPlaceholders = map[string]bool{
	"model_path": true, "served_name": true, "bind_addr": true, "port": true, "api_key": true,
	"tp": true, "pp": true, "dp": true, "local_dp": true, "start_rank": true, "device_count": true, "nnodes": true, "node_rank": true,
	"master_addr": true, "dist_port": true, "memory_fraction": true, "memory_fraction_free": true, "adapter_name": true, "adapter_path": true,
}

// 音色上传表单里各项内容的名字，值是引擎用的字段名。
const (
	VoiceName    = "name"
	VoiceAudio   = "audio"
	VoiceConsent = "consent"
	VoiceText    = "text"
)

// AdapterMount 是 LoRA 适配器在容器里的目录。节点代理把适配器的缓存只读挂载到这里。
func AdapterMount(name string) string { return "/adapters/" + name }

// AdapterModel 返回请求里选中某个适配器要用的 model 值。
func AdapterModel(ev *api.EngineVersionSpec, served, name string) (string, error) {
	if ev.Adapters == nil {
		return "", fmt.Errorf("引擎版本 %s %s 没有声明 adapters，不能加载 LoRA 适配器", ev.Engine, ev.Name)
	}
	return Vars{ServedName: served, AdapterName: name, AdapterPath: AdapterMount(name)}.Expand(ev.Adapters.Model)
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ParseEngineVersion 解析并校验一份引擎版本；错误指明行号。
func ParseEngineVersion(data []byte) (*api.EngineVersionSpec, error) {
	var ev api.EngineVersionSpec
	root, err := yamlx.Decode(data, &ev)
	if err != nil {
		return nil, err
	}
	bad := func(key, format string, a ...any) error {
		n := yamlx.Find(root, key)
		if n == nil {
			n = root
		}
		return yamlx.Errorf(n, key, format, a...)
	}
	if ev.Kind != "" && ev.Kind != "EngineVersion" {
		return nil, bad("kind", "应为 EngineVersion")
	}
	if !nameRe.MatchString(ev.Engine) {
		return nil, bad("engine", "必填，只能包含字母、数字和 . _ -")
	}
	if !nameRe.MatchString(ev.Name) {
		return nil, bad("name", "必填，只能包含字母、数字和 . _ -")
	}
	if ev.Image == "" {
		return nil, bad("image", "必填")
	}
	if err := yamlx.Scalars(root, "", func(n *yaml.Node, path string) error {
		for _, m := range placeholderRe.FindAllStringSubmatch(n.Value, -1) {
			if !knownPlaceholders[m[1]] && !strings.HasPrefix(m[1], "env.") {
				return yamlx.Errorf(n, path, "未知的占位符 {{%s}}", m[1])
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if _, ok := parseVersion(ev.Version); ev.Version != "" && !ok {
		return nil, bad("version", "应为 0.35.0 这样的版本号；只有两段时要加引号")
	}
	if m := ev.Import; m != nil {
		for _, a := range slices.Concat(m.CodeArgs, m.IgnoreArgs, m.OtherModels) {
			if !strings.HasPrefix(a, "-") {
				return nil, bad("import", "参数名应以 - 开头：%q", a)
			}
		}
	}
	for k := range ev.LayoutArgs {
		if k != "tp" && k != "pp" && k != "dp" && k != "ep" {
			return nil, bad("layout_args", "只支持 tp、pp、dp、ep，不支持 %q", k)
		}
	}
	for k, vs := range ev.Aliases {
		for _, a := range append([]string{k}, vs...) {
			if !strings.HasPrefix(a, "-") {
				return nil, bad("aliases", "参数名应以 - 开头：%q", a)
			}
		}
	}
	if err := checkParams(ev.Params); err != nil {
		return nil, bad("params", "%v", err)
	}
	for k, v := range ev.ProgressMarkers {
		if !knownMarkers[k] {
			return nil, bad("progress_markers", "未知的标志 %q", k)
		}
		if _, err := regexp.Compile(v); err != nil {
			return nil, bad("progress_markers", "%s 不是合法的正则表达式：%v", k, err)
		}
	}
	if ev.Ready == nil || !strings.HasPrefix(ev.Ready.Http, "/") {
		return nil, bad("ready", "必须写 http，值是以 / 开头的就绪地址")
	}
	if ev.Ready.Timeout != "" {
		if _, err := time.ParseDuration(ev.Ready.Timeout); err != nil {
			return nil, bad("ready", "timeout 应为 10m 这样的时长")
		}
	}
	if ev.Metrics != nil {
		if !strings.HasPrefix(ev.Metrics.Path, "/") {
			return nil, bad("metrics", "path 应以 / 开头")
		}
		for k := range ev.Metrics.Map {
			if !knownMetrics[k] {
				return nil, bad("metrics", "未知的统一指标 %q", k)
			}
		}
	}
	for _, e := range ev.Endpoints {
		if _, ok := EndpointPaths[e]; !ok && !strings.HasPrefix(e, "/") {
			return nil, bad("endpoints", "未知的接口 %q；非标准接口请直接写以 / 开头的路径", e)
		}
	}
	if a := ev.Adapters; a != nil {
		if len(a.Each) == 0 || !strings.Contains(strings.Join(a.Each, " "), "adapter_path") {
			return nil, bad("adapters", "each 必填，并要用到 {{adapter_path}}")
		}
		if !strings.Contains(a.Model, "adapter_name") {
			return nil, bad("adapters", "model 必填，并要用到 {{adapter_name}}")
		}
	}
	if v := ev.Voices; v != nil {
		if !strings.HasPrefix(v.Path, "/") || v.List == "" {
			return nil, bad("voices", "path 应以 / 开头，list 必填")
		}
		for k := range v.Form {
			if k != VoiceName && k != VoiceAudio && k != VoiceConsent && k != VoiceText {
				return nil, bad("voices", "form 只支持 name、audio、consent、text，不支持 %q", k)
			}
		}
		if v.Form[VoiceName] == "" || v.Form[VoiceAudio] == "" {
			return nil, bad("voices", "form 里 name 和 audio 必填")
		}
	}
	for i, d := range ev.CacheDirs {
		// 挂载点会盖住镜像里原有的内容，所以不能是根目录或平台自己用的目录。
		if !path.IsAbs(d) || path.Clean(d) != d || strings.Count(d, "/") < 2 || strings.HasPrefix(d, "/adapters/") || strings.HasPrefix(d, "/model/") {
			return nil, bad("cache_dirs", "应为容器里的绝对路径，至少两层，例如 /root/.cache/vllm：%q", d)
		}
		if slices.Contains(ev.CacheDirs[:i], d) {
			return nil, bad("cache_dirs", "%q 写了两遍", d)
		}
	}
	if ev.ShmSize != "" {
		if _, err := ParseSize(ev.ShmSize); err != nil {
			return nil, bad("shm_size", "%v", err)
		}
	}
	if ev.MemoryOverhead != "" {
		if len(ev.MemoryBudgetArgs) == 0 {
			return nil, bad("memory_overhead", "要和 memory_budget_args 一起写，没有显存参数时它不起作用")
		}
		if _, err := parseOverhead(ev.MemoryOverhead); err != nil {
			return nil, bad("memory_overhead", "%v", err)
		}
	}
	if ev.Requires != nil && ev.Requires.Cuda != "" {
		if _, ok := parseVersion(ev.Requires.Cuda); !ok {
			return nil, bad("requires", "cuda 应为 12.9 这样的版本号，并加引号")
		}
	}
	if len(ev.Devices) == 0 {
		return nil, bad("devices", "必填，列出适用的设备厂商")
	}
	return &ev, nil
}

// Layout 是补全默认值后的并行布局。
type Layout struct {
	TP, PP, DP int
	EP         bool
	Nodes      int // 固定拆到几台机器；0 表示一台放不下才拆
}

// Members 是跨节点时成员的参数，和由谁对外提供接口。
func Members(ev *api.EngineVersionSpec, l Layout, size int) *api.EngineMembers {
	m := ev.MultiNode
	switch {
	case m == nil:
		return nil
	case len(m.Dp.All) > 0 && l.DP > 1 && size > 1 && l.DP%size == 0: // 每台机器上都是几份完整的副本
		return &m.Dp
	}
	return &api.EngineMembers{All: m.All, NonLeader: m.NonLeader, ServeFrom: api.EngineMembersServeFrom(m.ServeFrom)}
}

// Serves 判断一个成员是否对外提供推理接口；多成员副本默认只有 0 号提供。
func Serves(ev *api.EngineVersionSpec, r api.Resources, size, rank int) bool {
	if size <= 1 || rank == 0 {
		return true
	}
	l, err := ResolveLayout(r)
	if err != nil {
		return false
	}
	m := Members(ev, l, size)
	return m != nil && m.ServeFrom == "all"
}

// Devices 是每个副本需要的卡数。
func (l Layout) Devices() int { return l.TP * l.PP * l.DP }

// ResolveLayout 从部署的资源得到并行布局；devices: N 等价于 tp: N。
func ResolveLayout(r api.Resources) (Layout, error) {
	l := Layout{TP: r.Layout.Tp, PP: r.Layout.Pp, DP: r.Layout.Dp, EP: r.Layout.Ep, Nodes: r.Layout.Nodes}
	for _, x := range []int{l.TP, l.PP, l.DP, l.Nodes, r.Devices} {
		if x < 0 {
			return l, errors.New("并行布局和卡数不能是负数")
		}
	}
	set := l.TP+l.PP+l.DP > 0
	for _, p := range []*int{&l.TP, &l.PP, &l.DP} {
		if *p == 0 {
			*p = 1
		}
	}
	if r.Devices > 0 {
		if set && l.Devices() != r.Devices {
			return l, fmt.Errorf("devices 是 %d，但并行布局需要 %d 张卡；只写其中一个即可", r.Devices, l.Devices())
		}
		if !set {
			l.TP = r.Devices
		}
	}
	if l.Nodes > 0 && l.Devices()%l.Nodes != 0 {
		return l, fmt.Errorf("每个副本 %d 张卡，不能平均分到 %d 台机器", l.Devices(), l.Nodes)
	}
	return l, nil
}

// Vars 是渲染启动参数所需的值。
type Vars struct {
	ModelPath, ServedName, BindAddr, APIKey, MasterAddr string
	Port, DistPort, DeviceCount, NNodes, NodeRank       int
	Layout                                              Layout
	MemoryFraction                                      float64 // 显存预算占整张卡
	MemoryFractionFree                                  float64 // 显存预算占启动前空闲的显存
	AdapterName, AdapterPath                            string
	Env                                                 map[string]string
}

func (v Vars) lookup(name string) (string, bool) {
	switch name {
	case "model_path":
		return v.ModelPath, true
	case "served_name":
		return v.ServedName, true
	case "bind_addr":
		return v.BindAddr, true
	case "port":
		return strconv.Itoa(v.Port), true
	case "api_key":
		return v.APIKey, true
	case "tp":
		return strconv.Itoa(v.Layout.TP), true
	case "pp":
		return strconv.Itoa(v.Layout.PP), true
	case "dp":
		return strconv.Itoa(v.Layout.DP), true
	case "local_dp":
		return strconv.Itoa(v.Layout.DP / max(v.NNodes, 1)), true
	case "start_rank":
		return strconv.Itoa(v.Layout.DP / max(v.NNodes, 1) * v.NodeRank), true
	case "device_count":
		return strconv.Itoa(v.DeviceCount), true
	case "nnodes":
		return strconv.Itoa(v.NNodes), true
	case "node_rank":
		return strconv.Itoa(v.NodeRank), true
	case "master_addr":
		return v.MasterAddr, true
	case "dist_port":
		return strconv.Itoa(v.DistPort), true
	case "adapter_name":
		return v.AdapterName, v.AdapterName != ""
	case "adapter_path":
		return v.AdapterPath, v.AdapterPath != ""
	case "memory_fraction":
		return strconv.FormatFloat(v.MemoryFraction, 'f', 2, 64), true
	case "memory_fraction_free":
		return strconv.FormatFloat(v.MemoryFractionFree, 'f', 2, 64), v.MemoryFractionFree > 0
	}
	if n, ok := strings.CutPrefix(name, "env."); ok {
		val, ok := v.Env[n]
		return val, ok
	}
	return "", false
}

// Expand 替换占位符。
func (v Vars) Expand(s string) (string, error) {
	var err error
	out := placeholderRe.ReplaceAllStringFunc(s, func(m string) string {
		name := placeholderRe.FindStringSubmatch(m)[1]
		val, ok := v.lookup(name)
		if !ok && err == nil {
			err = fmt.Errorf("占位符 {{%s}} 没有值；如果是环境变量，请在部署的 env 里设置", name)
		}
		return val
	})
	return out, err
}

func (v Vars) expandAll(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, s := range in {
		x, err := v.Expand(s)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, nil
}

// BuildArgs 生成最终启动参数：
// 引擎版本的 args + layout_args + 多成员参数 + 远程代码参数 + 部署的额外参数，重复时以部署为准。
func BuildArgs(ev *api.EngineVersionSpec, dep *api.DeploymentSpec, v Vars) ([]string, error) {
	base := append([]string{}, ev.Args...)
	for _, k := range []string{"tp", "pp", "dp", "ep"} {
		tpl, ok := ev.LayoutArgs[k]
		if !ok {
			continue
		}
		if (k == "tp" && v.Layout.TP > 1) || (k == "pp" && v.Layout.PP > 1) || (k == "dp" && v.Layout.DP > 1) || (k == "ep" && v.Layout.EP) {
			base = append(base, tpl)
		}
	}
	if v.NNodes > 1 {
		m := Members(ev, v.Layout, v.NNodes)
		if m == nil {
			return nil, fmt.Errorf("引擎版本 %s %s 没有声明 multi_node，不能跨节点", ev.Engine, ev.Name)
		}
		base = append(base, m.All...)
		if v.NodeRank > 0 {
			base = append(base, m.NonLeader...)
		}
	}
	if v.MemoryFraction > 0 {
		base = append(base, ev.MemoryBudgetArgs...)
	}
	if dep.TrustRemoteCode {
		base = append(base, ev.RemoteCodeArgs...)
	}
	base, err := v.expandAll(base)
	if err != nil {
		return nil, err
	}
	lora, err := adapterArgs(ev, dep, v)
	if err != nil {
		return nil, err
	}
	base = append(base, lora...)
	return MergeArgs(base, dep.Args, ev.Aliases), nil
}

func adapterArgs(ev *api.EngineVersionSpec, dep *api.DeploymentSpec, v Vars) ([]string, error) {
	if len(dep.Adapters) == 0 {
		return nil, nil
	}
	if ev.Adapters == nil {
		return nil, fmt.Errorf("引擎版本 %s %s 没有声明 adapters，不能加载 LoRA 适配器", ev.Engine, ev.Name)
	}
	out, err := v.expandAll(ev.Adapters.Args)
	if err != nil {
		return nil, err
	}
	for _, a := range dep.Adapters {
		v.AdapterName, v.AdapterPath = a.Name, AdapterMount(a.Name)
		each, err := v.expandAll(ev.Adapters.Each)
		if err != nil {
			return nil, err
		}
		out = append(out, each...)
	}
	return out, nil
}

// FlagName 返回参数名；不是参数时返回空。负数不算参数。
func FlagName(s string) string {
	if len(s) < 2 || s[0] != '-' {
		return ""
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return ""
	}
	n, _, _ := strings.Cut(s, "=")
	return n
}

// Canon 返回把别名统一后的参数名映射函数。
func Canon(aliases map[string][]string) func(string) string {
	norm := func(s string) string { return strings.ReplaceAll(s, "_", "-") }
	m := map[string]string{}
	for k, vs := range aliases {
		for _, a := range vs {
			m[norm(a)] = norm(k)
		}
	}
	return func(s string) string {
		s = norm(s)
		if c, ok := m[s]; ok {
			return c
		}
		return s
	}
}

// MergeArgs 去掉 base 中被 extra 覆盖的参数，再原样追加 extra。
func MergeArgs(base, extra []string, aliases map[string][]string) []string {
	c := Canon(aliases)
	over := map[string]bool{}
	for _, s := range extra {
		if n := FlagName(s); n != "" {
			over[c(n)] = true
		}
	}
	out := make([]string, 0, len(base)+len(extra))
	drop := false
	for _, s := range base {
		if n := FlagName(s); n != "" {
			drop = over[c(n)]
		}
		if !drop {
			out = append(out, s)
		}
	}
	return append(out, extra...)
}

// OverriddenFlags 列出 extra 覆盖了哪些由平台生成的参数，用于提示。
func OverriddenFlags(base, extra []string, aliases map[string][]string) []string {
	c := Canon(aliases)
	have := map[string]bool{}
	for _, s := range base {
		if n := FlagName(s); n != "" {
			have[c(n)] = true
		}
	}
	var out []string
	for _, s := range extra {
		if n := FlagName(s); n != "" && have[c(n)] {
			out = append(out, n)
		}
	}
	return out
}

// UsesRemoteCode 判断额外参数里是否直接打开了远程代码。
func UsesRemoteCode(ev *api.EngineVersionSpec, args []string) bool {
	return len(OverriddenFlags(ev.RemoteCodeArgs, args, ev.Aliases)) > 0
}

// ParseSize 解析 16Gi、512Mi、8G 这样的容量。
func ParseSize(s string) (int64, error) {
	units := []struct {
		suffix string
		mul    float64
	}{{"Ti", 1 << 40}, {"Gi", 1 << 30}, {"Mi", 1 << 20}, {"Ki", 1 << 10}, {"T", 1e12}, {"G", 1e9}, {"M", 1e6}, {"K", 1e3}, {"", 1}}
	for _, u := range units {
		if n, ok := strings.CutSuffix(strings.TrimSpace(s), u.suffix); ok {
			x, err := strconv.ParseFloat(n, 64)
			if err != nil || x <= 0 {
				break
			}
			return int64(x * u.mul), nil
		}
	}
	return 0, fmt.Errorf("容量格式不对：%q，应为 16Gi 这样的写法", s)
}

// parseOverhead 解析额外显存；和一般容量不同，它可以是 0。
func parseOverhead(s string) (int64, error) {
	if strings.TrimSpace(s) == "0" {
		return 0, nil
	}
	return ParseSize(s)
}

// minUsable 是显存预算减去额外显存后至少要剩下的。
const minUsable = 256 << 20

// EngineMemory 返回显存预算里交给引擎显存参数的那部分：减去额外显存，部署写了就用部署的，否则用引擎版本的。
// 引擎版本没有显存参数时不换算，也就不减。
func EngineMemory(ev *api.EngineVersionSpec, r api.Resources) (int64, error) {
	b, err := ParseSize(r.MemoryBudget)
	if err != nil {
		return 0, fmt.Errorf("显存预算：%w", err)
	}
	var over int64
	text := cmp.Or(r.MemoryOverhead, ev.MemoryOverhead)
	if text != "" {
		if over, err = parseOverhead(text); err != nil {
			return 0, fmt.Errorf("额外显存：%w", err)
		}
	}
	if len(ev.MemoryBudgetArgs) == 0 {
		over = 0
	}
	if b-over < minUsable {
		if over == 0 {
			return 0, fmt.Errorf("显存预算至少 256Mi，现在是 %s", r.MemoryBudget)
		}
		return 0, fmt.Errorf("显存预算 %s 减去额外显存 %s 后不到 256Mi，引擎没法启动；请调大预算，或调小额外显存", r.MemoryBudget, text)
	}
	return b - over, nil
}

func parseVersion(s string) ([]int, bool) {
	var out []int
	for _, p := range strings.Split(s, ".") {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// VersionLess 比较 12.9 与 13.0 这样的版本号；无法解析时返回 false。
func VersionLess(a, b string) bool {
	x, ok1 := parseVersion(a)
	y, ok2 := parseVersion(b)
	if !ok1 || !ok2 {
		return false
	}
	for i := 0; i < len(x) || i < len(y); i++ {
		var p, q int
		if i < len(x) {
			p = x[i]
		}
		if i < len(y) {
			q = y[i]
		}
		if p != q {
			return p < q
		}
	}
	return false
}

// SortedKeys 返回排好序的键，保证输出稳定。
func SortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// LayoutArgList 列出并行布局对应的全部参数模板。
func LayoutArgList(ev *api.EngineVersionSpec) []string {
	var out []string
	for _, k := range SortedKeys(ev.LayoutArgs) {
		out = append(out, ev.LayoutArgs[k])
	}
	return out
}

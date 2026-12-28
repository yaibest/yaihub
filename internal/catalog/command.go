// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// Imported 是从一条命令里认出来的部署配置。
type Imported struct {
	Engine   *api.EngineVersionSpec
	Image    string // 和引擎版本不同时才有
	Imaged   bool   // 命令里写明了镜像，引擎版本是按它找的
	Model    api.ModelRef
	Served   string // 对外的模型名，用作服务名
	Layout   api.Layout
	Args     []string
	Env      map[string]string
	Remote   bool
	Notes    []string
	General  []string          // Notes 里和某一个参数、环境变量无关的
	Raw      []Arg             // 原来的全部参数
	RawEnv   map[string]string // 原来的全部环境变量
	launched launched
}

// launched 是去掉 docker、环境变量这些外壳后剩下的命令。
type launched struct {
	words  []string // 引擎的命令；容器里省略了程序名时只有参数
	image  string
	env    map[string]string
	mounts [][2]string // 主机目录、容器目录
	cards  int
	notes  []string
}

// ImportCommand 把用户平时用的启动命令解析成部署配置。认不出的参数原样留下，不能带过来的写进 Notes。
// 引擎的命令写法来自引擎版本的 import，这里不出现任何引擎的参数名。
// evs 是能用的引擎版本，同一个引擎新的在前。
func ImportCommand(text string, evs []*api.EngineVersionSpec) (*Imported, error) {
	l, err := unwrap(text, evs)
	if err != nil {
		return nil, err
	}
	ev, words := matchEngine(l, evs)
	if ev == nil {
		var known []string
		for _, e := range evs {
			if e.Import != nil && len(e.Import.Commands) > 0 && !slices.Contains(known, e.Import.Commands[0]) {
				known = append(known, e.Import.Commands[0])
			}
		}
		return nil, fmt.Errorf("没有认出引擎。支持 %s，以及用它们官方镜像的 docker run", strings.Join(known, "、"))
	}
	out := &Imported{Engine: ev, Env: map[string]string{}, Notes: l.notes, General: slices.Clone(l.notes), RawEnv: l.env, launched: *l}
	if l.image != "" {
		out.Imaged = true
		if tag := imageTag(l.image); tag != imageTag(ev.Image) || !sameRepo(l.image, ev.Image) {
			i := slices.IndexFunc(evs, func(e *api.EngineVersionSpec) bool {
				return e.Engine == ev.Engine && sameRepo(l.image, e.Image) && imageTag(e.Image) == tag
			})
			if i >= 0 {
				ev, out.Engine = evs[i], evs[i]
			} else {
				out.Image = l.image
				out.note("镜像 %s 没有对应的引擎版本，保留了这个镜像，其余按 %s %s 处理", l.image, ev.Engine, ev.Name)
			}
		}
	}
	if err := out.readArgs(words); err != nil {
		return nil, err
	}
	out.readEnv()
	if l.cards > 1 && max(out.Layout.Tp, 1)*max(out.Layout.Pp, 1)*max(out.Layout.Dp, 1) == 1 {
		out.note("原来的命令能看到 %d 张卡，但没有写并行布局，引擎只会用 1 张", l.cards)
	}
	return out, nil
}

func (m *Imported) note(format string, a ...any) {
	m.Notes = append(m.Notes, fmt.Sprintf(format, a...))
}

// general 记下和某一个参数无关的提示。
func (m *Imported) general(format string, a ...any) {
	m.note(format, a...)
	m.General = append(m.General, m.Notes[len(m.Notes)-1])
}

// ---------- 外壳：脚本、环境变量、docker run ----------

var assignRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// unwrap 从脚本里找出启动引擎的那一条命令，记下它前面设置的环境变量。
func unwrap(text string, evs []*api.EngineVersionSpec) (*launched, error) {
	l := &launched{env: map[string]string{}}
	cmds, err := splitShell(text)
	if err != nil {
		return nil, err
	}
	for depth := 0; depth < 4; depth++ {
		again := false
		for _, w := range cmds {
			w, sets := trimPrefix(w, l.env)
			if sets || len(w) == 0 {
				continue
			}
			if name := path.Base(w[0]); (name == "docker" || name == "podman" || name == "nerdctl") && slices.Contains(w[:min(len(w), 4)], "run") {
				if err := l.docker(w[slices.Index(w, "run")+1:], evs); err != nil {
					return nil, err
				}
				w = l.words
				if len(w) == 0 {
					return l, nil
				}
			}
			// bash -c "…"：里面还是一段脚本。
			if name := path.Base(w[0]); name == "bash" || name == "sh" {
				if i := slices.IndexFunc(w, func(s string) bool { return regexp.MustCompile(`^-[a-z]*c$`).MatchString(s) }); i > 0 && i+1 < len(w) {
					if cmds, err = splitShell(w[i+1]); err != nil {
						return nil, err
					}
					again = true
					break
				}
			}
			l.words = w
			if ev, _ := matchEngine(l, evs); ev != nil {
				return l, nil
			}
		}
		if !again {
			break
		}
	}
	if len(l.words) == 0 {
		return nil, errors.New("里面没有命令")
	}
	return l, nil
}

// trimPrefix 去掉命令前面的提示符、sudo 和变量赋值。整条都是在设置变量时 sets 为真。
func trimPrefix(w []string, env map[string]string) (rest []string, sets bool) {
	for len(w) > 0 {
		switch {
		case w[0] == "export":
			for _, x := range w[1:] {
				if k, v, ok := strings.Cut(x, "="); ok {
					env[k] = v
				}
			}
			return nil, true
		case assignRe.MatchString(w[0]):
			k, v, _ := strings.Cut(w[0], "=")
			env[k] = v
		case slices.Contains([]string{"$", "sudo", "-E", "nohup", "exec", "time", "env"}, w[0]):
		default:
			return w, false
		}
		w = w[1:]
	}
	return nil, true
}

// docker run 里后面跟一个值的选项。只在镜像名认不出来时用来找镜像的位置。
var dockerValues = strings.Fields(`-e --env --env-file -v --volume --mount -p --publish --name --gpus --ipc --shm-size --network --net --restart -w --workdir
	-u --user --runtime --ulimit --entrypoint -m --memory --memory-swap --cpus --cpuset-cpus --device -l --label -h --hostname --add-host --log-opt --log-driver
	--cap-add --cap-drop --security-opt --pid --platform --pull --group-add --tmpfs --expose --dns --userns --uts --health-cmd --stop-timeout --cgroupns`)

func (l *launched) docker(w []string, evs []*api.EngineVersionSpec) error {
	at := slices.IndexFunc(w, func(s string) bool { return knownImage(s, evs) })
	opts := map[string][]string{}
	i := 0
	for i < len(w) && i != at && strings.HasPrefix(w[i], "-") {
		k, v, ok := strings.Cut(w[i], "=")
		if !ok && slices.Contains(dockerValues, k) && i+1 < len(w) {
			i++
			v = w[i]
		} else if !ok && len(k) > 2 && k[1] != '-' && slices.Contains(dockerValues, k[:2]) { // -p8000:8000
			k, v = k[:2], k[2:]
		}
		opts[k] = append(opts[k], v)
		i++
	}
	if at < 0 {
		at = i
	}
	if at >= len(w) {
		return errors.New("docker run 里没有找到镜像")
	}
	get := func(names ...string) (out []string) {
		for _, n := range names {
			out = append(out, opts[n]...)
		}
		return out
	}
	l.image, l.words = w[at], w[at+1:]
	for _, x := range get("--entrypoint") {
		l.words = append([]string{x}, l.words...)
	}
	for _, x := range get("-e", "--env") {
		if k, v, ok := strings.Cut(x, "="); ok {
			l.env[k] = v
		} else {
			l.notes = append(l.notes, fmt.Sprintf("环境变量 %s 没有写值，没有带过来", x))
		}
	}
	for range get("--env-file") {
		l.notes = append(l.notes, "--env-file 里的环境变量没有带过来")
	}
	for _, x := range get("-v", "--volume") {
		if p := strings.Split(x, ":"); len(p) >= 2 {
			l.mounts = append(l.mounts, [2]string{p[0], p[1]})
		}
	}
	for _, x := range get("--mount") {
		f := map[string]string{}
		for _, kv := range strings.Split(x, ",") {
			k, v, _ := strings.Cut(kv, "=")
			f[k] = v
		}
		if src, dst := first(f["source"], f["src"]), first(f["target"], f["dst"], f["destination"]); src != "" && dst != "" {
			l.mounts = append(l.mounts, [2]string{src, dst})
		}
	}
	for _, x := range get("--gpus") {
		if _, ids, ok := strings.Cut(strings.Trim(x, `"'`), "device="); ok {
			l.cards = len(strings.Split(ids, ","))
		} else if n, err := strconv.Atoi(x); err == nil {
			l.cards = n
		}
	}
	if _, ok := opts["--privileged"]; ok {
		l.notes = append(l.notes, "平台不允许特权模式，没有带过来")
	}
	return nil
}

func first(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

// ---------- 认引擎 ----------

func matchEngine(l *launched, evs []*api.EngineVersionSpec) (*api.EngineVersionSpec, []string) {
	var best *api.EngineVersionSpec
	var rest []string
	var score [3]int
	for _, ev := range evs {
		byImage := l.image != "" && sameRepo(l.image, ev.Image)
		words, ok := afterCommand(l.words, ev)
		if !ok {
			if !byImage {
				continue
			}
			words = l.words // 官方镜像的入口就是引擎，后面直接是参数
		}
		k := [3]int{1, 0, 0} // 镜像对得上 → 带着这个引擎固定要写的参数 → 少了几个固定参数
		if byImage {
			k[0] = 2
		}
		for _, a := range ev.Args {
			if strings.Contains(a, "{{") || FlagName(a) == "" {
				continue
			}
			if slices.Contains(words, a) {
				k[1]++
			} else {
				k[2]--
			}
		}
		if best == nil || slices.Compare(k[:], score[:]) > 0 {
			best, rest, score = ev, words, k
		}
	}
	return best, rest
}

// afterCommand 找到引擎的启动命令，返回它后面的参数。
func afterCommand(words []string, ev *api.EngineVersionSpec) ([]string, bool) {
	if ev.Import == nil {
		return nil, false
	}
	for _, c := range ev.Import.Commands {
		f := strings.Fields(c)
		for i := 0; i+len(f) <= len(words) && i < 6; i++ {
			if path.Base(words[i]) == f[0] && slices.Equal(words[i+1:i+len(f)], f[1:]) {
				return words[i+len(f):], true
			}
		}
	}
	return nil, false
}

func knownImage(s string, evs []*api.EngineVersionSpec) bool {
	return slices.ContainsFunc(evs, func(ev *api.EngineVersionSpec) bool { return sameRepo(s, ev.Image) })
}

func splitImage(s string) (repo, tag string) {
	s, _, _ = strings.Cut(s, "@")
	if i := strings.LastIndexByte(s, ':'); i > strings.LastIndexByte(s, '/') {
		return s[:i], s[i+1:]
	}
	return s, "latest"
}

func imageTag(s string) string { _, t := splitImage(s); return t }

// ImageRepo 是镜像仓库的完整地址，省略的部分补齐；tag 没写是 latest，写的是摘要时为空。
func ImageRepo(s string) (repo, tag string) {
	repo, tag = splitImage(s)
	if strings.Contains(s, "@") {
		tag = ""
	}
	p := strings.Split(repo, "/")
	if len(p) == 1 {
		p = []string{"library", p[0]}
	}
	if len(p) == 1 || !strings.ContainsAny(p[0], ".:") && p[0] != "localhost" {
		p = append([]string{"docker.io"}, p...)
	}
	return strings.ToLower(strings.Join(p, "/")), tag
}

// sameRepo 比较镜像仓库，不管前面有没有镜像站的地址。
func sameRepo(a, b string) bool {
	short := func(s string) string {
		r, _ := splitImage(s)
		p := strings.Split(r, "/")
		return strings.Join(p[max(0, len(p)-2):], "/")
	}
	return strings.Contains(short(a), "/") && short(a) == short(b)
}

// ---------- 参数 ----------

// Arg 是一个参数和它的取值。
type Arg struct {
	Flag string
	Vals []string
}

// SplitArgs 把一串参数按参数名分组；pos 是最前面不带参数名的部分。
func SplitArgs(words []string) (pos []string, gs []Arg) {
	for _, s := range words {
		n := FlagName(s)
		switch {
		case n != "":
			g := Arg{Flag: n}
			if len(s) > len(n) {
				g.Vals = []string{s[len(n)+1:]}
			}
			gs = append(gs, g)
		case len(gs) == 0:
			pos = append(pos, s)
		default:
			gs[len(gs)-1].Vals = append(gs[len(gs)-1].Vals, s)
		}
	}
	return pos, gs
}

var repoRe = regexp.MustCompile(`^[A-Za-z0-9][\w.-]*/[\w.-]+$`)

func looksLikeModel(s string) bool { return repoRe.MatchString(s) || strings.HasPrefix(s, "/") }

func (m *Imported) readArgs(words []string) error {
	ev := m.Engine
	c := Canon(ev.Aliases)
	flags := func(args []string, key string) map[string]bool { // 用到某个占位符的参数；key 为空时是全部
		out := map[string]bool{}
		for _, a := range args {
			if n := FlagName(a); n != "" && (key == "" || strings.Contains(a, "{{"+key+"}}")) {
				out[c(n)] = true
			}
		}
		return out
	}
	set := func(xs []string) map[string]bool { return flags(xs, "") }
	model, served, key, managed := flags(ev.Args, "model_path"), flags(ev.Args, "served_name"), flags(ev.Args, "api_key"), flags(ev.Args, "")
	revision, remote, nodes := map[string]bool{}, set(ev.RemoteCodeArgs), map[string]bool{}
	if ev.Import != nil {
		for f := range set(ev.Import.Model) {
			model[f] = true
		}
		revision = set(ev.Import.Revision)
	}
	if ev.MultiNode != nil {
		nodes = set(slices.Concat(ev.MultiNode.All, ev.MultiNode.NonLeader))
	}
	layout := map[string]string{}
	for k, a := range ev.LayoutArgs {
		layout[c(FlagName(a))] = k
	}

	pos, gs := SplitArgs(words)
	defer func() { m.Raw = gs }() // 模型可能写在后面，下面会从里面拿掉
	id := ""
	if len(pos) > 0 {
		id = pos[0]
	}
	// 模型写在后面时，会被当成前一个参数的第二个值。
	if id == "" && !slices.ContainsFunc(gs, func(g Arg) bool { return model[c(g.Flag)] }) {
		for i := range gs {
			if v := gs[i].Vals; len(v) > 1 && looksLikeModel(v[len(v)-1]) {
				id, gs[i].Vals = v[len(v)-1], v[:len(v)-1]
				break
			}
		}
	}
	var dropped []string
	for _, g := range gs {
		f, v := c(g.Flag), strings.Join(g.Vals, " ")
		n, numErr := strconv.Atoi(v)
		switch {
		case model[f] && v != "":
			id = g.Vals[0]
		case served[f]:
			if len(g.Vals) > 0 {
				m.Served = g.Vals[0]
			}
			if len(g.Vals) > 1 {
				m.general("只保留了第一个对外的模型名 %s；其余的可以再建几个服务", m.Served)
			}
		case revision[f] && v != "":
			m.Model.Revision = v
		case remote[f]:
			m.Remote = true
		case layout[f] == "ep":
			m.Layout.Ep = true
		case layout[f] != "" && numErr == nil:
			switch layout[f] {
			case "tp":
				m.Layout.Tp = n
			case "pp":
				m.Layout.Pp = n
			case "dp":
				m.Layout.Dp = n
			}
		case nodes[f]:
			dropped = append(dropped, g.Flag)
		case key[f]:
			m.note("调用密钥由平台管理，原来的 %s 没有带过来。部署后到“API 密钥”里新建", g.Flag)
		case managed[f]: // 监听地址、端口等，平台自己生成
		case len(g.Vals) == 1:
			m.Args = append(m.Args, g.Flag+"="+v)
		default:
			m.Args = append(append(m.Args, g.Flag), g.Vals...)
		}
	}
	if len(dropped) > 0 {
		m.note("跨节点的参数由平台生成，没有带过来：%s。请在“加速卡”里填并行布局", strings.Join(dropped, "、"))
	}
	if id == "" {
		return errors.New("认出了引擎，但没有找到模型。请确认命令里写了模型的仓库名或目录")
	}
	m.readModel(id)
	return nil
}

func (m *Imported) readModel(id string) {
	m.Model.Source, m.Model.Id = api.SourceHuggingFace, id
	if repoRe.MatchString(id) {
		return
	}
	m.Model.Source, m.Model.Revision = api.SourceLocal, ""
	l := &m.launched
	if l.image != "" {
		best := -1
		for i, x := range l.mounts {
			if dst := strings.TrimSuffix(x[1], "/"); (id == dst || strings.HasPrefix(id, dst+"/")) && (best < 0 || len(x[1]) > len(l.mounts[best][1])) {
				best = i
			}
		}
		if best < 0 {
			m.general("模型目录 %s 在容器里，命令没有把它挂载进来。请改成节点上的目录", id)
			return
		}
		x := l.mounts[best]
		m.Model.Id = path.Join(x[0], strings.TrimPrefix(id, strings.TrimSuffix(x[1], "/")))
		if strings.HasPrefix(x[0], "~") || strings.HasPrefix(x[0], ".") { // path.Join 会吃掉 ./
			m.Model.Id = strings.TrimSuffix(x[0], "/") + strings.TrimPrefix(id, strings.TrimSuffix(x[1], "/"))
		}
		l.mounts = slices.Delete(slices.Clone(l.mounts), best, best+1)
	}
	if !strings.HasPrefix(m.Model.Id, "/") {
		m.general("模型目录 %s 不是绝对路径，请改成节点上的绝对路径", m.Model.Id)
	}
}

var secretEnvRe = regexp.MustCompile(`(?i)(TOKEN|SECRET|PASSWORD|PASSWD|_KEY)$`)

// SecretEnv 按名字判断一个环境变量是不是密钥。
func SecretEnv(name string) bool { return secretEnvRe.MatchString(name) }

// readEnv 处理环境变量和挂载。密钥不放进明文的环境变量里。
func (m *Imported) readEnv() {
	l := &m.launched
	for _, k := range SortedKeys(l.env) {
		v := l.env[k]
		switch {
		case m.Engine.Import != nil && slices.Contains(m.Engine.Import.ModelscopeEnv, k):
			if on, err := strconv.ParseBool(v); err == nil && on && m.Model.Source == api.SourceHuggingFace {
				m.Model.Source = api.SourceModelScope
			}
		case secretEnvRe.MatchString(k):
			m.note("%s 是密钥，没有带过来。请先存成凭据再引用", k)
		case strings.HasSuffix(k, "_VISIBLE_DEVICES"):
			if v != "" && v != "all" && l.cards == 0 {
				l.cards = len(strings.Split(v, ","))
			}
			m.note("用哪几张卡由平台分配，%s 没有带过来", k)
		case strings.Contains(v, "$"):
			m.note("环境变量 %s 的值引用了别的变量，没有带过来", k)
		default:
			m.Env[k] = v
		}
	}
	for _, x := range l.mounts {
		if strings.Contains(x[0]+x[1], ".cache") {
			continue // 下载缓存由平台管理
		}
		m.general("挂载 %s → %s 没有带过来", x[0], x[1])
	}
	for _, a := range m.Args {
		if strings.Contains(a, "$") {
			m.general("启动参数 %s 里引用了变量，请改成实际的值", a)
		}
	}
}

// ---------- 分词 ----------

// splitShell 按 shell 的规则把脚本拆成一条条命令。只处理引号、转义、续行和注释，不展开变量。
func splitShell(s string) ([][]string, error) {
	var out [][]string
	var cmd []string
	var w strings.Builder
	has := false
	word := func() {
		if has {
			cmd = append(cmd, w.String())
			w.Reset()
			has = false
		}
	}
	end := func() {
		word()
		if len(cmd) > 0 {
			out = append(out, cmd)
			cmd = nil
		}
	}
	rs := []rune(strings.ReplaceAll(s, "\r\n", "\n"))
	redirect := false // 重定向后面的文件名不要
	for i := 0; i < len(rs); i++ {
		switch r := rs[i]; {
		case r == '\\' && i+1 < len(rs):
			// 从网页复制的续行，反斜杠后面常多出空格。
			j := i + 1
			for j < len(rs) && (rs[j] == ' ' || rs[j] == '\t') {
				j++
			}
			if j < len(rs) && rs[j] == '\n' {
				word()
				i = j
				continue
			}
			i++
			w.WriteRune(rs[i])
			has = true
		case r == '\\':
		case r == '\'' || r == '"':
			has = true
			for i++; i < len(rs) && rs[i] != r; i++ {
				if r == '"' && rs[i] == '\\' && i+1 < len(rs) && strings.ContainsRune("\"\\$`\n", rs[i+1]) {
					if i++; rs[i] == '\n' {
						continue
					}
				}
				w.WriteRune(rs[i])
			}
			if i >= len(rs) {
				return nil, errors.New("引号没有配对，请检查有没有漏复制")
			}
		case r == '#' && !has:
			for i+1 < len(rs) && rs[i+1] != '\n' {
				i++
			}
		case r == '>' || r == '<':
			if d := w.String(); d == "2" || d == "1" || d == "&" { // 2>&1
				w.Reset()
				has = false
			}
			word()
			redirect = true
			for i+1 < len(rs) && strings.ContainsRune(">&", rs[i+1]) {
				i++
			}
		case r == '\n' || r == ';' || r == '|' || r == '&':
			if redirect && has {
				w.Reset()
				has = false
			}
			redirect = false
			end()
		case r == ' ' || r == '\t':
			if redirect && has {
				w.Reset()
				has, redirect = false, false
				continue
			}
			word()
		default:
			w.WriteRune(r)
			has = true
		}
	}
	if redirect && has {
		w.Reset()
		has = false
	}
	end()
	return out, nil
}

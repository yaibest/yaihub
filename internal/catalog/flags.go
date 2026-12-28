// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"encoding/json"
	"slices"
	"strings"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// FlagKind 是启动命令里的一个参数归谁管，见 docs/design/15-easy-deploy.md#命令怎么拆。
type FlagKind int

// 几类参数。不认识的一律是 FlagOther，当作和模型有关，原样保留。
const (
	FlagOther   FlagKind = iota
	FlagManaged          // 监听地址、端口、密钥、对外模型名、模型本身
	FlagNodes            // 跨节点
	FlagLayout           // 并行布局
	FlagSized            // 取值由卡决定
	FlagRemote           // 打开仓库自带的代码
	FlagCode             // 会加载别的代码
	FlagIgnored          // 引擎版本写明要去掉
)

// FlagKinds 返回判断一个参数归谁管的函数，规则全部来自引擎版本。
func FlagKinds(ev *api.EngineVersionSpec) func(flag string) FlagKind {
	c := Canon(ev.Aliases)
	kinds := map[string]FlagKind{}
	add := func(k FlagKind, args ...string) {
		for _, a := range args {
			if n := FlagName(a); n != "" {
				kinds[c(n)] = k
			}
		}
	}
	for _, p := range ev.Params {
		if p.Sized {
			add(FlagSized, p.Flag)
		}
	}
	add(FlagSized, ev.MemoryBudgetArgs...)
	if m := ev.Import; m != nil {
		add(FlagIgnored, m.IgnoreArgs...)
		add(FlagCode, m.CodeArgs...)
		add(FlagManaged, slices.Concat(m.Model, m.Revision)...)
	}
	add(FlagRemote, ev.RemoteCodeArgs...)
	for _, a := range ev.LayoutArgs {
		add(FlagLayout, a)
	}
	if m := ev.MultiNode; m != nil {
		add(FlagNodes, nodeArgs(m)...)
	}
	for _, a := range ev.Args { // 没有占位符的是引擎固定要写的，用户可以改
		if strings.Contains(a, "{{") {
			add(FlagManaged, a)
		}
	}
	return func(flag string) FlagKind {
		n := c(flag)
		base, _, _ := strings.Cut(n, ".") // --x.y 是 --x 里的一个字段
		for _, k := range []string{n, base, "--" + strings.TrimPrefix(n, "--no-")} {
			if v, ok := kinds[k]; ok {
				return v
			}
		}
		return FlagOther
	}
}

// nodeArgs 是跨节点时用到的全部参数。
func nodeArgs(m *api.EngineMultiNode) []string {
	return slices.Concat(m.All, m.NonLeader, m.Dp.All, m.Dp.NonLeader)
}

// OtherModel 找出参数里要另外下载的模型，没有时返回空。self 是正在部署的模型，写它自己不算。
func OtherModel(ev *api.EngineVersionSpec, a Arg, self string) string {
	if ev.Import == nil || len(a.Vals) == 0 {
		return ""
	}
	c := Canon(ev.Aliases)
	for _, x := range ev.Import.OtherModels {
		flag, field, _ := strings.Cut(x, ".")
		v := ""
		switch {
		case c(a.Flag) == c(x):
			v = a.Vals[0]
		case field != "" && c(a.Flag) == c(flag):
			var m map[string]any
			if json.Unmarshal([]byte(a.Vals[0]), &m) == nil {
				v, _ = m[field].(string)
			}
		}
		if v != "" && !strings.EqualFold(v, self) {
			return v
		}
	}
	return ""
}

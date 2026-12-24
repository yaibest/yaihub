// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/yamlx"
)

// 失败的来源，规则按来源筛选。
const (
	SourceImage     = "image"     // 拉取镜像
	SourceBuild     = "build"     // 构建派生镜像
	SourceModel     = "model"     // 准备模型
	SourceContainer = "container" // 容器退出或日志
	SourceTimeout   = "timeout"   // 阶段超时
	SourceDevice    = "device"    // 设备插件报告的故障
)

// Rule 是一条诊断规则。
type Rule struct {
	Code       string          `json:"code"`
	Title      string          `json:"title"`
	Sources    []string        `json:"sources"`
	Patterns   []string        `json:"patterns"`
	Advice     string          `json:"advice"`
	NoRetry    bool            `json:"no_retry"`
	NewPort    bool            `json:"new_port"`
	Suggestion *RuleSuggestion `json:"suggestion"`

	res []*regexp.Regexp
}

// RuleSuggestion 描述一键重试时改什么。$1 会替换为第一个捕获组。
type RuleSuggestion struct {
	Label         string   `json:"label"`
	SetArgs       []string `json:"set_args"`
	RemoveArgs    []string `json:"remove_args"`
	DevicesFactor int      `json:"devices_factor"`
}

type ruleFile struct {
	Kind  string `json:"kind"`
	Rules []Rule `json:"rules"`
}

// ParseRules 解析诊断规则文件。
func ParseRules(data []byte) ([]Rule, error) {
	var f ruleFile
	if _, err := yamlx.Decode(data, &f); err != nil {
		return nil, err
	}
	for i := range f.Rules {
		r := &f.Rules[i]
		if r.Code == "" || r.Title == "" || r.Advice == "" {
			return nil, fmt.Errorf("第 %d 条规则缺少 code、title 或 advice", i+1)
		}
		for _, p := range r.Patterns {
			re, err := regexp.Compile(p)
			if err != nil {
				return nil, fmt.Errorf("规则 %s 的正则表达式不合法：%w", r.Code, err)
			}
			r.res = append(r.res, re)
		}
	}
	return f.Rules, nil
}

// Diagnosed 是诊断结果加上重试策略。
type Diagnosed struct {
	api.Diagnosis
	NoRetry, NewPort bool
}

const maxLogLines = 200

var errorLine = regexp.MustCompile(`(?i)error|exception|traceback|fatal|failed|panic`)

// echoLine 是引擎启动时回显的全部参数。它不是报错，却什么词都有，例如 nccl_port 和 timeout，匹配时跳过。
var echoLine = regexp.MustCompile(`server_args=|non-default args`)

// Diagnose 按规则顺序匹配，第一条命中的规则生效；都不命中时归为“未归类”。
func Diagnose(rules []Rule, source string, phase api.Phase, lines []string) Diagnosed {
	// 在全部日志里匹配，只保存最后 200 行：引擎多进程依次抛错时，根因可能在更前面。
	tail := lines
	if len(tail) > maxLogLines {
		tail = tail[len(tail)-maxLogLines:]
	}
	for i := range rules {
		r := &rules[i]
		if len(r.Sources) > 0 && !slices.Contains(r.Sources, source) {
			continue
		}
		var matched []string
		var groups []string
		for _, l := range lines {
			if echoLine.MatchString(l) {
				continue
			}
			for _, re := range r.res {
				if g := re.FindStringSubmatch(l); g != nil {
					if groups == nil {
						groups = g
					}
					matched = append(matched, l)
					break
				}
			}
		}
		if len(r.res) > 0 && len(matched) == 0 {
			continue
		}
		if len(matched) > 5 {
			matched = matched[len(matched)-5:]
		}
		arg := ""
		if len(groups) > 1 {
			arg = groups[1]
		}
		sub := func(s string) string { return strings.ReplaceAll(s, "$1", arg) }
		d := Diagnosed{Diagnosis: api.Diagnosis{Code: r.Code, Title: r.Title, Advice: sub(r.Advice), Matched: matched, Log: tail, Phase: phase}, NoRetry: r.NoRetry, NewPort: r.NewPort}
		if s := r.Suggestion; s != nil {
			o := api.Suggestion{Label: sub(s.Label), DevicesFactor: s.DevicesFactor}
			for _, a := range s.SetArgs {
				o.SetArgs = append(o.SetArgs, sub(a))
			}
			for _, a := range s.RemoveArgs {
				if a = sub(a); a != "" {
					o.RemoveArgs = append(o.RemoveArgs, a)
				}
			}
			d.Suggestion = o
		}
		return d
	}
	var matched []string
	for _, l := range lines {
		if errorLine.MatchString(l) && !echoLine.MatchString(l) {
			matched = append(matched, l)
		}
	}
	if len(matched) == 0 {
		matched = lines
	}
	if len(matched) > 5 {
		matched = matched[len(matched)-5:]
	}
	return Diagnosed{Diagnosis: api.Diagnosis{Code: "unknown", Title: "未归类的失败", Advice: "下面是最后一段报错日志。请查看完整日志，或把等价命令复制到节点上手动复现。", Matched: matched, Log: tail, Phase: phase}}
}

// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// ParamBatchTokens 是单批 token 数的用途名。
const ParamBatchTokens = "batch_tokens"

// MaxTuning 是一次调优最多试几组。
const MaxTuning = 6

// ReadParam 读出启动参数里某个用途的值，写法和参数表单一致；没写时为空。重复时以最后一个为准。
func ReadParam(ev *api.EngineVersionSpec, args []string, p *api.EngineParam) string {
	c := canon(ev.Aliases)
	found, value := false, ""
	for i, a := range args {
		n := flagName(a)
		if n == "" || c(n) != c(p.Flag) {
			continue
		}
		found, value = true, strings.TrimPrefix(a[len(n):], "=")
		if value == "" && i+1 < len(args) && flagName(args[i+1]) == "" {
			value = args[i+1]
		}
	}
	switch {
	case !found:
		return ""
	case p.Type == api.ParamBool:
		return strconv.FormatBool((value != "false") != p.Inverted)
	case p.Type == api.ParamEnum:
		for _, o := range p.Options {
			if o.Value == value || (o.Value == "" && o.Key == value) {
				return o.Key
			}
		}
	}
	return value
}

// SetParams 把一组用途的值写进启动参数，替换原来的，其余参数不动。引擎没有的用途列在 skipped 里。
func SetParams(ev *api.EngineVersionSpec, args []string, values map[string]string) (out, skipped []string) {
	c := canon(ev.Aliases)
	set := map[string]bool{}
	for _, p := range ev.Params {
		if _, ok := values[p.Key]; ok {
			set[c(p.Flag)] = true
		}
	}
	drop := false
	for _, a := range args {
		if n := flagName(a); n != "" {
			drop = set[c(n)]
		}
		if !drop {
			out = append(out, a)
		}
	}
	add, skipped := ParamArgs(ev, values)
	return append(out, add...), skipped
}

// TuneCandidates 给出要试的几组：现在的配置，加上每次只改一个参数的几组。取值来自引擎版本 params 里的建议值和选项。
func TuneCandidates(ev *api.EngineVersionSpec, args []string) []api.TuningCandidateInput {
	out := []api.TuningCandidateInput{{Title: "现在的配置", Values: map[string]string{}}}
	add := func(p *api.EngineParam, value, text string) {
		if len(out) < MaxTuning {
			out = append(out, api.TuningCandidateInput{Title: fmt.Sprintf("%s %s", p.Title, text), Values: map[string]string{p.Key: value}})
		}
	}
	for _, key := range []string{ParamConcurrency, ParamBatchTokens, ParamMode} {
		i := slices.IndexFunc(ev.Params, func(p api.EngineParam) bool { return p.Key == key })
		if i < 0 {
			continue
		}
		p := &ev.Params[i]
		now := ReadParam(ev, args, p)
		if p.Type == api.ParamEnum {
			for _, o := range p.Options {
				if o.Key != now && o.Key == "throughput" { // 比的是吞吐；别的侧重不会更高
					add(p, o.Key, o.Title)
				}
			}
			continue
		}
		for _, n := range around(now, p.Suggest) {
			add(p, strconv.Itoa(n), strconv.Itoa(n))
		}
	}
	return out
}

// around 从建议值里挑出现在的值两边最近的；没写现在的值时挑最大的两个。
func around(now string, suggest []string) []int {
	var all []int
	for _, s := range suggest {
		if n, err := strconv.Atoi(s); err == nil {
			all = append(all, n)
		}
	}
	slices.Sort(all)
	n, err := strconv.Atoi(now)
	if err != nil {
		return all[max(0, len(all)-2):]
	}
	var low, high []int
	for _, x := range all {
		if x < n {
			low = []int{x}
		} else if x > n && high == nil {
			high = []int{x}
		}
	}
	if high == nil && len(all) > 0 {
		high = []int{n * 2}
	}
	return append(low, high...)
}

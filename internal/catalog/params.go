// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	catalogdata "github.com/yaibest/yaihub/catalog"
	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/yamlx"
)

// 平台认识的参数用途。推荐配置靠它们填值；真实的参数名由引擎版本的 params 给出。
const (
	ParamContext     = "context_length"
	ParamConcurrency = "max_concurrency"
	ParamMode        = "performance_mode"
	ParamOffload     = "offload" // 显存不够时把一部分权重放到内存
)

// OffloadLayer 是 ParamOffload 的一个取值：图片模型的生成部分逐层放到内存。
const OffloadLayer = "layer"

func checkParams(ps []api.EngineParam) error {
	seen := map[string]bool{}
	for _, p := range ps {
		switch {
		case p.Key == "" || p.Title == "":
			return errors.New("每一项都要有 key 和 title")
		case seen[p.Key]:
			return fmt.Errorf("key %q 重复", p.Key)
		case flagName(p.Flag) == "" || strings.ContainsAny(p.Flag, "= \t"):
			return fmt.Errorf("%s 的 flag 应为以 - 开头的参数名", p.Key)
		case !p.Type.Valid():
			return fmt.Errorf("%s 的 type %q 不支持", p.Key, p.Type)
		case (p.Type == api.ParamEnum) != (len(p.Options) > 0):
			return fmt.Errorf("%s：enum 要写 options，其他类型不要写", p.Key)
		case p.Inverted && p.Type != api.ParamBool:
			return fmt.Errorf("%s：inverted 只用于 bool", p.Key)
		case p.Min != nil && p.Max != nil && *p.Min > *p.Max:
			return fmt.Errorf("%s：min 比 max 大", p.Key)
		}
		seen[p.Key] = true
	}
	return nil
}

// ParamArgs 把一组用途和值换成引擎的启动参数，顺序和 params 一致；引擎没有的用途列在 skipped 里。
func ParamArgs(ev *api.EngineVersionSpec, values map[string]string) (args, skipped []string) {
	known := map[string]bool{}
	for _, p := range ev.Params {
		known[p.Key] = true
		v, ok := values[p.Key]
		if !ok || v == "" {
			continue
		}
		switch p.Type {
		case api.ParamBool:
			if (v == "true") != p.Inverted {
				args = append(args, p.Flag)
			}
		case api.ParamEnum:
			i := slices.IndexFunc(p.Options, func(o api.EngineParamOption) bool { return o.Key == v })
			if i < 0 {
				skipped = append(skipped, p.Key)
				continue
			}
			args = append(args, p.Flag+"="+cmp.Or(p.Options[i].Value, p.Options[i].Key))
		default:
			args = append(args, p.Flag+"="+v)
		}
	}
	for _, k := range SortedKeys(values) {
		if !known[k] {
			skipped = append(skipped, k)
		}
	}
	return args, skipped
}

// Presets 加载内置的预设。
func Presets() ([]api.Preset, error) {
	files, err := fs.Glob(catalogdata.FS, "presets/*.yaml")
	if err != nil {
		return nil, err
	}
	var out []api.Preset
	for _, f := range files {
		b, err := catalogdata.FS.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var in struct {
			Kind    string       `json:"kind"`
			Presets []api.Preset `json:"presets"`
		}
		if _, err := yamlx.Decode(b, &in); err != nil {
			return nil, fmt.Errorf("%s：%w", f, err)
		}
		for _, p := range in.Presets {
			if p.Name == "" || p.Title == "" || p.Concurrency <= 0 || p.Values[ParamContext] == "" {
				return nil, fmt.Errorf("%s：预设 %q 缺少名字、concurrency 或 %s", f, p.Name, ParamContext)
			}
			out = append(out, p)
		}
	}
	return out, nil
}

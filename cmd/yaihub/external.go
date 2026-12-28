// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strconv"
	"strings"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
)

// 外部来源：别人的模型服务。服务用了它，请求会发到公司外面。

const targetUsage = "部署、部署:适配器或 external/外部来源:模型"

// targetText 是命令里写目标的格式：部署、部署:适配器，或者 external/外部来源:模型。
func targetText(t api.ServiceTarget) string {
	if t.External == "" {
		return strings.TrimSuffix(t.Deployment+":"+t.Adapter, ":")
	}
	out := wire.ExternalTarget(t.External) + ":" + t.Model
	if t.OnOverload {
		out += "（忙时也用）"
	}
	return out
}

// parseTarget 读命令里写的目标。模型名里可以有冒号。
func parseTarget(s string) api.ServiceTarget {
	name, rest, _ := strings.Cut(s, ":")
	if x, ok := wire.External(name); ok {
		return api.ServiceTarget{External: x, Model: rest}
	}
	return api.ServiceTarget{Deployment: name, Adapter: rest}
}

// overloadFlag 是忙时要不要发给外部来源。没写时，已有的目标保持原样。
type overloadFlag struct{ on *bool }

func (o *overloadFlag) register(f *flag.FlagSet) {
	o.on = nil
	f.BoolFunc("on-overload", "自己的部署只是忙不过来时，也发给这里写的外部来源；关掉写 --on-overload=false", func(s string) error {
		v, err := strconv.ParseBool(s)
		o.on = &v
		return err
	})
}

func (o *overloadFlag) apply(t *api.ServiceTarget, old []api.ServiceTarget) {
	if t.External == "" {
		return
	}
	if o.on != nil {
		t.OnOverload = *o.on
		return
	}
	t.OnOverload = slices.ContainsFunc(old, func(x api.ServiceTarget) bool {
		return x.External == t.External && x.Model == t.Model && x.OnOverload
	})
}

// spareTargets 把备用目标写成和分流一样的类型。
func spareTargets(fs []api.ServiceFallback) (out []api.ServiceTarget) {
	for _, f := range fs {
		out = append(out, api.ServiceTarget{Deployment: f.Deployment, Adapter: f.Adapter, External: f.External, Model: f.Model, OnOverload: f.OnOverload})
	}
	return out
}

func fallbackText(fs []api.ServiceFallback) string {
	var out []string
	for _, t := range spareTargets(fs) {
		out = append(out, targetText(t))
	}
	return strings.Join(out, " ")
}

// externalFlags 是修改外部来源的选项。只改写了的那些。
type externalFlags struct {
	edits []func(*api.ExternalProviderSpec)
}

func (x *externalFlags) register(f *flag.FlagSet) {
	x.edits = nil
	text := func(name, usage string, set func(sp *api.ExternalProviderSpec, v string)) {
		f.Func(name, usage, func(v string) error {
			x.edits = append(x.edits, func(sp *api.ExternalProviderSpec) { set(sp, v) })
			return nil
		})
	}
	text("url", "接口地址，https 开头", func(sp *api.ExternalProviderSpec, v string) { sp.BaseUrl = v })
	text("secret", "放密钥的凭据，先用 secret set 建好", func(sp *api.ExternalProviderSpec, v string) { sp.Secret = v })
	text("format", "接口格式：openai（默认）或 anthropic", func(sp *api.ExternalProviderSpec, v string) { sp.Format = api.ExternalFormat(v) })
	text("models", "能用哪些模型，逗号分隔", func(sp *api.ExternalProviderSpec, v string) { sp.Models = list(v) })
	f.Func("limit", "一个月最多用多少，例如 tokens=1000000,requests=500,cost=200；none 表示不限", func(v string) error {
		var q quotaFlag
		if v != "none" {
			v = "month:" + v
		}
		if err := q.Set(v); err != nil {
			return err
		}
		if q.Images > 0 {
			return errors.New("外部来源没有图片张数的上限")
		}
		x.edits = append(x.edits, func(sp *api.ExternalProviderSpec) {
			sp.MonthlyLimit = api.ExternalLimit{Tokens: q.Tokens, Requests: q.Requests, Cost: q.Cost}
		})
		return nil
	})
}

var externalStates = map[api.ExternalState]string{api.ExternalAvailable: "没发现问题", api.ExternalExhausted: "这个月用完了", api.ExternalFailing: "最近一次请求失败了"}

func findExternal(ctx context.Context, s *session, name string) (*api.ExternalProvider, error) {
	var vs []api.ExternalProvider
	if err := s.call(ctx, "GET", "/external-providers", nil, &vs); err != nil {
		return nil, err
	}
	for i := range vs {
		if vs[i].Name == name {
			return &vs[i], nil
		}
	}
	return nil, nil
}

func saveExternal(ctx context.Context, s *session, name string, create bool, edit func(*api.ExternalProviderSpec)) error {
	old, err := findExternal(ctx, s, name)
	if err != nil {
		return err
	}
	in, method, path := api.ExternalProviderInput{Name: name, Spec: api.ExternalProviderSpec{Format: api.ExternalOpenAI}}, "POST", "/external-providers"
	switch {
	case old != nil:
		in.Version, in.Spec, method, path = old.Version, old.Spec, "PUT", path+"/"+esc(name)
	case !create:
		return fmt.Errorf("外部来源 %s 不存在", name)
	}
	edit(&in.Spec)
	var v api.ExternalProvider
	if err := s.call(ctx, method, path, in, &v); err != nil {
		return err
	}
	if len(v.Spec.Projects) == 0 {
		fmt.Printf("还没有放行任何项目，请求不会发出去。放行：yaihub external allow %s 项目\n", name)
	} else {
		fmt.Println("放行的项目：" + strings.Join(v.Spec.Projects, "、"))
	}
	return nil
}

func init() {
	register(command{"external ls", "", "列出外部来源：别人的模型服务，服务用了它，请求会发到公司外面", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var vs []api.ExternalProvider
		if err := s.call(ctx, "GET", "/external-providers", nil, &vs); err != nil {
			return err
		}
		table("名称\t地址\t模型\t放行的项目\t用着它的服务\t状态\t这个月已用 / 上限", func(add func(...any)) {
			for _, v := range vs {
				l := v.Spec.MonthlyLimit
				q, used := api.Quota{Period: api.QuotaMonth, Tokens: l.Tokens, Requests: l.Requests, Cost: l.Cost}, &v.Used
				if l == (api.ExternalLimit{}) {
					used = nil
				}
				add(v.Name, v.Spec.BaseUrl, strings.Join(v.Spec.Models, ","), strings.Join(v.Spec.Projects, ","), strings.Join(v.Services, ","), externalStates[v.State], quotaCell(q, used))
			}
		})
		return nil
	})})
	var x externalFlags
	register(command{"external set", "名称 [--url 地址] [--secret 凭据] [--models 模型,模型] [--format openai] [--limit 上限]", "新建或修改外部来源；没写的选项保持不变。单价用控制台或 YAML 写", remote(1, 1, x.register, func(ctx context.Context, s *session, p []string) error {
		return saveExternal(ctx, s, p[0], true, func(sp *api.ExternalProviderSpec) {
			for _, f := range x.edits {
				f(sp)
			}
		})
	})})
	register(command{"external allow", "名称 项目 [项目…]", "放行项目：这些项目的服务和密钥，可以把请求发给这个外部来源", remote(2, -1, nil, func(ctx context.Context, s *session, p []string) error {
		return saveExternal(ctx, s, p[0], false, func(sp *api.ExternalProviderSpec) { sp.Projects = append(sp.Projects, p[1:]...) })
	})})
	register(command{"external deny", "名称 项目 [项目…]", "收回放行，马上生效", remote(2, -1, nil, func(ctx context.Context, s *session, p []string) error {
		return saveExternal(ctx, s, p[0], false, func(sp *api.ExternalProviderSpec) {
			sp.Projects = slices.DeleteFunc(sp.Projects, func(v string) bool { return slices.Contains(p[1:], v) })
		})
	})})
	register(command{"external rm", "名称", "删除没有服务在用的外部来源", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "DELETE", "/external-providers/"+esc(p[0]), nil, nil)
	})})
}

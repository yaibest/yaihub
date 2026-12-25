// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// deploymentYAML 把部署配置写成 yaihub apply 能用的 YAML。
func deploymentYAML(in *api.DeploymentInput) ([]byte, error) {
	b, err := json.Marshal(struct {
		Kind     string `json:"kind"`
		Name     string `json:"name"`
		Project  string `json:"project,omitempty"`
		Replicas *int   `json:"replicas,omitempty"`
		api.DeploymentSpec
	}{"Deployment", in.Name, in.Project, in.Replicas, in.Spec})
	if err != nil {
		return nil, err
	}
	var n yaml.Node // JSON 也是合法的 YAML；去掉花括号和引号的样式，字段顺序不变
	if err := yaml.Unmarshal(b, &n); err != nil {
		return nil, err
	}
	var plain func(*yaml.Node)
	plain = func(n *yaml.Node) {
		if n.Kind != yaml.ScalarNode || n.Tag == "!!str" {
			n.Style = 0
		}
		for _, c := range n.Content {
			plain(c)
		}
	}
	plain(&n)
	return yaml.Marshal(&n)
}

func init() {
	var source, owner, typ, preset, tier, engine string
	var page, replicas int
	var confirmShared bool
	from := func(f *flag.FlagSet) { f.StringVar(&source, "source", "modelscope", "modelscope 或 huggingface") }

	register(command{"hub search", "[词] [--source modelscope] [--type chat] [--owner 组织]", "搜索模型仓库，标明现在放不放得下", remote(0, 1, func(f *flag.FlagSet) {
		from(f)
		f.StringVar(&typ, "type", "", "chat、embedding、rerank、asr 或 tts")
		f.StringVar(&owner, "owner", "", "只看这个组织的")
		f.IntVar(&page, "page", 1, "第几页")
	}, func(ctx context.Context, s *session, p []string) error {
		q := url.Values{"source": {source}, "page": {fmt.Sprint(page)}}
		for k, v := range map[string]string{"q": strings.Join(p, ""), "type": typ, "owner": owner} {
			if v != "" {
				q.Set(k, v)
			}
		}
		var out api.HubPage
		if err := s.call(ctx, "GET", "/hub/models?"+q.Encode(), nil, &out); err != nil {
			return err
		}
		table("模型\t类型\t大小\t下载\t放得下吗", func(add func(...any)) {
			for _, m := range out.Items {
				size := ""
				if m.SizeBytes > 0 {
					size = gib(m.SizeBytes)
				}
				add(m.Id, m.Type, size, m.Downloads, m.Fit.Text)
			}
		})
		if out.More {
			fmt.Fprintf(os.Stderr, "还有更多，加上 --page %d 看下一页\n", page+1)
		}
		return nil
	})})

	register(command{"deploy recommend", "模型 [--source modelscope] [--preset general] [--tier balanced]", "按现有机器给出几档配置；加 --tier 输出那一档的 YAML", remote(1, 1, func(f *flag.FlagSet) {
		from(f)
		f.StringVar(&preset, "preset", "general", "用途：general、low-latency、throughput、long-context 或 small-memory")
		f.StringVar(&engine, "engine", "", "引擎；默认由平台选")
		f.StringVar(&tier, "tier", "", "lean、balanced 或 performance")
	}, func(ctx context.Context, s *session, p []string) error {
		var out api.Recommendation
		if err := s.call(ctx, "POST", "/deployments/recommend", api.RecommendInput{Model: api.ModelRef{Source: api.ModelSource(source), Id: p[0]}, Preset: preset, Engine: engine}, &out); err != nil {
			return err
		}
		for _, n := range append(append([]string{}, out.Model.Warnings...), out.Notes...) {
			fmt.Fprintln(os.Stderr, "提示："+n)
		}
		if out.Problem != "" {
			for _, m := range out.Alternatives {
				fmt.Fprintf(os.Stderr, "放得下的同系列模型：%s（%s）\n", m.Id, gib(m.SizeBytes))
			}
			return fmt.Errorf("%s", out.Problem)
		}
		if tier != "" {
			for _, o := range out.Options {
				if string(o.Tier) == tier {
					b, err := deploymentYAML(&o.Input)
					if err == nil {
						_, err = os.Stdout.Write(b)
					}
					return err
				}
			}
			return fmt.Errorf("没有 %s 这一档", tier)
		}
		table("档位\t说明\t节点\t加速卡\t每卡显存\t上下文\t估算并发\t原因", func(add func(...any)) {
			for _, o := range out.Options {
				n, length := "", ""
				if o.Concurrency > 0 {
					n = fmt.Sprintf("%.1f", o.Concurrency)
				}
				if o.ContextLength > 0 {
					length = fmt.Sprint(o.ContextLength)
				}
				add(o.Tier, o.Title, o.Placement.Node, strings.Trim(fmt.Sprint(o.Placement.Devices), "[]"), gib(o.MemoryBytes), length, n, strings.Join(o.Reasons, "；"))
			}
		})
		pick := string(api.TierBalanced)
		if !slices.ContainsFunc(out.Options, func(o api.RecommendOption) bool { return o.Tier == api.TierBalanced }) {
			pick = string(out.Options[0].Tier)
		}
		fmt.Fprintf(os.Stderr, "以上是估算，未经压测。直接部署：yaihub deploy recommend %s --source %s --preset %s --tier %s | yaihub apply -f - --yes\n", p[0], source, preset, pick)
		return nil
	})})

	register(command{"deploy copy", "旧名 新名 [--replicas 副本数]", "复制一个部署的配置", remote(2, 2, func(f *flag.FlagSet) {
		f.IntVar(&replicas, "replicas", 1, "新部署的副本数")
		f.BoolVar(&confirmShared, "confirm-shared", false, "引擎不能限制显存时，仍然共享一张卡")
	}, func(ctx context.Context, s *session, p []string) error {
		var d api.Deployment
		if err := s.call(ctx, "GET", "/deployments/"+esc(p[0]), nil, &d); err != nil {
			return err
		}
		return s.call(ctx, "POST", "/deployments", api.DeploymentInput{Name: p[1], Project: d.Project, Replicas: &replicas, Priority: &d.Priority, Spec: d.Spec, ConfirmShared: confirmShared}, nil)
	})})
}

// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"go.yaml.in/yaml/v4"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// deploymentYAML 把部署配置写成 yaihub apply 能用的 YAML。
func deploymentYAML(in *api.DeploymentInput) ([]byte, error) {
	b, err := json.Marshal(struct {
		Kind      string         `json:"kind"`
		Name      string         `json:"name"`
		Project   string         `json:"project,omitempty"`
		Replicas  *int           `json:"replicas,omitempty"`
		Autoscale *api.Autoscale `json:"autoscale,omitempty"`
		api.DeploymentSpec
	}{"Deployment", in.Name, in.Project, in.Replicas, in.Autoscale, in.Spec})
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

const tierHelp = "lean、balanced、performance，或 official（卡和官方写的一样时才有）"

// pickTier 选一档：没指定时先选官方，再选均衡。
func pickTier(r *api.Recommendation, tier string) (*api.RecommendOption, error) {
	want := []string{tier}
	if tier == "" {
		want = []string{string(api.TierOfficial), string(api.TierBalanced), string(api.TierPerformance), string(api.TierLean)}
	}
	for _, t := range want {
		if i := slices.IndexFunc(r.Options, func(o api.RecommendOption) bool { return string(o.Tier) == t }); i >= 0 {
			return &r.Options[i], nil
		}
	}
	if tier == "" {
		return nil, errors.New("没有可推荐的配置")
	}
	return nil, fmt.Errorf("没有 %s 这一档", tier)
}

// placed 写出放在哪些机器、哪些卡上。
func placed(o *api.RecommendOption) (at, cards string) {
	numbers := func(v []int) string { return strings.Trim(fmt.Sprint(v), "[]") }
	if len(o.Placement.Members) < 2 {
		return o.Placement.Node, numbers(o.Placement.Devices)
	}
	var ns, cs []string
	for _, m := range o.Placement.Members {
		ns, cs = append(ns, m.Node), append(cs, numbers(m.Devices))
	}
	return strings.Join(ns, "、"), strings.Join(cs, " | ")
}

// printLaunch 写明启动方式从哪里来、用哪个镜像。写到标准错误，不混进输出的 YAML。
func printLaunch(r *api.Recommendation) {
	l := r.Launch
	switch l.Kind {
	case "":
		return
	case api.LaunchNone:
		fmt.Fprintln(os.Stderr, l.Title)
	default:
		line := "启动方式来自"
		if l.Kind == api.LaunchOfficial {
			line += " " // 后面是英文
		}
		line += l.Title
		if l.Updated != "" {
			line += "，" + l.Updated + " 更新"
		}
		if l.Url != "" {
			line += "：" + l.Url
		}
		fmt.Fprintln(os.Stderr, line)
	}
	if l.Problem != "" {
		fmt.Fprintln(os.Stderr, "提示："+l.Problem)
	}
	if r.Image.Text != "" && r.Image.State != api.ImageOK {
		fmt.Fprintln(os.Stderr, "提示："+r.Image.Text)
	}
}

var changeText = map[api.LaunchChangeKind]string{api.ChangeRecomputed: "重新算", api.ChangeRemoved: "去掉", api.ChangeAdded: "加上"}

// printChanges 列出和命令不同的地方；照抄的只说有几项。
func printChanges(cs []api.LaunchChange) {
	kept := 0
	w := tabwriter.NewWriter(os.Stderr, 0, 4, 2, ' ', 0)
	for _, c := range cs {
		if c.Kind == api.ChangeKept {
			kept++
			continue
		}
		value := cmp.Or(c.From, "—")
		if c.Kind != api.ChangeRemoved {
			value += " → " + cmp.Or(c.To, "打开")
		}
		_, _ = fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", changeText[c.Kind], c.Name, value, c.Reason)
	}
	if len(cs) > 0 {
		fmt.Fprintf(os.Stderr, "照抄 %d 项，不同的 %d 项：\n", kept, len(cs)-kept)
	}
	_ = w.Flush()
}

// commandLine 把终端拆好的参数还原成一行命令。只有一个参数时，它本身就是整条命令。
func commandLine(words []string) string {
	if len(words) == 1 {
		return words[0]
	}
	out := make([]string, len(words))
	for i, w := range words {
		if w == "" || strings.ContainsFunc(w, func(r rune) bool { return r <= ' ' || strings.ContainsRune("'\"\\$`;&|<>()*?#~!{}[]", r) }) {
			w = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
		out[i] = w
	}
	return strings.Join(out, " ")
}

func init() {
	var source, owner, typ, preset, tier, engine, project string
	var page, replicas, devices, nodes int
	var file, name, service string
	var confirmShared, trust, yes, noService bool
	from := func(f *flag.FlagSet) { f.StringVar(&source, "source", "modelscope", "modelscope 或 huggingface") }

	counts := func(f *flag.FlagSet) {
		f.IntVar(&replicas, "replicas", 0, "副本数，默认 1")
		f.IntVar(&devices, "devices", 0, "每个副本几张卡；默认由平台定")
		f.IntVar(&nodes, "nodes", 0, "每个副本分到几台机器；默认一台放不下才分")
	}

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

	register(command{"deploy recommend", "模型 [--source modelscope] [--preset general] [--project 项目] [--devices 卡数] [--nodes 机器数] [--tier balanced]", "按现有机器给出几档配置；加 --tier 输出那一档的 YAML", remote(1, 1, func(f *flag.FlagSet) {
		from(f)
		f.StringVar(&preset, "preset", "general", "预设的名字，见 yaihub preset ls")
		f.StringVar(&project, "project", "", "部署到哪个项目；项目里存的预设要写上它才能用")
		f.StringVar(&engine, "engine", "", "引擎；默认由平台选")
		f.StringVar(&tier, "tier", "", tierHelp)
		counts(f)
	}, func(ctx context.Context, s *session, p []string) error {
		var out api.Recommendation
		if err := s.call(ctx, "POST", "/deployments/recommend", api.RecommendInput{Model: api.ModelRef{Source: api.ModelSource(source), Id: p[0]}, Preset: preset, Engine: engine, Project: project, Replicas: replicas, Devices: devices, Nodes: nodes}, &out); err != nil {
			return err
		}
		printLaunch(&out)
		for _, n := range append(append([]string{}, out.Model.Warnings...), out.Notes...) {
			fmt.Fprintln(os.Stderr, "提示："+n)
		}
		if out.Problem != "" {
			for _, m := range out.Siblings {
				if m.Fit.State == api.FitCard || m.Fit.State == api.FitCards {
					fmt.Fprintf(os.Stderr, "同一个模型，放得下的精度：%s（%s，%s）\n", m.Id, m.Precision, m.Fit.Text)
				}
			}
			for _, m := range out.Alternatives {
				fmt.Fprintf(os.Stderr, "放得下的同系列模型：%s（%s）\n", m.Id, gib(m.SizeBytes))
			}
			return fmt.Errorf("%s", out.Problem)
		}
		if tier != "" {
			o, err := pickTier(&out, tier)
			if err != nil {
				return err
			}
			b, err := deploymentYAML(&o.Input)
			if err == nil {
				_, err = os.Stdout.Write(b)
			}
			return err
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
				at, cards := placed(&o)
				add(o.Tier, o.Title, at, cards, gib(o.MemoryBytes), length, n, strings.Join(o.Reasons, "；"))
			}
		})
		best, err := pickTier(&out, "")
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "以上是估算，未经压测。直接部署：yaihub deploy recommend %s --source %s --preset %s --tier %s | yaihub apply -f - --yes\n", p[0], source, preset, best.Tier)
		return nil
	})})

	register(command{"deploy run", "[--source modelscope] [--devices 卡数] [--nodes 机器数] [--replicas 副本数] [--trust] [--yes] -- 启动命令", "按现有机器安排一条启动命令，确认后直接部署，例如 yaihub deploy run -- vllm serve Qwen/Qwen3-8B", remote(1, -1, func(f *flag.FlagSet) {
		f.StringVar(&source, "source", "", "从 modelscope 或 huggingface 下载；默认按命令里的")
		f.StringVar(&preset, "preset", "general", "预设的名字，见 yaihub preset ls")
		f.StringVar(&project, "project", "", "部署到哪个项目")
		f.StringVar(&name, "name", "", "部署名；默认用命令里的对外模型名或仓库名")
		f.StringVar(&service, "service", "", "服务名；默认用命令里的对外模型名或部署名")
		f.BoolVar(&noService, "no-service", false, "不创建服务")
		f.StringVar(&tier, "tier", "", tierHelp)
		f.BoolVar(&trust, "trust", false, "信任模型仓库，允许运行里面的代码")
		f.BoolVar(&yes, "yes", false, "不再询问；要运行仓库里的代码时还要加 --trust")
		counts(f)
	}, func(ctx context.Context, s *session, p []string) error {
		var out api.Recommendation
		in := api.RecommendInput{Command: commandLine(p), Preset: preset, Project: project, Name: name, Replicas: replicas, Devices: devices, Nodes: nodes}
		in.Model.Source = api.ModelSource(source)
		if err := s.call(ctx, "POST", "/deployments/recommend", in, &out); err != nil {
			return err
		}
		printLaunch(&out)
		for _, n := range append(append([]string{}, out.Model.Warnings...), out.Notes...) {
			fmt.Fprintln(os.Stderr, "提示："+n)
		}
		if out.Problem != "" {
			return errors.New(out.Problem)
		}
		o, err := pickTier(&out, tier)
		if err != nil {
			return err
		}
		printChanges(o.Changes)
		at, cards := placed(o)
		fmt.Fprintf(os.Stderr, "%s：%s，卡 %s，每卡 %s。%s\n", o.Title, at, cards, gib(o.MemoryBytes), strings.Join(o.Reasons, "；"))
		dep := o.Input
		if len(out.Trust) > 0 && !trust {
			for _, t := range out.Trust {
				fmt.Fprintln(os.Stderr, "需要信任："+t)
			}
			if yes {
				return errors.New("要运行模型仓库里的代码，确认信任后加上 --trust")
			}
			if trust = confirm(false, "信任这个仓库，允许运行里面的代码？") == nil; !trust {
				return errors.New("没有部署。确认信任后可以加上 --trust")
			}
		}
		dep.Spec.TrustRemoteCode = trust && (out.RemoteCode || out.Model.RemoteCode)
		for _, c := range out.Confirm {
			fmt.Fprintln(os.Stderr, "请确认："+c)
		}
		if err := confirm(yes, "部署 "+dep.Name+"？"); err != nil {
			return err
		}
		err = s.call(ctx, "POST", "/deployments", dep, nil)
		if e := (*apiErr)(nil); errors.As(err, &e) && e.body.Code == "confirm_required" && !yes {
			if confirm(false, e.body.Message) != nil {
				return err
			}
			dep.ConfirmShared = true
			err = s.call(ctx, "POST", "/deployments", dep, nil)
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "已创建部署 %s。看进度：yaihub deploy get %s\n", dep.Name, dep.Name)
		if noService {
			return nil
		}
		served := cmp.Or(service, out.Service, dep.Name)
		if err := s.call(ctx, "POST", "/services", api.ServiceInput{Name: served, Project: dep.Project, Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: dep.Name, Weight: 100}}}}, nil); err != nil {
			return fmt.Errorf("部署已创建，但服务 %s 没有创建：%w", served, err)
		}
		fmt.Fprintf(os.Stderr, "已创建服务 %s，调用方在 model 字段里填这个名字\n", served)
		return nil
	})})

	register(command{"deploy import", "[-f 文件]", "把 vllm serve、docker run 这类命令换成部署的 YAML；命令从文件或标准输入读", remote(0, 0, func(f *flag.FlagSet) {
		f.StringVar(&file, "f", "-", "写着命令的文件；- 表示标准输入")
	}, func(ctx context.Context, s *session, _ []string) error {
		b, err := readInput(file)
		if err != nil {
			return err
		}
		var out api.ImportedCommand
		if err := s.call(ctx, "POST", "/deployments/import-command", api.CommandInput{Command: string(b)}, &out); err != nil {
			return err
		}
		for _, n := range out.Notes {
			fmt.Fprintln(os.Stderr, "请确认："+n)
		}
		y, err := deploymentYAML(&out.Input)
		if err == nil {
			_, err = os.Stdout.Write(y)
		}
		return err
	})})

	register(command{"preset ls", "", "列出预设：内置的，和自己项目里存的。用 yaihub apply 提交 kind: Preset 来新建或修改", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var ps []api.Preset
		if err := s.call(ctx, "GET", "/presets", nil, &ps); err != nil {
			return err
		}
		table("名称\t项目\t标题\t目标并发\t配置", func(add func(...any)) {
			for _, p := range ps {
				var vs []string
				for k, v := range p.Values {
					vs = append(vs, k+"="+v)
				}
				slices.Sort(vs)
				add(p.Name, cmp.Or(p.Project, "内置"), p.Title, p.Concurrency, strings.Join(vs, " "))
			}
		})
		return nil
	})})
	register(command{"preset rm", "名称", "删除预设，不影响已有的部署", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "DELETE", "/presets/"+esc(p[0]), nil, nil)
	})})

	register(command{"deploy copy", "旧名 新名 [--replicas 副本数]", "复制一个部署的配置", remote(2, 2, func(f *flag.FlagSet) {
		f.IntVar(&replicas, "replicas", 1, "新部署的副本数")
		f.BoolVar(&confirmShared, "confirm-shared", false, "引擎不能限制显存时，仍然共享一张卡")
	}, func(ctx context.Context, s *session, p []string) error {
		var d api.Deployment
		if err := s.call(ctx, "GET", "/deployments/"+esc(p[0]), nil, &d); err != nil {
			return err
		}
		return s.call(ctx, "POST", "/deployments", api.DeploymentInput{Name: p[1], Project: d.Project, Replicas: &replicas, Priority: &d.Priority, MaxInflight: &d.MaxInflight, Spec: d.Spec, ConfirmShared: confirmShared}, nil)
	})})
}

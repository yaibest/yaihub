// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

var benchStates = map[api.BenchmarkState]string{api.BenchPending: "等待", api.BenchPreparing: "准备中", api.BenchRunning: "进行中", api.BenchSucceeded: "完成", api.BenchFailed: "失败", api.BenchCancelled: "已取消"}

// benchFlags 是发起压测的选项。
type benchFlags struct {
	service, replica, mode, levels, slo, baseline, language, voice, tokenizer string
	input, output, prefix, seconds, warmup, most, hours                       int
	shape, yes, detach                                                        bool
}

func (x *benchFlags) register(f *flag.FlagSet) {
	f.StringVar(&x.service, "service", "", "压整个服务，而不是部署的一个副本")
	f.StringVar(&x.replica, "replica", "", "指定副本，默认自动选")
	f.StringVar(&x.mode, "mode", "auto", "auto 自动找上限，concurrency 固定并发，rate 固定请求率")
	f.StringVar(&x.levels, "levels", "", "固定并发或请求率的各档，逗号分隔")
	f.IntVar(&x.most, "max-concurrency", 0, "自动找上限时的最大并发，默认 512")
	f.IntVar(&x.input, "input", 0, "合成负载的输入 token 数，默认 1024")
	f.IntVar(&x.output, "output", 0, "合成负载的输出 token 数，默认 256")
	f.IntVar(&x.prefix, "shared-prefix", 0, "所有请求相同的前缀 token 数，用来测前缀缓存")
	f.BoolVar(&x.shape, "shape", false, "按线上流量的长度分布，而不是合成长度")
	f.IntVar(&x.hours, "hours", 0, "取最近多少小时的线上流量，默认 24")
	f.IntVar(&x.seconds, "seconds", 0, "每档时长，默认 60")
	f.IntVar(&x.warmup, "warmup", 30, "预热秒数")
	f.StringVar(&x.slo, "slo", "", "目标，例如 ttft=800,tpot=60；默认按模型类型")
	f.StringVar(&x.tokenizer, "tokenizer", "", "tokenizer 所在的 Hugging Face 仓库，默认用模型自己的")
	f.StringVar(&x.language, "language", "", "语音合成的文本语言：zh 或 en")
	f.StringVar(&x.voice, "voice", "", "语音合成用的音色")
	f.StringVar(&x.baseline, "baseline", "", "回归压测：照这次压测的设置再跑一遍并对比")
	f.BoolVar(&x.yes, "yes", false, "不再询问")
	f.BoolVar(&x.detach, "detach", false, "提交后立即返回，不等结果")
}

func (x *benchFlags) request(pos []string) (api.BenchmarkInput, error) {
	in := api.BenchmarkInput{Service: x.service, Replica: x.replica, Mode: api.BenchmarkMode(x.mode), Baseline: x.baseline, Confirm: x.yes}
	if len(pos) == 1 {
		in.Deployment = pos[0]
	}
	if x.baseline != "" {
		return in, nil
	}
	if (in.Deployment == "") == (in.Service == "") {
		return in, errUsage
	}
	for _, v := range list(x.levels) {
		n, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return in, fmt.Errorf("--levels 里的 %q 不是数字", v)
		}
		in.Levels = append(in.Levels, n)
	}
	var err error
	if in.Slo, err = parseSLO(x.slo); err != nil {
		return in, err
	}
	in.LevelSeconds, in.WarmupSeconds, in.MaxConcurrency = x.seconds, &x.warmup, x.most
	in.Load = api.BenchmarkLoad{InputTokens: x.input, OutputTokens: x.output, SharedPrefixTokens: x.prefix}
	if x.shape {
		in.Load = api.BenchmarkLoad{Kind: api.LoadShape, Hours: x.hours}
	}
	if x.tokenizer != "" {
		in.Tokenizer = api.ModelRef{Source: api.SourceHuggingFace, Id: x.tokenizer}
	}
	in.Language, in.Voice = api.BenchmarkInputLanguage(x.language), x.voice
	return in, nil
}

func parseSLO(s string) (out []api.SloTarget, err error) {
	for _, v := range list(s) {
		k, n, _ := strings.Cut(v, "=")
		limit, err := strconv.ParseFloat(n, 64)
		if err != nil {
			return nil, fmt.Errorf("--slo 要写成 指标=数值，例如 ttft=800，得到 %q", v)
		}
		out = append(out, api.SloTarget{Metric: api.SloMetric(k), Max: limit})
	}
	return out, nil
}

func (x *benchFlags) run(ctx context.Context, s *session, pos []string) error {
	in, err := x.request(pos)
	if err != nil {
		return err
	}
	var b api.Benchmark
	err = s.call(ctx, "POST", "/benchmarks", in, &b)
	if e := (*apiErr)(nil); errors.As(err, &e) && e.body.Code == "confirm_required" {
		if err := confirm(false, e.body.Message); err != nil {
			return err
		}
		in.Confirm = true
		err = s.call(ctx, "POST", "/benchmarks", in, &b)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "压测 %s 已开始。取消：yaihub bench cancel %s\n", b.Id, b.Id)
	if x.detach {
		fmt.Println(b.Id)
		return nil
	}
	last := ""
	for b.FinishedAt.IsZero() {
		if b.Message != last {
			last = b.Message
			fmt.Fprintln(os.Stderr, last)
		}
		select {
		case <-ctx.Done(): // 只是不再等，压测继续
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		id := b.Id
		b = api.Benchmark{}
		if err := s.call(ctx, "GET", "/benchmarks/"+esc(id), nil, &b); err != nil {
			return err
		}
	}
	printBenchmark(&b)
	if b.State != api.BenchSucceeded {
		return errors.New(b.Message)
	}
	return nil
}

func printBenchmark(b *api.Benchmark) {
	target := "部署 " + b.Deployment + " " + b.ReplicaTitle
	if b.Service != "" {
		target = "服务 " + b.Service
	}
	fmt.Printf("%s：%s，%s，负载 %s，工具 %s\n%s\n\n", target, benchStates[b.State], b.CreatedAt.Local().Format("2006-01-02 15:04"), b.Shape, b.Tool, b.Message)
	load := "并发"
	if b.Mode == api.BenchRate {
		load = "请求率"
	}
	speech := b.Type == "asr" || b.Type == "tts"
	head := load + "\t请求/秒\t输出 token/秒\t首 token P50/P95\ttoken 间隔 P95\t满足 SLO\t峰值 KV\t平均利用率\t"
	if speech {
		head = load + "\t请求/秒\t首段 P50/P95\t延迟 P95\t实时率 P95\t满足 SLO\t平均利用率\t"
	}
	table(head, func(add func(...any)) {
		for i, l := range b.Levels {
			mark := map[api.BenchmarkLevelPhase]string{api.LevelVerify: "复测"}[l.Phase]
			if b.SafeLevel != nil && *b.SafeLevel == i {
				mark = strings.TrimSpace("← 安全容量 " + mark)
			}
			if l.Errors > 0 {
				mark = strings.TrimSpace(fmt.Sprintf("%s 出错 %d", mark, l.Errors))
			}
			first := fmt.Sprintf("%.0f / %.0f ms", l.Ttft.P50, l.Ttft.P95)
			slo, util := fmt.Sprintf("%.1f%%", l.SloShare*100), fmt.Sprintf("%.0f%%", l.DeviceUtilization)
			if speech {
				add(l.Load, fmt.Sprintf("%.2f", l.RequestRate), first, fmt.Sprintf("%.0f ms", l.Latency.P95), fmt.Sprintf("%.3f", l.Rtf.P95), slo, util, mark)
				continue
			}
			add(l.Load, fmt.Sprintf("%.2f", l.RequestRate), fmt.Sprintf("%.0f", l.OutputTokenRate), first, fmt.Sprintf("%.1f ms", l.Tpot.P95), slo, fmt.Sprintf("%.0f%%", l.PeakKvUsage), util, mark)
		}
	})
	if b.Bottleneck.Title != "" {
		fmt.Printf("\n瓶颈：%s。%s\n", b.Bottleneck.Title, b.Bottleneck.Suggestion)
	}
	for _, w := range b.Warnings {
		fmt.Println("注意：" + w)
	}
	if len(b.Comparison) > 0 {
		fmt.Println()
		table("和上次对比\t上次\t这次\t变化\t", func(add func(...any)) {
			for _, c := range b.Comparison {
				mark := ""
				if c.Worse {
					mark = "变差"
				}
				add(strings.TrimSpace(c.Title+" "+c.Unit), fmt.Sprintf("%.4g", c.Before), fmt.Sprintf("%.4g", c.After), fmt.Sprintf("%+.1f%%", c.Change), mark)
			}
		})
	}
}

func printCapacity(c *api.DeploymentCapacity) {
	unit := "token/秒"
	if c.Unit == api.UnitRequests {
		unit = "次/秒"
	}
	if c.Headroom != nil {
		fmt.Printf("余量 %.0f%%\n", *c.Headroom)
	}
	fmt.Printf("当前负载 %.1f %s，24 小时峰值 %.1f %s\n", c.Load, unit, c.PeakLoad, unit)
	if c.PerReplica > 0 {
		fmt.Printf("单副本安全容量 %.1f %s，%d 个可用副本共 %.1f %s\n", c.PerReplica, unit, c.ReadyReplicas, c.Capacity, unit)
	}
	if c.DaysToLimit != nil {
		fmt.Printf("按最近 7 天的趋势，约 %.0f 天后达到上限\n", *c.DaysToLimit)
	}
	if c.NearLimitReason != "" {
		fmt.Println("接近上限：" + c.NearLimitReason)
	}
	if c.Message != "" {
		fmt.Println(c.Message)
	}
	if c.Advice.Message != "" {
		fmt.Printf("负载到 %.1f %s 时需要 %d 个副本：%s\n", c.Advice.Target, unit, c.Advice.Replicas, c.Advice.Message)
		if c.Advice.Waiting != "" {
			fmt.Println(c.Advice.Waiting)
		}
	}
	if len(c.Profiles) == 0 {
		return
	}
	fmt.Println()
	table("档案\t单副本安全容量\t负载\t加速卡\t引擎\t压测\t状态", func(add func(...any)) {
		for _, p := range c.Profiles {
			per, state := p.Capacity.TokenRate, "有效"
			if c.Unit == api.UnitRequests {
				per = p.Capacity.RequestRate
			}
			if p.Expired {
				state = "已过期：" + p.ExpiredReason
			}
			add(p.Id, fmt.Sprintf("%.1f %s", per, unit), p.Shape, p.Device, p.Engine, p.BenchmarkId, state)
		}
	})
}

func init() {
	var x benchFlags
	register(command{"bench run", "部署 | --service 服务 [--mode auto|concurrency|rate] [--levels 1,2,4]", "压测一个部署或服务，等到出结果", remote(0, 1, x.register, x.run)})
	var service string
	register(command{"bench ls", "[部署] [--service 服务]", "列出压测", remote(0, 1, func(f *flag.FlagSet) { f.StringVar(&service, "service", "", "只看这个服务的") }, func(ctx context.Context, s *session, p []string) error {
		q := url.Values{"service": {service}}
		if len(p) == 1 {
			q.Set("deployment", p[0])
		}
		var bs []api.Benchmark
		if err := s.call(ctx, "GET", "/benchmarks?"+q.Encode(), nil, &bs); err != nil {
			return err
		}
		table("编号\t对象\t状态\t负载\t时间\t结果", func(add func(...any)) {
			for _, b := range bs {
				name := b.Deployment
				if name == "" {
					name = "服务 " + b.Service
				}
				add(b.Id, name, benchStates[b.State], b.Shape, since(b.CreatedAt), b.Message)
			}
		})
		return nil
	})})
	register(command{"bench show", "编号", "查看压测结果", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		var b api.Benchmark
		if err := s.call(ctx, "GET", "/benchmarks/"+esc(p[0]), nil, &b); err != nil {
			return err
		}
		printBenchmark(&b)
		return nil
	})})
	register(command{"bench cancel", "编号", "取消正在进行的压测", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "POST", "/benchmarks/"+esc(p[0])+"/cancel", nil, nil)
	})})
	register(command{"bench rm", "编号", "删除压测和它产出的容量档案", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "DELETE", "/benchmarks/"+esc(p[0]), nil, nil)
	})})
	var target float64
	register(command{"capacity", "部署 [--target 负载]", "查看余量、容量档案和扩容建议", remote(1, 1, func(f *flag.FlagSet) {
		f.Float64Var(&target, "target", 0, "目标负载，每秒 token 数（语音是每秒请求数）；默认取 24 小时峰值")
	}, func(ctx context.Context, s *session, p []string) error {
		var c api.DeploymentCapacity
		if err := s.call(ctx, "GET", "/deployments/"+esc(p[0])+"/capacity?target="+strconv.FormatFloat(target, 'f', -1, 64), nil, &c); err != nil {
			return err
		}
		printCapacity(&c)
		return nil
	})})
}

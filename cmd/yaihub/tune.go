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

var tuneStates = map[api.TuningCandidateState]string{api.TunePending: "等待", api.TuneStarting: "启动中", api.TuneMeasuring: "压测中", api.TuneDone: "完成", api.TuneFailed: "失败", api.TuneSkipped: "没有试"}

// tries 是 --try 的值，可以写多次，每次一组：用途=值，逗号分隔。
type tries []api.TuningCandidateInput

func (t *tries) String() string { return "" }

func (t *tries) Set(v string) error {
	c := api.TuningCandidateInput{Values: map[string]string{}}
	for _, kv := range list(v) {
		k, val, ok := strings.Cut(kv, "=")
		if !ok || val == "" {
			return fmt.Errorf("要写成 用途=值，例如 max_concurrency=64，得到 %q", kv)
		}
		c.Values[k] = val
	}
	*t = append(*t, c)
	return nil
}

func printTuning(t *api.Tuning) {
	fmt.Printf("部署 %s 修订 %d：%s", t.Deployment, t.Revision, benchStates[t.State])
	if t.Message != "" {
		fmt.Printf("，%s", t.Message)
	}
	fmt.Print("\n\n")
	table("序号\t参数\t状态\t安全并发\ttoken/秒\t请求/秒\t首 token P95\t比现在\t说明", func(add func(...any)) {
		for i, c := range t.Candidates {
			row := []any{i + 1, c.Title, tuneStates[c.State], "", "", "", "", ""}
			if c.State == api.TuneDone {
				row[3], row[4], row[5], row[6] = c.Capacity.Concurrency, fmt.Sprintf("%.0f", c.Capacity.TokenRate), fmt.Sprintf("%.2f", c.Capacity.RequestRate), fmt.Sprintf("%.0f ms", c.TtftP95)
			}
			if c.Gain != nil {
				row[7] = fmt.Sprintf("%+.0f%%", *c.Gain)
			}
			mark := c.Message
			if t.Best != nil && *t.Best == i {
				mark = "← 推荐"
			}
			add(append(row, mark)...)
		}
	})
	for _, w := range t.Warnings {
		fmt.Println("注意：" + w)
	}
}

func init() {
	var (
		slo           string
		try           tries
		seconds, most int
		yes, detach   bool
	)
	register(command{"tune run", "部署 [--try max_concurrency=64]...", "自动调优：用临时部署依次试几组参数，不动线上的副本", remote(1, 1, func(f *flag.FlagSet) {
		try = nil
		f.Var(&try, "try", "要试的一组：用途=值，逗号分隔；可以写多次。不写由平台给出")
		f.IntVar(&seconds, "seconds", 0, "每档压多少秒，默认 30")
		f.IntVar(&most, "max-concurrency", 0, "压到多少并发为止，默认 512")
		f.StringVar(&slo, "slo", "", "目标，例如 ttft=800,tpot=60；默认按模型类型")
		f.BoolVar(&yes, "yes", false, "不再询问")
		f.BoolVar(&detach, "detach", false, "提交后立即返回，不等结果")
	}, func(ctx context.Context, s *session, p []string) error {
		in := api.TuningInput{Deployment: p[0], Candidates: try, LevelSeconds: seconds, MaxConcurrency: most, DryRun: true}
		var err error
		if in.Slo, err = parseSLO(slo); err != nil {
			return err
		}
		var t api.Tuning
		if err := s.call(ctx, "POST", "/tunings", in, &t); err != nil {
			return err
		}
		if t.Message != "" {
			return errors.New(t.Message)
		}
		for i, c := range t.Candidates {
			fmt.Fprintf(os.Stderr, "%d. %s\n", i+1, c.Title)
		}
		for _, w := range t.Warnings {
			fmt.Fprintln(os.Stderr, "注意："+w)
		}
		if err := confirm(yes, fmt.Sprintf("在节点 %s 上依次试这 %d 组，约 %d 分钟。开始吗？", t.Placement.Node, len(t.Candidates), t.EstimatedMinutes)); err != nil {
			return err
		}
		in.DryRun = false
		if err := s.call(ctx, "POST", "/tunings", in, &t); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "调优 %s 已开始。取消：yaihub tune cancel %s\n", t.Id, t.Id)
		if detach {
			fmt.Println(t.Id)
			return nil
		}
		last := ""
		for t.FinishedAt.IsZero() {
			if t.Message != last {
				last = t.Message
				fmt.Fprintln(os.Stderr, last)
			}
			select {
			case <-ctx.Done(): // 只是不再等，调优继续
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
			id := t.Id
			t = api.Tuning{}
			if err := s.call(ctx, "GET", "/tunings/"+esc(id), nil, &t); err != nil {
				return err
			}
		}
		printTuning(&t)
		if t.State != api.BenchSucceeded {
			return errors.New(t.Message)
		}
		if t.Best != nil && *t.Best > 0 {
			fmt.Fprintf(os.Stderr, "用上推荐的一组：yaihub tune apply %s\n", t.Id)
		}
		return nil
	})})
	register(command{"tune ls", "[部署]", "列出调优", remote(0, 1, nil, func(ctx context.Context, s *session, p []string) error {
		q := url.Values{}
		if len(p) == 1 {
			q.Set("deployment", p[0])
		}
		var ts []api.Tuning
		if err := s.call(ctx, "GET", "/tunings?"+q.Encode(), nil, &ts); err != nil {
			return err
		}
		table("编号\t部署\t状态\t时间\t结果", func(add func(...any)) {
			for _, t := range ts {
				add(t.Id, t.Deployment, benchStates[t.State], since(t.CreatedAt), t.Message)
			}
		})
		return nil
	})})
	register(command{"tune show", "编号", "查看各组的结果", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		var t api.Tuning
		if err := s.call(ctx, "GET", "/tunings/"+esc(p[0]), nil, &t); err != nil {
			return err
		}
		printTuning(&t)
		return nil
	})})
	register(command{"tune cancel", "编号", "取消正在进行的调优，清掉临时部署", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "POST", "/tunings/"+esc(p[0])+"/cancel", nil, nil)
	})})
	var number int
	var sure bool
	register(command{"tune apply", "编号 [--number 序号]", "把一组参数用到部署上，滚动更新", remote(1, 1, func(f *flag.FlagSet) {
		f.IntVar(&number, "number", 0, "用第几组，默认用推荐的")
		f.BoolVar(&sure, "yes", false, "不再询问")
	}, func(ctx context.Context, s *session, p []string) error {
		var t api.Tuning
		if err := s.call(ctx, "GET", "/tunings/"+esc(p[0]), nil, &t); err != nil {
			return err
		}
		i := number - 1
		if number == 0 {
			if t.Best == nil {
				return errors.New("没有推荐的一组，请用 --number 指定")
			}
			i = *t.Best
		}
		if i < 0 || i >= len(t.Candidates) {
			return errors.New("没有第 " + strconv.Itoa(number) + " 组")
		}
		if err := confirm(sure, fmt.Sprintf("把“%s”用到部署 %s 上，会滚动更新。继续吗？", t.Candidates[i].Title, t.Deployment)); err != nil {
			return err
		}
		var d api.Deployment
		if err := s.call(ctx, "POST", "/tunings/"+esc(p[0])+"/apply", api.TuningApply{Index: i}, &d); err != nil {
			return err
		}
		fmt.Printf("已更新部署 %s，修订 %d\n", d.Name, d.Revision)
		return nil
	})})
	register(command{"tune rm", "编号", "删除一次调优的记录", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "DELETE", "/tunings/"+esc(p[0]), nil, nil)
	})})
}

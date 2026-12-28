// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// requestQuery 是 yaihub requests 的筛选条件。
type requestQuery struct {
	kind, service, deployment, key string
	since                          time.Duration
	limit                          int
}

func (q *requestQuery) flags(f *flag.FlagSet) {
	f.StringVar(&q.kind, "kind", "", "failed 只看失败的，slow 只看慢的")
	f.StringVar(&q.service, "service", "", "只看这个服务的")
	f.StringVar(&q.deployment, "deployment", "", "只看这个部署处理的")
	f.StringVar(&q.key, "key", "", "只看这把密钥的，写密钥编号")
	f.DurationVar(&q.since, "since", 24*time.Hour, "往前看多久，最长 168h")
	f.IntVar(&q.limit, "limit", 50, "最多列出几个")
}

var stageNames = map[api.RequestStage]string{
	api.StageAuth: "核对密钥", api.StageLimit: "等限流的名额", api.StageRead: "收请求", api.StageRoute: "找服务",
	api.StagePick: "选副本", api.StageQueue: "排队等副本空出来", api.StageConnect: "连副本", api.StageWait: "等引擎返回", api.StageGenerate: "引擎陆续返回",
}

func (q *requestQuery) run(ctx context.Context, s *session, p []string) error {
	v := url.Values{"limit": {strconv.Itoa(q.limit)}}
	if len(p) == 1 {
		v.Set("id", p[0])
	} else {
		v.Set("since", time.Now().Add(-q.since).Format(time.RFC3339))
		for k, x := range map[string]string{"kind": q.kind, "service": q.service, "deployment": q.deployment, "key": q.key} {
			if x != "" {
				v.Set(k, x)
			}
		}
	}
	var l api.RequestList
	if err := s.call(ctx, "GET", "/requests?"+v.Encode(), nil, &l); err != nil {
		return err
	}
	if len(p) == 1 {
		if len(l.Items) == 0 {
			return errors.New("没有找到这个请求。刚发生的要等几秒；成功而且不慢的、超过每分钟上限的、超过 7 天的、别的项目的，都查不到")
		}
		for i := range l.Items {
			showRequest(&l.Items[i])
		}
		return nil
	}
	table("时间\t结果\t卡在\t服务\t密钥\t由谁处理\t总时间\t编号", func(add func(...any)) {
		for i := range l.Items {
			x := &l.Items[i]
			add(x.Time.Local().Format("01-02 15:04:05"), outcome(x), stageNames[x.Stage], cmp.Or(x.Service, x.Model), cmp.Or(x.KeyName, "密钥不对"), handler(x), span(x.LatencyMs), x.Id)
		}
	})
	if n := l.Total - len(l.Items); n > 0 {
		fmt.Fprintf(os.Stderr, "还有 %d 个没有列出，用 --limit 调大\n", n)
	}
	if l.OmittedFailed+l.OmittedSlow > 0 {
		fmt.Fprintf(os.Stderr, "另有 %d 个失败的、%d 个慢的请求超过了每分钟的上限，只计了数\n", l.OmittedFailed, l.OmittedSlow)
	}
	return nil
}

func outcome(x *api.RequestLog) string {
	if x.Code == "" {
		return "慢"
	}
	return fmt.Sprintf("%d %s", x.Status, x.Code)
}

func handler(x *api.RequestLog) string {
	if x.Deployment == "" {
		return ""
	}
	return fmt.Sprintf("%s #%d", x.Deployment, x.Replica)
}

func span(ms float64) string {
	return (time.Duration(ms*1000) * time.Microsecond).Round(100 * time.Microsecond).String()
}

func showRequest(x *api.RequestLog) {
	table(x.Id+"\t", func(add func(...any)) {
		add("时间", x.Time.Local().Format("2006-01-02 15:04:05.000"))
		add("结果", outcome(x))
		add("服务", cmp.Or(x.Service, x.Model))
		add("密钥", cmp.Or(x.KeyName, "密钥不对"))
		add("项目", x.Project)
		add("接口", x.Endpoint)
		add("网关", x.Gateway)
		add("由谁处理", handler(x))
		if x.Attempts > 1 {
			add("换过副本", fmt.Sprintf("%d 次", x.Attempts-1))
		}
		add("token", fmt.Sprintf("输入 %d，输出 %d", x.InputTokens, x.OutputTokens))
		if x.TtftMs > 0 {
			add("首 token", span(x.TtftMs))
		}
		add("总时间", span(x.LatencyMs))
		for _, k := range []api.RequestStage{api.StageAuth, api.StageLimit, api.StageRead, api.StageRoute, api.StagePick, api.StageQueue, api.StageConnect, api.StageWait, api.StageGenerate} {
			ms, ok := x.Stages[string(k)]
			if !ok && k != x.Stage {
				continue
			}
			mark := ""
			if k == x.Stage {
				if mark = "  ← 停在这一步"; x.Code == "" {
					mark = "  ← 最慢的一步"
				}
			}
			add("  "+stageNames[k], span(ms)+mark)
		}
	})
	fmt.Println()
}

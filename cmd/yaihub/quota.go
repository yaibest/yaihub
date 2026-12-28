// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
)

// quotaFlag 是命令行里的一份额度：“month:tokens=1000000,cost=500”；none 表示不限。
type quotaFlag struct{ api.Quota }

const quotaUsage = "额度，例如 month:tokens=1000000,requests=500,images=10,cost=200；周期写 day 或 month，none 表示不限"

func (q *quotaFlag) String() string { return "" }

func (q *quotaFlag) Set(s string) error {
	if q.Quota = (api.Quota{}); s == "none" {
		return nil
	}
	period, rest, _ := strings.Cut(s, ":")
	if q.Period = api.QuotaPeriod(period); !q.Period.Valid() {
		return errors.New("要先写周期，例如 month:tokens=1000000")
	}
	to := map[string]*int64{"tokens": &q.Tokens, "requests": &q.Requests, "images": &q.Images}
	for _, x := range strings.Split(rest, ",") {
		k, v, _ := strings.Cut(x, "=")
		n, err := strconv.ParseFloat(v, 64)
		ok := err == nil && n > 0 && n < 1e15
		switch {
		case k == "cost":
			q.Cost = n
		case to[k] != nil && n == math.Trunc(n):
			*to[k] = int64(n)
		default:
			ok = false
		}
		if !ok {
			return fmt.Errorf("看不懂 %q，应写成 tokens=数量、requests=数量、images=数量或 cost=金额", x)
		}
	}
	return nil
}

// quotaCell 把额度和已用量写进表格的一格。
func quotaCell(q api.Quota, u *api.QuotaUsed) string {
	if u == nil {
		return "不限"
	}
	out := map[api.QuotaPeriod]string{api.QuotaDay: "今天", api.QuotaMonth: "这个月"}[q.Period]
	for _, x := range []struct {
		used, limit int64
		unit        string
	}{{u.Tokens, q.Tokens, "token"}, {u.Requests, q.Requests, "请求"}, {u.Images, q.Images, "图片"}} {
		if x.limit > 0 {
			out += fmt.Sprintf(" %s %d/%d", x.unit, x.used, x.limit)
		}
	}
	if q.Cost > 0 {
		out += fmt.Sprintf(" 成本 %s/%s", money(u.Cost), money(q.Cost))
	}
	return out
}

// money 写一个金额，最多六位小数，不带货币名。
func money(v float64) string { return wire.CostText(wire.ToCost(v)) }

// priceText 把服务的单价写成一行。
func priceText(p *api.ServicePrice) string {
	if p == nil {
		return "没有填单价，不算成本"
	}
	cached := p.Input
	if p.CachedInput != nil {
		cached = *p.CachedInput
	}
	return fmt.Sprintf("每百万 token：输入 %v，命中缓存的输入 %v，输出 %v；每张图片 %v", p.Input, cached, p.Output, p.Image)
}

func init() {
	register(command{"quota", "", "看自己还剩多少额度", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var qs []api.MyQuota
		if err := s.call(ctx, "GET", "/me/usage", nil, &qs); err != nil {
			return err
		}
		if len(qs) == 0 {
			fmt.Println("没有设额度，不限用量")
			return nil
		}
		names := map[api.QuotaLayer]string{api.QuotaProject: "整个项目", api.QuotaPerson: "我在项目里", api.QuotaKey: "密钥"}
		table("哪一层\t项目\t密钥\t已用 / 额度\t重新开始算", func(add func(...any)) {
			for _, q := range qs {
				add(names[q.Layer], q.Project, q.KeyName, quotaCell(q.Quota, &q.Used), q.Used.ResetsAt.Local().Format("2006-01-02 15:04"))
			}
		})
		return nil
	})})
	register(command{"gateway ls", "", "列出网关；断开的也列，限流和额度还替它留着一份", remote(0, 0, nil, func(ctx context.Context, s *session, _ []string) error {
		var gs []api.Gateway
		if err := s.call(ctx, "GET", "/gateways", nil, &gs); err != nil {
			return err
		}
		table("网关\t状态\t版本\t资源池\t地址", func(add func(...any)) {
			for _, g := range gs {
				state := "在线"
				if g.AwaySince != nil {
					state = "断开于 " + g.AwaySince.Local().Format(time.DateTime)
				}
				add(g.Id, state, g.Version, g.Pool, strings.Join(g.Addresses, ","))
			}
		})
		return nil
	})})
	register(command{"gateway rm", "网关", "移除不会再回来的网关，不再替它留着限流和额度", remote(1, 1, nil, func(ctx context.Context, s *session, p []string) error {
		return s.call(ctx, "DELETE", "/gateways/"+esc(p[0]), nil, nil)
	})})
}

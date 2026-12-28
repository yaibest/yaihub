// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"net/http"
	"strings"
	"time"
	_ "time/tzdata" // 镜像里没有时区数据

	"github.com/yaibest/yaihub/internal/pb"
)

// DefaultZone 是没有设置时区时，额度的一天从哪里的 0 点开始。
const DefaultZone = "Asia/Shanghai"

// Zone 读出时区。名字已经在保存设置时检查过，读不出来时用默认的。
func Zone(name string) *time.Location {
	if name != "" && name != "Local" {
		if z, err := time.LoadLocation(name); err == nil {
			return z
		}
	}
	z, err := time.LoadLocation(DefaultZone)
	if err != nil {
		return time.FixedZone(DefaultZone, 8*3600)
	}
	return z
}

// Amounts 是额度的几种数量，下标是 InTokens、InRequests、InImages、InCost。
type Amounts [4]int64

// Amounts 的下标。
const (
	InTokens = iota
	InRequests
	InImages
	InCost // 单位见 CostUnit
)

// AmountNames 是几种数量给人看的名字。
var AmountNames = [4]string{"token 额度", "请求数额度", "图片额度", "成本额度"}

// Plus 加上 times 倍的 b。
func (a Amounts) Plus(b Amounts, times int64) Amounts {
	for i := range a {
		a[i] += times * b[i]
	}
	return a
}

// Split 平分成 n 份，除不尽的舍去，也不会是负数。
func (a Amounts) Split(n int64) Amounts {
	for i := range a {
		a[i] = max(0, a[i]) / max(1, n)
	}
	return a
}

// Max 逐项取大的。
func (a Amounts) Max(b Amounts) Amounts {
	for i := range a {
		a[i] = max(a[i], b[i])
	}
	return a
}

// AmountsFrom 和 PB 在两种写法之间转换。
func AmountsFrom(p *pb.QuotaAmount) Amounts {
	return Amounts{p.GetTokens(), p.GetRequests(), p.GetImages(), p.GetCost()}
}

// PB 见 AmountsFrom。
func (a Amounts) PB() *pb.QuotaAmount {
	return &pb.QuotaAmount{Tokens: a[InTokens], Requests: a[InRequests], Images: a[InImages], Cost: a[InCost]}
}

// QuotaLimit 取出一份额度的几个上限，0 表示不限。
func QuotaLimit(q *pb.GwQuota) Amounts {
	return Amounts{q.GetTokens(), q.GetRequests(), q.GetImages(), q.GetCost()}
}

// Spent 是一个请求算多少额度；没有成功的不算。
func Spent(r *pb.RequestRecord) Amounts {
	if Failed(r.Status) {
		return Amounts{}
	}
	return Amounts{r.InputTokens + r.OutputTokens, 1, r.Images, r.Cost}
}

// SamePeriod 判断两天是不是在同一个周期里。日子写成 YYYY-MM-DD。
func SamePeriod(a, b string, monthly bool) bool {
	n := len(time.DateOnly)
	if len(a) != n || len(b) != n {
		return false
	}
	if monthly {
		n = len("2006-01")
	}
	return a[:n] == b[:n]
}

// NextPeriod 是额度下一次重新开始算的时间。now 要已经换到额度的时区。
func NextPeriod(now time.Time, monthly bool) time.Time {
	if monthly {
		return time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, now.Location())
	}
	return time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
}

// PeriodName 是周期给人看的名字。
func PeriodName(monthly bool) string {
	if monthly {
		return "这个月"
	}
	return "今天"
}

// 额度对象的名字，网关和控制面用同一套。
const personSubject = "person/"

// ProjectSubject 是项目的额度。
func ProjectSubject(project string) string { return "project/" + project }

// PersonSubject 是一个人在一个项目里的额度。项目名里不会有斜杠。
func PersonSubject(project, person string) string { return personSubject + project + "/" + person }

// KeySubject 是一把密钥的额度。
func KeySubject(id string) string { return "key/" + id }

// SplitPerson 拆出个人额度的项目和人。
func SplitPerson(subject string) (project, person string, ok bool) {
	rest, ok := strings.CutPrefix(subject, personSubject)
	if !ok {
		return "", "", false
	}
	return strings.Cut(rest, "/")
}

// externalTarget 是外部来源当目标时的前缀。部署名里不会有斜杠，不会重名。
const externalTarget = "external/"

// ExternalTarget 是外部来源在分流、用量、响应头和额度里的名字。
func ExternalTarget(name string) string { return externalTarget + name }

// External 从目标的名字取出外部来源；是部署时 ok 为假。
func External(target string) (name string, ok bool) {
	return strings.CutPrefix(target, externalTarget)
}

// QuotaSubjects 列出一个请求要计到哪些额度上。它的密钥编号在体验页里不是密钥，不算；发到外部的还要算外部来源的月上限。
func QuotaSubjects(r *pb.RequestRecord) []string {
	project, person, key := r.Project, r.Person, r.KeyId
	var out []string
	if project != "" {
		out = append(out, ProjectSubject(project))
		if person != "" {
			out = append(out, PersonSubject(project, person))
		}
	}
	if key != "" && PersonOf(key) == "" {
		out = append(out, KeySubject(key))
	}
	if _, ok := External(r.Deployment); ok {
		out = append(out, r.Deployment)
	}
	return out
}

// Failed 判断请求是不是平台或引擎的错误。这样的请求不计入额度；调用方主动断开（499）不是错误，照样算。
func Failed(status int32) bool {
	return status >= http.StatusBadRequest && status != 499
}

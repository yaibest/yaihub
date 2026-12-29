// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	quotaFile = "quotas.pb"
	// quotaFresh：控制面每秒报一次已用量，这么久没听到就当作联系不上它，只用自己的那一份。
	quotaFresh = 5 * time.Second
)

type amounts = wire.Amounts

// spending 是还没交给控制面的用量：对象 → 日子 → 数量。
type spending map[string]map[string]amounts

func (s spending) add(r *pb.RequestRecord, zone *time.Location) {
	n := wire.Spent(r)
	if n == (amounts{}) {
		return
	}
	day := time.UnixMilli(r.UnixMs).In(zone).Format(time.DateOnly)
	for _, k := range wire.QuotaSubjects(r) {
		s.put(k, day, n, 1)
	}
}

func (s spending) put(subject, day string, n amounts, times int64) {
	if s[subject] == nil {
		s[subject] = map[string]amounts{}
	}
	if s[subject][day] = s[subject][day].Plus(n, times); s[subject][day] != (amounts{}) {
		return
	}
	if delete(s[subject], day); len(s[subject]) == 0 {
		delete(s, subject)
	}
}

func (s spending) merge(o spending, times int64) {
	for k, days := range o {
		for d, n := range days {
			s.put(k, d, n, times)
		}
	}
}

// quotaBook 判断额度还剩多少，规则见设计 17“只有一本账”。
//
// 已用量以控制面的为准：控制面每秒告诉一次，确认收到用量时也带上最新的。
// “已用量 + 替断开的网关留着的 + 自己还没报上去的”没到上限就放行。
// 联系不上控制面时，只用控制面最后分给自己的那一份。
type quotaBook struct {
	path string // 空表示不存盘
	now  func() time.Time

	mu    sync.Mutex
	zone  *time.Location
	money string    // 写在成本后面的货币
	heard time.Time // 最近一次听到控制面报已用量，零值表示断开了
	used  map[string]*pb.QuotaUsed
	own   spending
}

func newQuotaBook(path string) *quotaBook {
	return &quotaBook{path: path, now: time.Now, zone: wire.Zone(""), used: map[string]*pb.QuotaUsed{}, own: spending{}}
}

// load 读取上次存下的已用量。断线期间重启，也接着算。
func (b *quotaBook) load() {
	raw, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var m pb.QuotaUpdate
	if err == nil {
		err = proto.Unmarshal(raw, &m)
	}
	if err != nil {
		slog.Error("本地记的额度已用量读不出来，等待控制面重新下发", "error", err)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, u := range m.Used {
		b.used[u.Subject] = u
	}
}

func (b *quotaBook) save() {
	if b.path == "" {
		return
	}
	b.mu.Lock()
	m := &pb.QuotaUpdate{}
	for _, u := range b.used {
		m.Used = append(m.Used, u)
	}
	raw, err := proto.Marshal(m)
	b.mu.Unlock()
	if err == nil {
		err = writeAtomic(b.path, raw)
	}
	if err != nil {
		slog.Error("保存额度的已用量失败，断线期间重启会算错；请检查网关数据目录的磁盘空间", "error", err)
	}
}

func (b *quotaBook) setUnits(zone, currency string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.zone, b.money = wire.Zone(zone), wire.Currency(currency)
}

// add 记下一个刚完成、还没报上去的请求。
func (b *quotaBook) add(r *pb.RequestRecord) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.own.add(r, b.zone)
}

// recount 算出一批记录的用量；重启后从磁盘读回来的，keep 为真时重新计入。
func (b *quotaBook) recount(rs []*pb.RequestRecord, keep bool) spending {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := spending{}
	for _, r := range rs {
		s.add(r, b.zone)
	}
	if keep {
		b.own.merge(s, 1)
	}
	return s
}

// receive 收下控制面报的已用量。
func (b *quotaBook) receive(m *pb.QuotaUpdate) {
	b.mu.Lock()
	b.heard = b.now()
	if m.Full {
		clear(b.used)
	}
	b.take(m.Used)
	b.mu.Unlock()
	if m.Full || len(m.Used) > 0 {
		b.save()
	}
}

// settle 在控制面存下一批用量之后，把它从“还没报上去的”里去掉，换成新的已用量。
func (b *quotaBook) settle(used []*pb.QuotaUsed, batch spending) {
	b.mu.Lock()
	b.take(used)
	b.own.merge(batch, -1)
	b.mu.Unlock()
	if len(used) > 0 {
		b.save()
	}
}

// take 更新已用量。调用时持有锁。同一天里已用量只会变大，变小的是晚到的旧消息。
func (b *quotaBook) take(used []*pb.QuotaUsed) {
	for _, u := range used {
		old := b.used[u.Subject]
		if old != nil && (u.Day < old.Day || u.Day == old.Day && wire.AmountsFrom(u.Today)[wire.InRequests] < wire.AmountsFrom(old.Today)[wire.InRequests]) {
			continue
		}
		b.used[u.Subject] = u
	}
}

func (b *quotaBook) disconnected() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.heard = time.Time{}
}

// layer 是一层额度。
type layer struct {
	subject string
	title   string // 用在错误提示里
	ask     string // 急用时找谁
	quota   *pb.GwQuota
}

// fleet 是网关的数量。
type fleet struct{ all, away int64 }

// check 逐层判断还够不够 want，不够时返回错误。
func (b *quotaBook) check(layers []layer, want amounts, f fleet) *apiError {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	online := !b.heard.IsZero() && now.Sub(b.heard) < quotaFresh
	for _, l := range layers {
		limit := wire.QuotaLimit(l.quota)
		if limit == (amounts{}) {
			continue
		}
		left, held := b.left(&l, limit, now.In(b.zone).Format(time.DateOnly), f, online)
		for i := range limit {
			if limit[i] <= 0 || want[i] <= 0 || left[i] >= want[i] {
				continue
			}
			return b.exhausted(&l, i, limit[i], left[i], want[i], held[i], now, online)
		}
	}
	return nil
}

// left 算出一层额度还剩多少，和其中替断开的网关留着的。
func (b *quotaBook) left(l *layer, limit amounts, today string, f fleet, online bool) (left, held amounts) {
	monthly := l.quota.GetMonthly()
	var used, own amounts
	for day, n := range b.own[l.subject] {
		if wire.SamePeriod(day, today, monthly) {
			own = own.Plus(n, 1)
		}
	}
	// 这个周期里还没有数，说明还没用过：每个网关平分。
	one := limit.Split(f.all)
	held, share := amounts{}.Plus(one, f.away), one
	if u := b.used[l.subject]; u != nil && wire.SamePeriod(u.Day, today, monthly) {
		held, share = wire.AmountsFrom(u.Held), wire.AmountsFrom(u.Share)
		if used = wire.AmountsFrom(u.Today); monthly {
			used = wire.AmountsFrom(u.Month)
		}
	}
	if online {
		return limit.Plus(used, -1).Plus(held, -1).Plus(own, -1), held
	}
	return share.Plus(own, -1), amounts{}
}

func (b *quotaBook) exhausted(l *layer, kind int, limit, left, want, held int64, now time.Time, online bool) *apiError {
	monthly := l.quota.GetMonthly()
	period, reset := wire.PeriodName(monthly), wire.NextPeriod(now.In(b.zone), monthly)
	text := fmt.Sprintf("%s%s的%s %s 已用完", l.title, period, wire.AmountNames[kind], wire.AmountText(kind, limit, b.money))
	if kind == wire.InImages && left > 0 {
		text = fmt.Sprintf("%s%s的%s %d 只剩 %d 张，这次要生成 %d 张", l.title, period, wire.AmountNames[kind], limit, left, want)
	}
	switch {
	case !online:
		text += "（网关暂时联系不上控制面，只能用剩余额度里自己的那一份）"
	case held > 0:
		text += fmt.Sprintf("（有网关断开了，替它留着 %s）", wire.AmountText(kind, held, b.money))
	}
	return &apiError{status: http.StatusTooManyRequests, typ: "insufficient_quota", code: "insufficient_quota", final: true,
		text: fmt.Sprintf("%s。%s（%s）恢复；急用请%s", text, reset.Format("2006-01-02 15:04"), b.zone, l.ask)}
}

// owner 是这个请求算在哪个项目、哪个人头上。体验页没有密钥，按服务所属的项目算。
func (x *exchange) owner() (project, person string) {
	if k := x.who.key; k != nil {
		return k.Project, k.Person
	}
	return x.cfg.services[x.service].GetProject(), x.who.person.Name
}

// checkQuota 判断密钥、个人、项目三层额度够不够。压测不受限制。
func (x *exchange) checkQuota(want amounts) *apiError {
	if x.benchmarking() {
		return nil
	}
	var all []layer
	if k := x.who.key; k.GetQuota() != nil {
		all = append(all, layer{wire.KeySubject(k.Id), "这个 API 密钥", "调大这把密钥的额度", k.Quota})
	}
	project, person := x.owner()
	if p := x.cfg.projects[project]; p != nil {
		if q := cmp.Or(p.People[person], p.PersonQuota); person != "" && q != nil {
			all = append(all, layer{wire.PersonSubject(project, person), person + " 在项目 " + project + " 里", "找项目管理员", q})
		}
		all = append(all, layer{wire.ProjectSubject(project), "项目 " + project + " ", "找管理员", p.Quota})
	}
	if all = slices.DeleteFunc(all, func(l layer) bool { return l.quota == nil }); len(all) == 0 {
		return nil
	}
	x.enter(stageLimit)
	return x.p.quotas.check(all, want, x.cfg.fleet)
}

// settle 补上引擎没有给的 token 数。调用方中途断开时引擎来不及给，记成 0 的话，
// 每次都在最后一块之前断开就能一直白用。按请求长度和已经返回的块数估算。
func (x *exchange) settle(status int, tk tokens, pl *payload) tokens {
	if x.r.URL.Path == pathCounting { // 只数一下，引擎没有处理也没有生成
		return tokens{}
	}
	closed := status == statusClientClosed
	if !x.sent || x.r.Method != http.MethodPost || x.images > 0 || (!closed && (status < 200 || status >= 300)) {
		return tk
	}
	if closed || tk == (tokens{}) {
		tk.in, tk.out = cmp.Or(tk.in, pl.estimate), max(tk.out, x.returned)
	}
	return tk
}

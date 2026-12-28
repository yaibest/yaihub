// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	ledgerEvery = time.Second     // 多久把已用量告诉网关一次
	ledgerRead  = 2 * time.Second // 多久重读一次数据库，补上前任主控制面最后写进去的
	// ledgerFresh：这么久没读成数据库，就不再告诉网关“数是新的”，网关改用自己的那一份。
	ledgerFresh = 5 * time.Second
	// gatewaySilent：连着、但这么久没有消息的网关，当作断开。它自己也会在差不多的时候改用自己的那一份。
	gatewaySilent = 5 * time.Second
	quotaWarn     = 80 // 用到百分之多少发事件
)

// quotaUse 是一个对象在某一天、和那一天所在的月里用了多少。
type quotaUse struct {
	day          string
	today, month wire.Amounts
}

// roll 换到新的一天。
func (u quotaUse) roll(day string) quotaUse {
	if u.day == day {
		return u
	}
	out := quotaUse{day: day}
	if wire.SamePeriod(u.day, day, true) {
		out.month = u.month
	}
	return out
}

func (u quotaUse) of(monthly bool) wire.Amounts {
	if monthly {
		return u.month
	}
	return u.today
}

// quotaRow 是 quota_usage 的一行。
type quotaRow struct {
	Subject  string    `db:"subject"`
	Period   string    `db:"period"`
	Start    time.Time `db:"start"`
	Tokens   int64     `db:"tokens"`
	Requests int64     `db:"requests"`
	Images   int64     `db:"images"`
	Cost     int64     `db:"cost"`
}

// put 计入数据库里的一行；不是现在这个周期的不管。同一个周期里已用量只会变大，小的是晚读到的旧数。
func (u quotaUse) put(r *quotaRow) quotaUse {
	n := wire.Amounts{r.Tokens, r.Requests, r.Images, r.Cost}
	switch start := r.Start.Format(time.DateOnly); {
	case r.Period == "day" && start == u.day:
		u.today = u.today.Max(n)
	case r.Period == "month" && wire.SamePeriod(start, u.day, true):
		u.month = u.month.Max(n)
	}
	return u
}

// quotaShare 是网关断开以后还能用的额度，Day 是哪一天分的。
type quotaShare struct {
	Day string       `json:"day"`
	N   wire.Amounts `json:"n"`
}

// awayGateway 是断开了、又没有正常退出的网关。
type awayGateway struct {
	since    time.Time
	shares   map[string]quotaShare // 断开时分给它的；空表示还不知道，下一轮按已用量现算
	returned bool                  // 已经连回来了，但断开期间的用量还没交完
}

// sentQuota 是最近一次告诉一个网关的数。
type sentQuota struct {
	use         quotaUse
	held, share wire.Amounts
}

func (q sentQuota) pb(subject string) *pb.QuotaUsed {
	return &pb.QuotaUsed{Subject: subject, Day: q.use.day, Today: q.use.today.PB(), Month: q.use.month.PB(), Held: q.held.PB(), Share: q.share.PB()}
}

// ledger 把额度的已用量告诉每个网关，并替断开的网关留着它们那一份。规则见设计 17“只有一本账”。
// 账本身在数据库里，和用量表在同一个事务里写；这里只是最近读到的数。
type ledger struct {
	kick chan struct{}

	mu      sync.Mutex
	zone    *time.Location
	money   string                 // 写在成本后面的货币
	quotas  map[string]*pb.GwQuota // 项目、密钥，和单独定过额度的人
	people  map[string]*pb.GwQuota // 项目 → 每个人的默认额度
	used    map[string]quotaUse
	ready   bool      // 这个任期里生成过快照，知道有哪些额度
	read    time.Time // 最近一次读到数据库，零值表示还没有读过
	stale   bool      // 额度变了，要马上重读
	away    map[string]*awayGateway
	alerted map[string]bool
}

func newLedger() *ledger {
	l := &ledger{kick: make(chan struct{}, 1), zone: wire.Zone("")}
	l.reset(map[string]*awayGateway{})
	return l
}

// reset 在新任期开始时重新来过。away 是还没有正常退出的网关。
func (l *ledger) reset(away map[string]*awayGateway) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.clear()
	l.away, l.ready = away, false
}

// clear 忘掉手上的数，重新从数据库读。调用时持有锁。
func (l *ledger) clear() {
	l.used, l.read, l.stale, l.alerted = map[string]quotaUse{}, time.Time{}, true, map[string]bool{}
}

// fresh 判断手上的数能不能告诉网关。
func (l *ledger) fresh() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ready && !l.read.IsZero() && time.Since(l.read) < ledgerFresh
}

func (l *ledger) hurry() {
	select {
	case l.kick <- struct{}{}:
	default:
	}
}

func (l *ledger) today() string { return time.Now().In(l.zone).Format(time.DateOnly) }

// limit 从网关快照里取出全部额度，返回是不是换了时区。
func (l *ledger) limit(snap *pb.GatewaySnapshot) (moved bool) {
	quotas, people := map[string]*pb.GwQuota{}, map[string]*pb.GwQuota{}
	set := func(m map[string]*pb.GwQuota, k string, q *pb.GwQuota) {
		if q != nil {
			m[k] = q
		}
	}
	for _, k := range snap.Keys {
		set(quotas, wire.KeySubject(k.Id), k.Quota)
	}
	for _, p := range snap.Projects {
		set(quotas, wire.ProjectSubject(p.Name), p.Quota)
		set(people, p.Name, p.PersonQuota)
		for name, q := range p.People {
			set(quotas, wire.PersonSubject(p.Name, name), q)
		}
	}
	for _, e := range snap.Externals {
		set(quotas, wire.ExternalTarget(e.Name), e.Limit)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	fresh := func(a, b map[string]*pb.GwQuota) bool {
		for k := range a {
			if b[k] == nil {
				return true
			}
		}
		return false
	}
	if !l.ready || fresh(quotas, l.quotas) || fresh(people, l.people) {
		l.stale = true
		l.hurry()
	}
	zone := wire.Zone(snap.TimeZone)
	if moved = zone.String() != l.zone.String(); moved {
		l.clear()
		l.hurry()
	}
	l.ready, l.quotas, l.people, l.zone, l.money = true, quotas, people, zone, wire.Currency(snap.Currency)
	return moved
}

// of 返回一个对象现在的额度。没有单独定过的人，用项目里的默认值。
func (l *ledger) of(subject string) *pb.GwQuota {
	if q := l.quotas[subject]; q != nil {
		return q
	}
	if p, _, ok := wire.SplitPerson(subject); ok {
		return l.people[p]
	}
	return nil
}

// subjects 列出要告诉网关的对象。用默认额度、这个周期里还没用过的人不用列。
func (l *ledger) subjects() []string {
	out := slices.Collect(maps.Keys(l.quotas))
	for k := range l.used {
		if l.quotas[k] == nil && l.of(k) != nil {
			out = append(out, k)
		}
	}
	return out
}

// put 计入数据库里的几行，返回涉及的、设了额度的对象。
func (l *ledger) put(rows []quotaRow) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	day, out := l.today(), map[string]bool{}
	for i := range rows {
		k := rows[i].Subject
		if l.of(k) != nil {
			l.used[k], out[k] = l.used[k].roll(day).put(&rows[i]), true
		}
	}
	return slices.Collect(maps.Keys(out))
}

// leave 记下一个网关断开了。
func (l *ledger) leave(id string, shares map[string]quotaShare) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.away[id]; a != nil && a.returned { // 断开期间的还没交完又断了，原来那一份也还没有用清楚
		for k, s := range a.shares {
			if x, ok := shares[k]; !ok || x.N.Max(s.N) != x.N {
				shares[k] = quotaShare{s.Day, s.N.Max(x.N)}
			}
		}
	}
	l.away[id] = &awayGateway{since: time.Now(), shares: shares}
}

// back 记下一个网关连回来了。它交完断开期间的用量之前，别的网关还替它留着。
func (l *ledger) back(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.away[id]; a != nil {
		a.returned = true
	}
}

// settled 记下一个网关已经交完，或者正常退出、被移除了。返回之前是不是还留着。
func (l *ledger) settled(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.away[id]
	delete(l.away, id)
	return ok
}

// gone 列出断开了还没有回来的网关。
func (l *ledger) gone() map[string]time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string]time.Time{}
	for id, a := range l.away {
		if !a.returned {
			out[id] = a.since
		}
	}
	return out
}

// share 是断开的网关在现在这个周期里最多还会用多少。
func (a *awayGateway) share(subject string, limit wire.Amounts, day string, monthly bool, all int64) wire.Amounts {
	if s, ok := a.shares[subject]; ok && wire.SamePeriod(s.Day, day, monthly) {
		return s.N
	}
	return limit.Split(all) // 到了新的周期，它按额度除以网关数用；网关那边的算法一样
}

// holders 是要替它们留着额度的网关，和还能正常用的网关数。
type holders struct {
	away map[string]*awayGateway
	live int64
	all  int64
}

// figure 算出一个对象要告诉某个网关的数。调用时持有锁。
func (l *ledger) figure(subject, gateway, day string, h *holders) sentQuota {
	q := l.of(subject)
	limit, monthly := wire.QuotaLimit(q), q.GetMonthly()
	out := sentQuota{use: l.used[subject].roll(day)}
	for id, a := range h.away {
		if id != gateway {
			out.held = out.held.Plus(a.share(subject, limit, day, monthly, h.all), 1)
		}
	}
	out.share = limit.Plus(out.use.of(monthly), -1).Plus(out.held, -1).Split(h.live)
	return out
}

// guess 给不知道份额的网关补上：控制面重启前它们还连着，那时分到的和现在算出来的差不多。
func (l *ledger) guess(day string, h *holders) {
	for _, a := range l.away {
		if a.shares != nil {
			continue
		}
		a.shares = map[string]quotaShare{}
		for _, k := range l.subjects() {
			q := l.of(k)
			a.shares[k] = quotaShare{day, wire.QuotaLimit(q).Plus(l.used[k].roll(day).of(q.GetMonthly()), -1).Split(h.all)}
		}
	}
}

// ---------- 告诉网关 ----------

// fleet 数一数网关：一共几个，其中几个断开了、又没有正常退出。
func (h *gatewayHub) fleet() (all, away int) {
	gone := h.ledger.gone()
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, c := range h.conns {
		delete(gone, id)
		if c.silent() {
			away++
		}
	}
	return len(h.conns) + len(gone), away + len(gone)
}

// silent 判断一个网关是不是连着但很久没有消息。旧版网关报得少，不这样判断。
func (c *gatewayConn) silent() bool {
	return c.quotas && time.Since(time.Unix(0, c.last.Load())) > gatewaySilent
}

// quotaConns 列出认得额度的网关，和要替谁留着。
func (h *gatewayHub) quotaConns() ([]*gatewayConn, *holders) {
	all, _ := h.fleet()
	h.mu.Lock()
	defer h.mu.Unlock()
	out := &holders{away: map[string]*awayGateway{}, all: int64(max(all, 1))}
	var conns []*gatewayConn
	for id, c := range h.conns {
		if !c.quotas {
			continue
		}
		if conns = append(conns, c); !c.silent() {
			out.live++
			continue
		}
		h.ledger.mu.Lock()
		out.away[id] = &awayGateway{shares: c.shares()}
		h.ledger.mu.Unlock()
	}
	h.ledger.mu.Lock()
	defer h.ledger.mu.Unlock()
	for id, a := range h.ledger.away {
		if out.away[id] == nil {
			out.away[id] = a
		}
	}
	return conns, out
}

// shares 是最近一次告诉它的份额。调用时持有账本的锁。
func (c *gatewayConn) shares() map[string]quotaShare {
	out := make(map[string]quotaShare, len(c.told))
	for k, q := range c.told {
		out[k] = quotaShare{q.use.day, q.share}
	}
	return out
}

// tell 生成要告诉一个网关的内容：有变化的对象；第一次是全部。
func (h *gatewayHub) tell(c *gatewayConn, hs *holders) *pb.QuotaUpdate {
	l := h.ledger
	l.mu.Lock()
	defer l.mu.Unlock()
	day, out := l.today(), &pb.QuotaUpdate{Full: c.told == nil}
	if out.Full {
		c.told = map[string]sentQuota{}
	}
	for _, k := range l.subjects() {
		if n := l.figure(k, c.id, day, hs); c.told[k] != n || out.Full {
			c.told[k] = n
			out.Used = append(out.Used, n.pb(k))
		}
	}
	return out
}

// told 判断网关有没有收到过已用量。没有时不能确认它的用量：它会以为交上去的那些不算了。
func (h *gatewayHub) told(c *gatewayConn) bool {
	h.ledger.mu.Lock()
	defer h.ledger.mu.Unlock()
	return c.told != nil
}

// settle 生成确认一批用量时要带上的已用量。
func (h *gatewayHub) settle(c *gatewayConn, rows []quotaRow) []*pb.QuotaUsed {
	subjects := h.ledger.put(rows)
	if len(subjects) == 0 {
		return nil
	}
	_, hs := h.quotaConns()
	l := h.ledger
	l.mu.Lock()
	defer l.mu.Unlock()
	day := l.today()
	out := make([]*pb.QuotaUsed, 0, len(subjects))
	for _, k := range subjects {
		n := l.figure(k, c.id, day, hs)
		if c.told != nil {
			c.told[k] = n
		}
		out = append(out, n.pb(k))
	}
	return out
}

// retell 让每个网关重新收一次全部已用量，换时区以后用。
func (h *gatewayHub) retell() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ledger.mu.Lock()
	defer h.ledger.mu.Unlock()
	for _, c := range h.conns {
		c.told = nil
	}
}

// quotaLoop 每秒把已用量告诉网关，并在快用完时发事件。
func (s *Server) quotaLoop(ctx context.Context) {
	t := time.NewTicker(ledgerEvery)
	defer t.Stop()
	h := s.gateways
	all, away := h.fleet()
	for {
		if err := s.readLedger(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("读取额度的已用量失败", "err", err)
		}
		if a, b := h.fleet(); a != all || b != away {
			all, away = a, b
			s.wake() // 限流的份额跟着变
		}
		if h.ledger.fresh() {
			conns, hs := h.quotaConns()
			h.ledger.mu.Lock()
			h.ledger.guess(h.ledger.today(), hs)
			h.ledger.mu.Unlock()
			for _, c := range conns {
				c.offer(h.tell(c, hs))
			}
			s.warnQuotas(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-h.ledger.kick:
		}
	}
}

// offer 发出一条额度消息；网关收不过来时断开它，重连后从头再来。
func (c *gatewayConn) offer(m *pb.QuotaUpdate) {
	select {
	case c.out <- &pb.GatewayUpdate{Kind: &pb.GatewayUpdate_Quotas{Quotas: m}}:
	default:
		if m.Full || len(m.Used) > 0 {
			c.stop()
		}
	}
}

// readLedger 从数据库读出现在这个周期的已用量。没有设额度时不用读。
func (s *Server) readLedger(ctx context.Context) error {
	l := s.gateways.ledger
	l.mu.Lock()
	due := l.stale || time.Since(l.read) >= ledgerRead
	day := l.today()
	subjects, projects := slices.Collect(maps.Keys(l.quotas)), slices.Collect(maps.Keys(l.people))
	l.mu.Unlock()
	if !due {
		return nil
	}
	at := time.Now()
	var rows []quotaRow
	if len(subjects)+len(projects) > 0 {
		c, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		var err error
		if rows, err = store.Many[quotaRow](c, s.db, `SELECT * FROM quota_usage WHERE (period='day' AND start=$1::date OR period='month' AND start=date_trunc('month', $1::date))
			AND (subject=ANY($2) OR subject LIKE 'person/%' AND split_part(subject, '/', 2)=ANY($3))`, day, nonNil(subjects), nonNil(projects)); err != nil {
			return err
		}
	}
	l.put(rows)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.read, l.stale = at, false
	return nil
}

// ---------- 快用完了 ----------

type quotaAlert struct {
	subject, mark, text string
}

// near 找出用到 80% 的额度。同一个周期、同一个上限只报一次。
func (l *ledger) near() []quotaAlert {
	l.mu.Lock()
	defer l.mu.Unlock()
	day := l.today()
	var out []quotaAlert
	for _, k := range l.subjects() {
		q := l.of(k)
		limit, used := wire.QuotaLimit(q), l.used[k].roll(day).of(q.GetMonthly())
		period := day
		if q.GetMonthly() {
			period = day[:len("2006-01")]
		}
		for i := range limit {
			mark := fmt.Sprintf("%s %d %d", period, i, limit[i])
			_, external := wire.External(k)
			if external && used[i] >= limit[i] {
				mark += " full" // 用完了就不再发给外部，所以再报一次
			}
			part := float64(used[i]) / float64(max(1, limit[i])) * 100 // 成本的数很大，先乘会溢出
			if limit[i] <= 0 || part < quotaWarn || l.alerted[k+" "+mark] {
				continue
			}
			l.alerted[k+" "+mark] = true
			next := wire.NextPeriod(time.Now().In(l.zone), q.GetMonthly()).Format("2006-01-02 15:04")
			most := wire.AmountText(i, limit[i], l.money)
			text := fmt.Sprintf("%s的%s已经用了 %d%%（%s / %s），%s 重新开始算", wire.PeriodName(q.GetMonthly()), wire.AmountNames[i], int(part), strings.TrimSuffix(wire.AmountText(i, used[i], l.money), " "+l.money), most, next)
			if used[i] >= limit[i] {
				then := "新的请求会被拒绝"
				if external {
					then = "请求不再发给它"
				}
				text = fmt.Sprintf("%s的%s %s 已经用完，"+then+"，%s 恢复", wire.PeriodName(q.GetMonthly()), wire.AmountNames[i], most, next)
			}
			out = append(out, quotaAlert{k, mark, text})
		}
	}
	return out
}

func (s *Server) warnQuotas(ctx context.Context) {
	for _, a := range s.gateways.ledger.near() {
		tag, err := s.db.Exec(ctx, `INSERT INTO quota_alerts (subject, mark) VALUES ($1,$2) ON CONFLICT DO NOTHING`, a.subject, a.mark)
		if err != nil {
			s.gateways.ledger.forget(a) // 下一轮再试
			continue
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		object, text := a.subject, a.text
		if project, person, ok := wire.SplitPerson(a.subject); ok {
			object, text = "project/"+project, person+" 在这个项目里"+a.text
		} else if id, ok := strings.CutPrefix(a.subject, wire.KeySubject("")); ok {
			var name string
			_ = s.db.QueryRow(ctx, `SELECT name FROM api_keys WHERE id=$1`, id).Scan(&name)
			object, text = "api-key/"+id, "密钥 "+name+" "+a.text
		} else if name, ok := wire.External(a.subject); ok {
			text = "外部来源 " + name + " " + a.text
		}
		s.emit(ctx, api.LevelWarn, object, "QuotaNearLimit", text)
	}
}

func (l *ledger) forget(a quotaAlert) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.alerted, a.subject+" "+a.mark)
}

// ---------- 记账 ----------

// charges 合计一批请求要计到哪些额度上，按固定顺序排好：几个网关同时上报时，顺序不同会互相等对方的行锁。
func charges(rs []*pb.RequestRecord, at func(*pb.RequestRecord) time.Time, zone *time.Location) []quotaRow {
	type key struct {
		start           time.Time
		period, subject string
	}
	sums := map[key]wire.Amounts{}
	for _, r := range rs {
		n := wire.Spent(r)
		if n == (wire.Amounts{}) {
			continue
		}
		y, m, d := at(r).In(zone).Date()
		for _, k := range wire.QuotaSubjects(r) {
			for _, p := range []key{{time.Date(y, m, d, 0, 0, 0, 0, time.UTC), "day", k}, {time.Date(y, m, 1, 0, 0, 0, 0, time.UTC), "month", k}} {
				sums[p] = sums[p].Plus(n, 1)
			}
		}
	}
	out := make([]quotaRow, 0, len(sums))
	for k, n := range sums {
		out = append(out, quotaRow{k.subject, k.period, k.start, n[wire.InTokens], n[wire.InRequests], n[wire.InImages], n[wire.InCost]})
	}
	slices.SortFunc(out, func(a, b quotaRow) int {
		return strings.Compare(a.Start.Format(time.DateOnly)+a.Period+a.Subject, b.Start.Format(time.DateOnly)+b.Period+b.Subject)
	})
	return out
}

// queueCharges 把一批用量加到账上，执行完以后 out 里是最新的已用量。
func queueCharges(b *pgx.Batch, rows []quotaRow, out *[]quotaRow) {
	for _, r := range rows {
		b.Queue(`INSERT INTO quota_usage AS t (period, start, subject, tokens, requests, images, cost) VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (start, period, subject) DO UPDATE SET tokens=t.tokens+excluded.tokens, requests=t.requests+excluded.requests, images=t.images+excluded.images, cost=t.cost+excluded.cost RETURNING tokens, requests, images, cost`,
			r.Period, r.Start, r.Subject, r.Tokens, r.Requests, r.Images, r.Cost).QueryRow(func(row pgx.Row) error {
			if err := row.Scan(&r.Tokens, &r.Requests, &r.Images, &r.Cost); err != nil {
				return err
			}
			*out = append(*out, r)
			return nil
		})
	}
}

// rebuildLedger 从用量表重新算已用量，换时区以后用。只有现在这个月的有用。
func rebuildLedger(ctx context.Context, tx pgx.Tx, zone string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM quota_usage`); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `WITH u AS (
			SELECT (minute AT TIME ZONE $1)::date AS day, input_tokens+output_tokens AS tokens, requests-errors-rejected AS requests, images, cost,
				array_remove(ARRAY[CASE WHEN project<>'' THEN 'project/'||project END, CASE WHEN project<>'' AND person<>'' THEN 'person/'||project||'/'||person END,
					CASE WHEN key_id<>'' AND key_id NOT LIKE 'playground/%' THEN 'key/'||key_id END, CASE WHEN target LIKE 'external/%' THEN target END], NULL) AS subjects
			FROM usage_minutes WHERE minute>now()-interval '33 days')
		INSERT INTO quota_usage (period, start, subject, tokens, requests, images, cost)
			SELECT p, date_trunc(p, day)::date, s, sum(tokens), sum(requests), sum(images), sum(cost) FROM u, unnest(subjects) s, unnest(ARRAY['day', 'month']) p GROUP BY 1, 2, 3`, zone)
	return err
}

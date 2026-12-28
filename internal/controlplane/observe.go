// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

type event struct {
	ID      int64     `db:"id"`
	Time    time.Time `db:"time"`
	Level   api.Level `db:"level"`
	Object  string    `db:"object"`
	Reason  string    `db:"reason"`
	Message string    `db:"message"`
	Actor   string    `db:"actor"`
	Project string    `db:"project"`
}

func (e event) view() api.Event {
	return api.Event{Id: e.ID, Time: e.Time, Level: e.Level, Object: e.Object, Reason: e.Reason, Message: e.Message, Actor: e.Actor, Project: e.Project}
}

// feed 把新事件分发给订阅者。跟不上的订阅者会被断开，由客户端按时间重新查询。
type feed struct {
	mu   sync.Mutex
	subs map[chan event]bool
}

func newFeed() *feed { return &feed{subs: map[chan event]bool{}} }

func (f *feed) subscribe() (chan event, func()) {
	ch := make(chan event, 256)
	f.mu.Lock()
	f.subs[ch] = true
	f.mu.Unlock()
	return ch, func() {
		f.mu.Lock()
		if f.subs[ch] {
			delete(f.subs, ch)
			close(ch)
		}
		f.mu.Unlock()
	}
}

func (f *feed) publish(e event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for ch := range f.subs {
		select {
		case ch <- e:
		default:
			delete(f.subs, ch)
			close(ch)
		}
	}
}

func (s *Server) emit(ctx context.Context, level api.Level, object, reason, message string) {
	s.emitAt(ctx, time.Now(), level, object, reason, message, actor(ctx))
}

var levelRank = map[api.Level]int{api.LevelInfo: 0, api.LevelGood: 1, api.LevelWarn: 2, api.LevelSerious: 3, api.LevelCritical: 4}

func (s *Server) emitAt(ctx context.Context, at time.Time, level api.Level, object, reason, message, who string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), store.Timeout)
	defer cancel()
	e, err := store.One[event](ctx, s.db, `INSERT INTO events (time, level, object, reason, message, actor, project) VALUES ($2,$3,$1,$4,$5,$6,(`+objectProject+`)) RETURNING *`, object, at, level, reason, message, who)
	if err != nil {
		slog.Error("写事件失败", "object", object, "reason", reason, "message", message, "err", err)
		return
	}
	s.feed.publish(e)
	s.enqueue(ctx, &e)
}

func limitOf(n, def, most int) int {
	if n <= 0 {
		return def
	}
	return min(n, most)
}

// ListEvents 查询事件；watch=true 时用 SSE 持续推送。
func (s *Server) ListEvents(w http.ResponseWriter, r *http.Request, p api.ListEventsParams) {
	ctx := r.Context()
	query := func() ([]event, error) {
		return store.Many[event](ctx, s.db, `SELECT * FROM events WHERE ($1='' OR object=$1 OR object LIKE $1||'/%') AND ($2::timestamptz IS NULL OR time>=$2) AND ($3::timestamptz IS NULL OR time<$3) AND ($5::text[] IS NULL OR project='' OR project=ANY($5)) ORDER BY time DESC, id DESC LIMIT $4`,
			p.Object, timePtr(p.Since), timePtr(p.Until), limitOf(p.Limit, 100, 1000), scopeOf(ctx))
	}
	if !p.Watch {
		es, err := query()
		out := make([]api.Event, len(es))
		for i := range es {
			out[i] = es[i].view()
		}
		reply(w, r, http.StatusOK, out, err)
		return
	}
	ch, stop := s.feed.subscribe()
	defer stop()
	var past []event
	if !p.Since.IsZero() {
		var err error
		if past, err = query(); err != nil {
			writeError(w, r, err)
			return
		}
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	send := func(e event) bool {
		b, _ := json.Marshal(e.view())
		_, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.ID, b)
		return err == nil && rc.Flush() == nil
	}
	var last int64
	for i := len(past) - 1; i >= 0; i-- {
		last = max(last, past[i].ID)
		if !send(past[i]) {
			return
		}
	}
	_, _ = io.WriteString(w, ": ok\n\n")
	_ = rc.Flush()
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		case e, ok := <-ch:
			if !ok {
				return
			}
			if e.ID <= last || (e.Project != "" && !sees(ctx, e.Project)) || (p.Object != "" && e.Object != p.Object && !strings.HasPrefix(e.Object, p.Object+"/")) {
				continue
			}
			if !send(e) {
				return
			}
		}
	}
}

// auditRow 是审计日志的一行。
type auditRow struct {
	ID       int64     `db:"id"`
	Time     time.Time `db:"time"`
	Actor    string    `db:"actor"`
	Source   string    `db:"source"`
	Action   string    `db:"action"`
	Object   string    `db:"object"`
	Revision *int      `db:"revision"`
	Status   int       `db:"status"`
	Detail   string    `db:"detail"`
}

func (x *auditRow) view() api.AuditLog {
	return api.AuditLog{Id: x.ID, Time: x.Time, Actor: x.Actor, Source: x.Source, Action: x.Action, Object: x.Object, Revision: deref(x.Revision), Status: x.Status, Detail: x.Detail}
}

// ListAuditLogs 查询或导出审计日志。
func (s *Server) ListAuditLogs(w http.ResponseWriter, r *http.Request, p api.ListAuditLogsParams) {
	most := 1000
	if p.Format == "csv" {
		most = 100000
	}
	const where = ` FROM audit_logs WHERE ($1='' OR actor=$1) AND ($2='' OR object=$2 OR object LIKE $2||'/%') AND ($3::timestamptz IS NULL OR time>=$3) AND ($4::timestamptz IS NULL OR time<$4)`
	args := []any{p.Actor, p.Object, timePtr(p.Since), timePtr(p.Until)}
	offset := max(p.Offset, 0)
	if p.Format == "csv" {
		offset = 0
	} else {
		var total int
		if err := s.db.QueryRow(r.Context(), `SELECT count(*)`+where, args...).Scan(&total); err != nil {
			writeError(w, r, err)
			return
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(total))
	}
	rows, err := store.Many[auditRow](r.Context(), s.db, `SELECT *`+where+` ORDER BY time DESC, id DESC LIMIT $5 OFFSET $6`,
		append(args, limitOf(p.Limit, most, most), offset)...)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if p.Format == "csv" {
		lines := [][]string{{"时间", "用户", "来源", "操作", "对象", "修订", "状态", "说明"}}
		for _, x := range rows {
			rev := ""
			if x.Revision != nil {
				rev = strconv.Itoa(*x.Revision)
			}
			lines = append(lines, []string{x.Time.Format(time.RFC3339), x.Actor, x.Source, x.Action, x.Object, rev, strconv.Itoa(x.Status), x.Detail})
		}
		writeCSV(w, "audit.csv", lines)
		return
	}
	out := make([]api.AuditLog, len(rows))
	for i := range rows {
		out[i] = rows[i].view()
	}
	writeJSON(w, http.StatusOK, out)
}

// writeCSV 输出 CSV。以公式符号开头的内容前面加单引号，避免表格软件把它当公式执行。
func writeCSV(w http.ResponseWriter, name string, lines [][]string) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	_, _ = w.Write([]byte("\xef\xbb\xbf"))
	c := csv.NewWriter(w)
	for _, l := range lines {
		for i, x := range l {
			if x != "" && strings.ContainsRune("=+-@\t\r", rune(x[0])) {
				if _, err := strconv.ParseFloat(x, 64); err != nil {
					l[i] = "'" + x
				}
			}
		}
		_ = c.Write(l)
	}
	c.Flush()
}

// saveUsage 保存网关报来的一批用量，连同失败的和慢的请求，并在同一个事务里加到额度的已用量上。
// 同一批重复上传只算一次。返回这一批涉及的额度最新的已用量。
func (s *Server) saveUsage(ctx context.Context, gateway string, in *pb.UsageBatch) ([]quotaRow, error) {
	s.accounts.RLock() // 换时区时要等手上的都写完
	defer s.accounts.RUnlock()
	type key struct {
		minute                       int64
		id, service, project, target string
	}
	type agg struct {
		req, in, out, errs int64
		images             int64
		ttft, latency      hist
		last               time.Time
		person             string
	}
	if err := s.fillOwners(ctx, in.Records); err != nil {
		return nil, err
	}
	sums := map[key]*agg{}
	var shapes [][]any
	days := map[string]time.Time{}
	fresh := true
	now := time.Now()
	when := func(r *pb.RequestRecord) time.Time {
		at := time.UnixMilli(r.UnixMs)
		if at.After(now.Add(5*time.Minute)) || now.Sub(at) > 30*24*time.Hour {
			return now
		}
		return at
	}
	for _, r := range in.Records {
		at := when(r)
		if failed(r.Status) { // 没有成功的不算 token 和图片，和额度一致
			r.InputTokens, r.OutputTokens, r.Images = 0, 0, 0
		}
		k := key{at.Unix() / 60, r.KeyId, r.Service, r.Project, r.Deployment}
		a := sums[k]
		if a == nil {
			a = &agg{person: r.Person}
			sums[k] = a
		}
		a.req++
		a.in += r.InputTokens
		a.out += r.OutputTokens
		a.images += r.Images
		if failed(r.Status) {
			a.errs++
		} else {
			if r.TtftMs > 0 {
				a.ttft.add(r.TtftMs)
			}
			a.latency.add(r.LatencyMs)
			shapes = append(shapes, []any{at, r.Service, r.Deployment, int32(min(r.InputTokens, 1<<30)), int32(min(r.OutputTokens, 1<<30)), r.Stream}) //nolint:gosec // 已截断
			d := at.UTC().Truncate(24 * time.Hour)
			days[d.Format("20060102")] = d
		}
		if at.After(a.last) {
			a.last = at
		}
	}
	requests, more := requestRows(gateway, in.Requests, now)
	for _, d := range more {
		days[d.Format("20060102")] = d
	}
	for _, d := range days {
		if err := s.ensurePartition(ctx, d); err != nil {
			return nil, err
		}
	}
	bill := charges(in.Records, when, s.zone())
	var spent []quotaRow
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO usage_batches (id) VALUES ($1) ON CONFLICT DO NOTHING`, in.BatchId)
		if err != nil {
			return err
		}
		if fresh = tag.RowsAffected() == 1; !fresh {
			return nil
		}
		b := &pgx.Batch{}
		used := map[string]time.Time{}
		// 按固定的顺序更新：几个网关同时上报时，顺序不同会互相等对方的行锁，形成死锁。
		order := slices.SortedFunc(maps.Keys(sums), func(x, y key) int {
			return cmp.Or(cmp.Compare(x.minute, y.minute), cmp.Compare(x.id, y.id), cmp.Compare(x.service, y.service), cmp.Compare(x.project, y.project), cmp.Compare(x.target, y.target))
		})
		for _, k := range order {
			a := sums[k]
			b.Queue(`INSERT INTO usage_minutes AS t (minute, key_id, service, requests, input_tokens, output_tokens, errors, ttft_hist, latency_hist, images, project, person, target) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
				ON CONFLICT (minute, key_id, service, project, target) DO UPDATE SET requests=t.requests+excluded.requests, input_tokens=t.input_tokens+excluded.input_tokens, output_tokens=t.output_tokens+excluded.output_tokens, errors=t.errors+excluded.errors, images=t.images+excluded.images,
				ttft_hist=(SELECT array_agg(a+b ORDER BY i) FROM unnest(t.ttft_hist, excluded.ttft_hist) WITH ORDINALITY AS u(a,b,i)),
				latency_hist=(SELECT array_agg(a+b ORDER BY i) FROM unnest(t.latency_hist, excluded.latency_hist) WITH ORDINALITY AS u(a,b,i))`,
				time.Unix(k.minute*60, 0), k.id, k.service, a.req, a.in, a.out, a.errs, a.ttft[:], a.latency[:], a.images, k.project, a.person, k.target)
			if a.last.After(used[k.id]) {
				used[k.id] = a.last
			}
		}
		for _, id := range slices.Sorted(maps.Keys(used)) {
			b.Queue(`UPDATE api_keys SET last_used_at=greatest(last_used_at, $2) WHERE id=$1`, id, used[id])
		}
		queueVoices(b, in.Records)
		queueCharges(b, bill, &spent)
		if err := tx.SendBatch(ctx, b).Close(); err != nil {
			return err
		}
		if err := saveRequests(ctx, tx, requests, in.Omitted); err != nil {
			return err
		}
		_, err = tx.CopyFrom(ctx, pgx.Identifier{"traffic_shapes"}, []string{"time", "service", "deployment", "input_tokens", "output_tokens", "stream"}, pgx.CopyFromRows(shapes))
		return err
	})
	if err == nil && fresh {
		for _, r := range in.Records {
			s.metrics.record(r)
		}
	}
	return spent, err
}

// fillOwners 补上项目和归属人：升级前的网关不报这两样，积压在它磁盘上的也没有。
func (s *Server) fillOwners(ctx context.Context, rs []*pb.RequestRecord) error {
	keys, services := map[string][2]string{}, map[string]string{}
	for _, r := range rs {
		if r.Project == "" {
			keys[r.KeyId], services[r.Service] = [2]string{}, ""
		}
	}
	if len(keys) == 0 {
		return nil
	}
	type row struct {
		ID      string `db:"id"`
		Project string `db:"project"`
		Person  string `db:"person"`
	}
	ks, err := store.Many[row](ctx, s.db, `SELECT id, project, person FROM api_keys WHERE id=ANY($1)`, slices.Collect(maps.Keys(keys)))
	if err != nil {
		return err
	}
	for _, k := range ks {
		keys[k.ID] = [2]string{k.Project, k.Person}
	}
	vs, err := store.Many[row](ctx, s.db, `SELECT name AS id, project, '' AS person FROM services WHERE name=ANY($1)`, slices.Collect(maps.Keys(services)))
	if err != nil {
		return err
	}
	for _, v := range vs {
		services[v.ID] = v.Project
	}
	for _, r := range rs {
		if r.Project == "" {
			k := keys[r.KeyId]
			r.Project, r.Person = cmp.Or(k[0], services[r.Service]), cmp.Or(k[1], wire.PersonOf(r.KeyId))
		}
	}
	return nil
}

// partitioned 是按天分区的表。
var partitioned = []string{"traffic_shapes", "request_logs"}

// ensurePartition 创建某一天的分区。
func (s *Server) ensurePartition(ctx context.Context, day time.Time) error {
	return CreatePartition(ctx, s.db, day)
}

// CreatePartition 创建某一天的分区。
func CreatePartition(ctx context.Context, db *store.DB, day time.Time) error {
	day = day.UTC().Truncate(24 * time.Hour)
	for _, table := range partitioned {
		name := table + "_" + day.Format("20060102")
		var ok bool
		if err := db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&ok); err != nil {
			return err
		}
		if ok {
			continue
		}
		_, err := db.Exec(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s PARTITION OF %s FOR VALUES FROM ('%s') TO ('%s')`,
			pgx.Identifier{name}.Sanitize(), table, day.Format(time.RFC3339), day.Add(24*time.Hour).Format(time.RFC3339)))
		if err != nil && !strings.Contains(err.Error(), "42P07") { // 两个网关同时上报时另一边已经建好
			return err
		}
	}
	return nil
}

// GetUsage 按密钥、服务、时间汇总用量。
func (s *Server) GetUsage(w http.ResponseWriter, r *http.Request, p api.GetUsageParams) {
	type row struct {
		Time    time.Time `db:"t"`
		Key     string    `db:"key_id"`
		KeyName string    `db:"key_name"`
		Service string    `db:"service"`
		Project string    `db:"project"`
		Req     int64     `db:"requests"`
		In      int64     `db:"input_tokens"`
		Person  string    `db:"person"`
		Out     int64     `db:"output_tokens"`
		Images  int64     `db:"images"`
		Errs    int64     `db:"errors"`
		Ttft    []int64   `db:"ttft"`
		Latency []int64   `db:"latency"`
	}
	st := "hour"
	if p.Step != "" {
		if !p.Step.Valid() {
			writeError(w, r, invalid("step 应为 minute、hour 或 day"))
			return
		}
		st = string(p.Step)
	}
	if p.Until.IsZero() {
		p.Until = time.Now().Add(time.Minute)
	}
	if p.Since.IsZero() {
		p.Since = p.Until.Add(-24 * time.Hour)
	}
	own, err := s.keysOf(r.Context(), actor(r.Context()))
	if err != nil {
		writeError(w, r, err)
		return
	}
	of, err := s.keysOf(r.Context(), p.User)
	if err != nil {
		writeError(w, r, err)
		return
	}
	// 直方图逐桶相加：把每一行拆成 (桶号, 计数) 再汇总。
	rows, err := store.Many[row](r.Context(), s.db, `WITH u AS (
			SELECT date_trunc($1, minute, $10) AS t, * FROM usage_minutes WHERE minute>=$2 AND minute<$3 AND ($4='' OR key_id=$4) AND ($5='' OR service=$5)
				-- 项目是请求当时的：密钥后来换了项目，历史还在原来的项目里。自己的总看得到
				AND ($6::text[] IS NULL OR project=ANY($6) OR key_id=ANY($8)) AND ($9::text[] IS NULL OR key_id=ANY($9)) AND ($7='' OR project=$7)),
		h AS (SELECT t, key_id, service, project, i, sum(a) AS a, sum(b) AS b FROM u, unnest(ttft_hist, latency_hist) WITH ORDINALITY AS x(a,b,i) GROUP BY t, key_id, service, project, i),
		hh AS (SELECT t, key_id, service, project, array_agg(a::bigint ORDER BY i) AS ttft, array_agg(b::bigint ORDER BY i) AS latency FROM h GROUP BY t, key_id, service, project),
		g AS (SELECT t, key_id, service, project, max(person) AS person, sum(requests)::bigint AS requests, sum(input_tokens)::bigint AS input_tokens, sum(output_tokens)::bigint AS output_tokens, sum(images)::bigint AS images, sum(errors)::bigint AS errors FROM u GROUP BY t, key_id, service, project)
		SELECT g.*, hh.ttft, hh.latency, coalesce(k.name,'') AS key_name FROM g JOIN hh USING (t, key_id, service, project) LEFT JOIN api_keys k ON k.id=g.key_id ORDER BY t DESC, service, key_id, project LIMIT 10000`,
		st, p.Since, p.Until, p.Key, p.Service, managedScope(r.Context()), p.Project, own, of, s.zone().String())
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := make([]api.UsageRow, len(rows))
	for i, x := range rows {
		name, person := keyTitle(cmp.Or(x.Key, oldPlaygroundID), x.KeyName, x.Person)
		out[i] = api.UsageRow{Time: x.Time, Key: x.Key, KeyName: name, User: person, Service: x.Service, Project: x.Project, Requests: x.Req, InputTokens: x.In, OutputTokens: x.Out, Images: x.Images, Errors: x.Errs,
			TtftP50: quantile(x.Ttft, .5), TtftP95: quantile(x.Ttft, .95), LatencyP50: quantile(x.Latency, .5), LatencyP95: quantile(x.Latency, .95)}
	}
	if p.Format == "csv" {
		lines := [][]string{{"时间", "项目", "密钥", "密钥名称", "使用人", "服务", "请求数", "输入 token", "输出 token", "图片张数", "错误数", "首字延迟 P50(ms)", "首字延迟 P95(ms)", "总延迟 P50(ms)", "总延迟 P95(ms)"}}
		for _, x := range out {
			f := func(v float64) string { return strconv.FormatFloat(v, 'f', 0, 64) }
			d := func(v int64) string { return strconv.FormatInt(v, 10) }
			lines = append(lines, []string{x.Time.Format(time.RFC3339), x.Project, x.Key, x.KeyName, x.User, x.Service, d(x.Requests), d(x.InputTokens), d(x.OutputTokens), d(x.Images), d(x.Errors), f(x.TtftP50), f(x.TtftP95), f(x.LatencyP50), f(x.LatencyP95)})
		}
		writeCSV(w, "usage.csv", lines)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// GetOverview 返回首页数据。
func (s *Server) GetOverview(w http.ResponseWriter, r *http.Request) {
	out, err := s.overview(r.Context())
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) overview(ctx context.Context) (api.Overview, error) {
	out := api.Overview{Nodes: map[string]int{"online": 0, "lost": 0, "maintenance": 0}, Attention: []api.Attention{}, Events: []api.Event{}}
	w, err := s.loadWorld(ctx, s.db)
	if err != nil {
		return out, err
	}
	add := func(l api.Level, obj, title, msg string, since time.Time) {
		out.Attention = append(out.Attention, api.Attention{Level: l, Object: obj, Title: title, Message: msg, Since: since})
	}
	used := map[string]bool{}
	for _, x := range w.Replicas {
		if x.holdsDevices() {
			for _, m := range x.Members {
				for _, d := range m.Devices {
					used[d] = true
				}
			}
		}
	}
	for _, n := range w.Nodes {
		st := n.State
		if n.Maintenance {
			st = api.NodeMaintenance
		}
		out.Nodes[string(st)]++
		if st == api.NodeLost {
			msg := "已停止向它转发请求"
			if n.MigrateAfter != nil && n.MigrateAfter.After(w.Now) {
				msg += fmt.Sprintf("；%d 秒后开始迁移副本", int(n.MigrateAfter.Sub(w.Now).Seconds()))
			}
			add(api.LevelSerious, nodeObj(n.Name), "节点 "+n.Name+" 失联", msg, deref(n.LostAt))
		}
		for _, d := range n.Devices {
			out.Devices++
			if used[d.UUID] {
				out.DevicesUsed++
			}
			switch {
			case d.Broken():
				add(api.LevelCritical, nodeObj(n.Name), fmt.Sprintf("%s 的加速卡 %d 故障", n.Name, d.Index), d.HealthReason+"。处理硬件后请手动恢复", time.Time{})
			case d.Health == api.DeviceDegraded:
				add(api.LevelWarn, nodeObj(n.Name), fmt.Sprintf("%s 的加速卡 %d 降级", n.Name, d.Index), d.HealthReason, time.Time{})
			}
		}
	}
	gone := s.gateways.ledger.gone()
	all, _ := s.gateways.fleet()
	for _, id := range slices.Sorted(maps.Keys(gone)) {
		if w.Now.Sub(gone[id]) > time.Minute {
			add(api.LevelWarn, "gateway/"+id, "网关 "+id+" 断开了", fmt.Sprintf("它没有正常退出，可能还在服务，所以限流和额度一直替它留着 %d 分之 1。不会再回来的话，请在系统设置里移除它", all), gone[id])
		}
	}
	by := w.byDeployment()
	for _, d := range w.Deployments {
		if !sees(ctx, d.Project) {
			continue
		}
		v := s.depView(d, by[d.Name], nil)
		out.ReplicasWanted += d.Want
		out.ReplicasReady += min(v.Ready, d.Want)
		switch {
		case v.State == api.DepFailed:
			add(api.LevelCritical, depObj(d.Name), "部署 "+d.Name+" 启动失败", v.Message, d.UpdatedAt)
		case v.Rollout.Blocked != "":
			add(api.LevelWarn, depObj(d.Name), "部署 "+d.Name+" 的更新停下了", v.Rollout.Blocked, d.UpdatedAt)
		case v.State == api.DepWaiting || v.State == api.DepPartial:
			add(api.LevelWarn, depObj(d.Name), fmt.Sprintf("部署 %s 只有 %d/%d 个副本就绪", d.Name, v.Ready, d.Want), v.Message, d.UpdatedAt)
		case v.NearLimit:
			add(api.LevelWarn, depObj(d.Name), "部署 "+d.Name+" 接近上限", v.NearLimitReason, time.Time{})
		}
	}
	if _, n := s.gateways.inflight(); n == 0 && time.Since(s.startedAt()) > 30*time.Second {
		add(api.LevelSerious, "gateway", "没有网关连接", "已有网关会按本地快照继续服务，但新的改动不会生效。请检查网关进程", time.Time{})
	}
	if u := auditOf(ctx).user; u != nil && u.Role == api.RoleAdmin && s.globalSettings().Identity.Ldap.Enabled { // 别人处理不了，也不该看到名单
		if d, err := s.directoryState(ctx); err == nil && len(d.Held) > 0 {
			add(api.LevelSerious, "directory", fmt.Sprintf("有 %d 个人的密钥要停掉，等你确认", len(d.Held)), "和 LDAP 核对出来的人太多，先没有动。多半是查找条件改错了", deref(d.CheckedAt))
		}
	}
	sortAttention(out.Attention)
	es, err := store.Many[event](ctx, s.db, `SELECT * FROM events WHERE $1::text[] IS NULL OR project='' OR project=ANY($1) ORDER BY time DESC, id DESC LIMIT 20`, scopeOf(ctx))
	for _, e := range es {
		out.Events = append(out.Events, e.view())
	}
	reqs, _, p95, errs := s.metrics.trafficSeries("", 60)
	out.Requests, out.Ttft, out.Errors = series("requests", "次/秒", nil, reqs), series("ttft", "ms", nil, p95), series("errors", "次/分钟", nil, errs)
	return out, err
}

func sortAttention(a []api.Attention) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0; j-- {
			x, y := a[j-1], a[j]
			if levelRank[x.Level] > levelRank[y.Level] || (x.Level == y.Level && x.Title <= y.Title) {
				break
			}
			a[j-1], a[j] = y, x
		}
	}
}

// StreamLogs 用 WebSocket 转发部署各副本的日志。
func (s *Server) StreamLogs(w http.ResponseWriter, r *http.Request, name string, p api.StreamLogsParams) {
	world := &World{}
	if err := loadDeployments(r.Context(), s.db, world, name); err != nil || len(world.Deployments) == 0 {
		if err == nil {
			err = notFound("部署", name)
		}
		writeError(w, r, err)
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"yaihub"}})
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	ctx := c.CloseRead(r.Context())
	lines := make(chan api.LogLine, 256)
	push := func(l api.LogLine) bool {
		select {
		case lines <- l:
			return true
		case <-ctx.Done():
			return false
		}
	}
	var wg sync.WaitGroup
	for _, x := range world.Replicas {
		if p.Replica != "" && x.ID != p.Replica {
			continue
		}
		for _, m := range x.Members {
			req := &pb.LogRequest{ReplicaId: x.ID, Rank: int32(m.Rank), Tail: int32(limitOf(p.Tail, 200, 5000)), Follow: p.Follow} //nolint:gosec // 都有上限
			note := func(text string) {
				push(api.LogLine{Replica: x.ID, Member: m.Rank, Text: "[yaihub] " + text, Stderr: true})
			}
			ch, stop, err := s.nodes.openLog(m.Node, req)
			if err != nil {
				// 容器已经没了或节点失联时，给出失败时保存的日志。
				if x.Diagnosis != nil && len(x.Diagnosis.Log) > 0 {
					note("节点不可达，下面是失败时保存的日志")
					for _, l := range x.Diagnosis.Log {
						push(api.LogLine{Replica: x.ID, Member: m.Rank, Text: l})
					}
				} else {
					note("读不到日志：" + err.Error())
				}
				continue
			}
			wg.Go(func() {
				defer stop()
				idle := time.NewTicker(5 * time.Second)
				defer idle.Stop()
				node := s.nodes.conn(m.Node)
				for {
					select {
					case <-ctx.Done():
						return
					case <-idle.C:
						if s.nodes.conn(m.Node) != node {
							note("节点连接断开，日志中断；请重新打开")
							return
						}
					case k := <-ch:
						for _, raw := range k.LinesJson {
							var l api.LogLine
							if json.Unmarshal(raw, &l) == nil && !push(l) {
								return
							}
						}
						if k.Error != "" {
							if x.Diagnosis != nil && len(x.Diagnosis.Log) > 0 {
								note("容器已停止，下面是失败时保存的日志")
								for _, l := range x.Diagnosis.Log {
									push(api.LogLine{Replica: x.ID, Member: m.Rank, Text: l})
								}
							} else {
								note(k.Error)
							}
						}
						if k.Eof {
							return
						}
					}
				}
			})
		}
	}
	go func() { wg.Wait(); close(lines) }()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ping.C:
			c1, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.Ping(c1)
			cancel()
			if err != nil {
				return
			}
		case l, ok := <-lines:
			if !ok {
				_ = c.Close(websocket.StatusNormalClosure, "")
				return
			}
			c1, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := wsjson.Write(c1, c, l)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// PrometheusTargets 供 Prometheus 的 HTTP 服务发现使用。
func (s *Server) PrometheusTargets(w http.ResponseWriter, r *http.Request) {
	out, err := s.metricsTargets(r.Context())
	reply(w, r, http.StatusOK, out, err)
}

// ---------- 后台任务 ----------

// housekeeping 维护网关心跳、分区和过期数据。
func (s *Server) housekeeping(ctx context.Context) {
	last := time.Time{}
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		s.gateways.mu.Lock()
		ids := make([]string, 0, len(s.gateways.conns))
		for id := range s.gateways.conns {
			ids = append(ids, id)
		}
		s.gateways.mu.Unlock()
		if _, err := s.db.Exec(ctx, `UPDATE gateways SET last_seen=now() WHERE id=ANY($1)`, ids); err != nil && ctx.Err() == nil {
			slog.Error("更新网关心跳失败", "err", err)
		}
		if time.Since(last) > time.Hour {
			if err := s.cleanup(ctx); err != nil && ctx.Err() == nil {
				slog.Error("清理过期数据失败，稍后重试", "err", err)
			} else {
				last = time.Now()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func orDefault(n, def int) int {
	if n > 0 {
		return n
	}
	return def
}

func (s *Server) cleanup(ctx context.Context) error {
	for i := range 3 {
		if err := s.ensurePartition(ctx, time.Now().Add(time.Duration(i)*24*time.Hour)); err != nil {
			return err
		}
	}
	g := s.globalSettings()
	keep := map[string]int{"traffic_shapes": orDefault(g.ShapeRetentionDays, 7), "request_logs": requestDays}
	for _, table := range partitioned {
		cut := time.Now().UTC().AddDate(0, 0, -keep[table]).Format("20060102")
		rows, err := s.db.Query(ctx, `SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid=i.inhrelid WHERE i.inhparent=$1::text::regclass`, table)
		if err != nil {
			return err
		}
		parts, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, p := range parts {
			if strings.TrimPrefix(p, table+"_") < cut {
				if _, err := s.db.Exec(ctx, `DROP TABLE `+pgx.Identifier{p}.Sanitize()); err != nil {
					return err
				}
			}
		}
	}
	s.purgeVoices(ctx)
	for _, q := range []string{
		`DELETE FROM sessions WHERE expires_at<now()`,
		`DELETE FROM service_tokens WHERE expires_at<now()-interval '30 days'`, // 留一阵子，管理员看得出是过期了
		`DELETE FROM node_tokens WHERE expires_at<now()-interval '7 days'`,
		`DELETE FROM usage_batches WHERE time<now()-interval '1 day'`,
		`DELETE FROM metric_minutes WHERE minute<now()-interval '7 days'`,
		`DELETE FROM request_omitted WHERE minute<now()-interval '7 days'`,
		`DELETE FROM deliveries WHERE done AND next_at<now()-interval '7 days'`,
		`DELETE FROM login_flows WHERE expires_at<now()`,
		`DELETE FROM events WHERE time<now()-interval '90 days'`,
		`DELETE FROM usage_minutes WHERE minute<now()-interval '400 days'`,
		`DELETE FROM quota_usage WHERE start<now()-interval '62 days'`,
		`DELETE FROM quota_alerts WHERE time<now()-interval '62 days'`,
		`DELETE FROM gateways WHERE NOT farewell AND last_seen<now()-interval '30 days'`, // 没有正常退出的，由管理员移除
	} {
		if _, err := s.db.Exec(ctx, q); err != nil {
			return err
		}
	}
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL yaihub.audit_retention='on'`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM audit_logs WHERE time<now()-make_interval(days => $1)`, orDefault(g.AuditRetentionDays, 200))
		return err
	})
}

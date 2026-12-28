// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	usageRows    = 10_000
	usageCSVRows = 200_000
)

// usageRow 是汇总后的一行。没有按它汇总的列是空的。
type usageRow struct {
	Time      time.Time `db:"t"`
	Key       string    `db:"key_id"`
	KeyName   string    `db:"key_name"`
	Service   string    `db:"service"`
	Project   string    `db:"project"`
	Person    string    `db:"person"`
	Target    string    `db:"target"`
	EndUser   string    `db:"end_user"`
	Requests  int64     `db:"requests"`
	In        int64     `db:"input_tokens"`
	Cached    int64     `db:"cached_tokens"`
	Out       int64     `db:"output_tokens"`
	Reasoning int64     `db:"reasoning_tokens"`
	Images    int64     `db:"images"`
	Cost      int64     `db:"cost"`
	Errors    int64     `db:"errors"`
	Rejected  int64     `db:"rejected"`
	Ttft      []int64   `db:"ttft"`
	Latency   []int64   `db:"latency"`
	Total     int       `db:"total"`
}

func (x *usageRow) view(by func(api.UsageGroup) bool) api.UsageRow {
	name, person := "", x.Person
	if by(api.UsageByKey) {
		name, person = keyTitle(cmp.Or(x.Key, oldPlaygroundID), x.KeyName, x.Person)
	}
	out := api.UsageRow{Time: x.Time, Key: x.Key, KeyName: name, User: person, Service: x.Service, Project: x.Project, Target: x.Target, EndUser: x.EndUser, Requests: x.Requests, InputTokens: x.In, CachedTokens: x.Cached,
		OutputTokens: x.Out, ReasoningTokens: x.Reasoning, Images: x.Images, Cost: wire.FromCost(x.Cost), Errors: x.Errors, Rejected: x.Rejected,
		TtftP50: quantile(x.Ttft, .5), TtftP95: quantile(x.Ttft, .95), LatencyP50: quantile(x.Latency, .5), LatencyP95: quantile(x.Latency, .95)}
	if x.EndUser == wire.OtherEndUsers {
		out.EndUser, out.Others = "", true
	}
	return out
}

// usageQuery 是整理好的查询条件。
type usageQuery struct {
	api.GetUsageParams
	limit int
}

func (q *usageQuery) by(g api.UsageGroup) bool { return slices.Contains(q.GroupBy, g) }

// byEndUser 判断要不要查最终用户的那张表。
func (q *usageQuery) byEndUser() bool { return q.by(api.UsageByEndUser) || q.EndUser != "" }

func readUsageQuery(ctx context.Context, p api.GetUsageParams) (*usageQuery, error) {
	q := &usageQuery{p, usageRows}
	if len(q.GroupBy) == 0 {
		q.GroupBy = []api.UsageGroup{api.UsageByKey, api.UsageByService, api.UsageByProject}
	}
	for _, g := range q.GroupBy {
		if !g.Valid() {
			return nil, invalid("groupBy 应为 key、service、project、user、target、endUser，用逗号隔开")
		}
	}
	q.EndUser = wire.EndUser(q.EndUser)
	if q.by(api.UsageByTarget) && plainUser(ctx) != nil {
		return nil, forbidden("使用者看不到部署，不能按部署汇总")
	}
	if q.Step == "" {
		if q.Step = api.Hour; q.byEndUser() {
			q.Step = api.Day
		}
	}
	switch {
	case !q.Step.Valid():
		return nil, invalid("step 应为 minute、hour、day 或 total")
	case q.byEndUser() && q.Step != api.Day && q.Step != api.Total:
		return nil, invalid("最终用户的用量按天记，step 应为 day 或 total")
	case q.byEndUser() && (q.by(api.UsageByUser) || q.by(api.UsageByTarget)):
		return nil, invalid("最终用户不能和使用人、部署一起汇总")
	}
	if q.Until.IsZero() {
		q.Until = time.Now().Add(time.Minute)
	}
	if q.Since.IsZero() {
		q.Since = q.Until.Add(-24 * time.Hour)
	}
	if q.Format == "csv" {
		q.limit = usageCSVRows
	} else if q.Limit > 0 {
		q.limit = min(q.Limit, usageRows)
	}
	return q, nil
}

// 用量表和最终用户的表共用的筛选。项目是请求当时的：密钥后来换了项目，历史还在原来的项目里。自己的总看得到。
const usageFilter = `($4='' OR key_id=$4) AND ($5='' OR service=$5) AND ($6::text[] IS NULL OR project=ANY($6) OR key_id=ANY($8)) AND ($9::text[] IS NULL OR key_id=ANY($9)) AND ($7='' OR project=$7)`

const usageSums = `sum(requests)::bigint AS requests, sum(input_tokens)::bigint AS input_tokens, sum(cached_tokens)::bigint AS cached_tokens, sum(output_tokens)::bigint AS output_tokens,
	sum(reasoning_tokens)::bigint AS reasoning_tokens, sum(images)::bigint AS images, sum(cost)::bigint AS cost, sum(errors)::bigint AS errors, sum(rejected)::bigint AS rejected`

// column 是汇总用的一列；没有按它汇总时是空的，这样各种汇总方式用同一条语句。
func (q *usageQuery) column(g api.UsageGroup, name string) string {
	if q.by(g) {
		return name
	}
	return "''::text AS " + name
}

func (q *usageQuery) order() string {
	if q.Step == api.Total {
		return ` ORDER BY g.input_tokens+g.output_tokens DESC, g.requests DESC, service, key_id, project, person, target, end_user LIMIT $11`
	}
	return ` ORDER BY t DESC, service, key_id, project, person, target, end_user LIMIT $11`
}

func (s *Server) usage(ctx context.Context, q *usageQuery) ([]usageRow, error) {
	own, err := s.keysOf(ctx, actor(ctx))
	if err != nil {
		return nil, err
	}
	of, err := s.keysOf(ctx, q.User)
	if err != nil {
		return nil, err
	}
	columns := strings.Join([]string{q.column(api.UsageByKey, "key_id"), q.column(api.UsageByService, "service"), q.column(api.UsageByProject, "project")}, ", ")
	args := []any{string(q.Step), q.Since, q.Until, q.Key, q.Service, managedScope(ctx), q.Project, own, of, s.zone().String(), q.limit}
	if q.byEndUser() {
		// 天按额度的时区分，和这段时间沾边的日子都算。
		return store.Many[usageRow](ctx, s.db, `WITH u AS (
				SELECT CASE WHEN $1='total' THEN date_trunc('day', $2::timestamptz, $10) ELSE day::timestamp AT TIME ZONE $10 END AS t, `+columns+`, `+q.column(api.UsageByEndUser, "end_user")+`, requests, input_tokens, cached_tokens, output_tokens, reasoning_tokens, images, cost, errors, rejected
				FROM end_user_days WHERE day>=($2::timestamptz AT TIME ZONE $10)::date AND day<=(($3::timestamptz-interval '1 microsecond') AT TIME ZONE $10)::date AND ($12='' OR end_user IN ($12, $13)) AND `+usageFilter+`),
			g AS (SELECT t, key_id, service, project, end_user, `+usageSums+` FROM u GROUP BY t, key_id, service, project, end_user)
			SELECT g.*, ''::text AS target, '{}'::bigint[] AS ttft, '{}'::bigint[] AS latency, coalesce(k.name,'') AS key_name, coalesce(k.person,'') AS person, (count(*) OVER())::int AS total FROM g LEFT JOIN api_keys k ON k.id=g.key_id`+q.order(),
			append(args, q.EndUser, wire.HashEndUser(s.endUserKey(), q.EndUser))...)
	}
	// 直方图逐桶相加：把每一行拆成 (桶号, 计数) 再汇总。who 是密钥的主人，按密钥汇总时带上。
	who := "''::text AS who"
	if q.by(api.UsageByKey) {
		who = "person AS who"
	}
	const group = `t, key_id, service, project, person, target`
	return store.Many[usageRow](ctx, s.db, `WITH u AS (
			SELECT CASE WHEN $1='total' THEN $2::timestamptz ELSE date_trunc($1, minute, $10) END AS t, `+columns+`, `+q.column(api.UsageByUser, "person")+`, `+who+`, `+q.column(api.UsageByTarget, "target")+`,
				requests, input_tokens, cached_tokens, output_tokens, reasoning_tokens, images, cost, errors, rejected, ttft_hist, latency_hist
			FROM usage_minutes WHERE minute>=$2 AND minute<$3 AND `+usageFilter+`),
		h AS (SELECT `+group+`, i, sum(a) AS a, sum(b) AS b FROM u, unnest(ttft_hist, latency_hist) WITH ORDINALITY AS x(a,b,i) GROUP BY `+group+`, i),
		hh AS (SELECT `+group+`, array_agg(a::bigint ORDER BY i) AS ttft, array_agg(b::bigint ORDER BY i) AS latency FROM h GROUP BY `+group+`),
		g AS (SELECT `+group+`, max(who) AS who, `+usageSums+` FROM u GROUP BY `+group+`)
		SELECT g.t, g.key_id, g.service, g.project, g.target, ''::text AS end_user, g.requests, g.input_tokens, g.cached_tokens, g.output_tokens, g.reasoning_tokens, g.images, g.cost, g.errors, g.rejected, hh.ttft, hh.latency,
			coalesce(k.name,'') AS key_name, coalesce(nullif(g.person,''), g.who) AS person, (count(*) OVER())::int AS total FROM g JOIN hh USING (`+group+`) LEFT JOIN api_keys k ON k.id=g.key_id`+q.order(), args...)
}

// GetUsage 按密钥、服务、项目、使用人、部署或最终用户，和时间汇总用量。
func (s *Server) GetUsage(w http.ResponseWriter, r *http.Request, p api.GetUsageParams) {
	q, err := readUsageQuery(r.Context(), p)
	if err != nil {
		writeError(w, r, err)
		return
	}
	rows, err := s.usage(r.Context(), q)
	if err == nil && q.Format == "csv" && len(rows) > 0 && rows[0].Total > len(rows) {
		err = invalid("一共 %d 行，一次最多导出 %d 行。请缩短时间范围，或选一个密钥、服务", rows[0].Total, usageCSVRows)
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	out, total := make([]api.UsageRow, len(rows)), 0
	for i := range rows {
		out[i], total = rows[i].view(q.by), rows[i].Total
	}
	if q.Format == "csv" {
		writeCSV(w, "usage.csv", usageLines(q, out, wire.Currency(s.globalSettings().Currency)))
		return
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	writeJSON(w, http.StatusOK, out)
}

// usageLines 是 CSV 的内容。部署和最终用户只在按它们汇总时才有；最终用户没有延迟；一行成本都没有时，不列成本。
func usageLines(q *usageQuery, rows []api.UsageRow, currency string) [][]string {
	ms := func(v float64) string { return strconv.FormatFloat(v, 'f', 0, 64) }
	n := func(v int64) string { return strconv.FormatInt(v, 10) }
	type column struct {
		title string
		value func(*api.UsageRow) string
	}
	all := []column{
		{"时间", func(x *api.UsageRow) string { return x.Time.Format(time.RFC3339) }}, {"项目", func(x *api.UsageRow) string { return x.Project }}, {"密钥", func(x *api.UsageRow) string { return x.Key }},
		{"密钥名称", func(x *api.UsageRow) string { return x.KeyName }}, {"使用人", func(x *api.UsageRow) string { return x.User }}, {"服务", func(x *api.UsageRow) string { return x.Service }},
	}
	if q.by(api.UsageByTarget) {
		all = append(all, column{"部署", func(x *api.UsageRow) string { return x.Target }})
	}
	if q.by(api.UsageByEndUser) {
		all = append(all, column{"最终用户", func(x *api.UsageRow) string {
			if x.Others {
				return fmt.Sprintf("其他（一天里超过 %d 个以后的）", endUserCap)
			}
			return x.EndUser
		}})
	}
	all = append(all, column{"请求数", func(x *api.UsageRow) string { return n(x.Requests) }}, column{"输入 token", func(x *api.UsageRow) string { return n(x.InputTokens) }},
		column{"缓存命中 token", func(x *api.UsageRow) string { return n(x.CachedTokens) }}, column{"输出 token", func(x *api.UsageRow) string { return n(x.OutputTokens) }},
		column{"推理 token", func(x *api.UsageRow) string { return n(x.ReasoningTokens) }}, column{"图片张数", func(x *api.UsageRow) string { return n(x.Images) }}, column{"错误数", func(x *api.UsageRow) string { return n(x.Errors) }}, column{"被拒绝", func(x *api.UsageRow) string { return n(x.Rejected) }})
	if slices.ContainsFunc(rows, func(x api.UsageRow) bool { return x.Cost > 0 }) {
		all = append(all, column{"成本（" + currency + "）", func(x *api.UsageRow) string { return strconv.FormatFloat(x.Cost, 'f', -1, 64) }})
	}
	if !q.byEndUser() {
		all = append(all, column{"首字延迟 P50(ms)", func(x *api.UsageRow) string { return ms(x.TtftP50) }}, column{"首字延迟 P95(ms)", func(x *api.UsageRow) string { return ms(x.TtftP95) }},
			column{"总延迟 P50(ms)", func(x *api.UsageRow) string { return ms(x.LatencyP50) }}, column{"总延迟 P95(ms)", func(x *api.UsageRow) string { return ms(x.LatencyP95) }})
	}
	lines := make([][]string, len(rows)+1)
	for i := range lines {
		for _, c := range all {
			if i == 0 {
				lines[0] = append(lines[0], c.title)
			} else {
				lines[i] = append(lines[i], c.value(&rows[i-1]))
			}
		}
	}
	return lines
}

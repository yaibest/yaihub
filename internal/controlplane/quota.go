// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"net/http"
	"slices"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// 额度见设计 17“额度”：项目、个人、密钥三层，都要够。

const (
	// maxQuota 是一份额度的上限，留够余量，加减都不会溢出。
	maxQuota = 1_000_000_000_000_000
	// maxCost 和 minCost 是成本额度的范围。太小的存成整数就是 0，会变成不限。
	maxCost = 1_000_000_000
	minCost = 0.000_001
)

// memberQuota 是单独给一个人定的额度。
type memberQuota struct {
	Project string    `db:"project"`
	User    string    `db:"user_name"`
	Quota   api.Quota `db:"quota"`
}

// checkQuota 检查一份额度。几个数都是 0 就是没有设，周期也不留。
func checkQuota(q *api.Quota) error {
	if q == nil {
		return nil
	}
	if min(q.Tokens, q.Requests, q.Images) < 0 || max(q.Tokens, q.Requests, q.Images) > maxQuota || q.Cost < 0 || q.Cost > maxCost {
		return invalid("额度不能是负数，也不能过大；0 表示不限")
	}
	if q.Cost > 0 && q.Cost < minCost {
		return invalid("成本额度太小了，至少是 %f", minCost)
	}
	if q.Tokens+q.Requests+q.Images == 0 && q.Cost == 0 {
		*q = api.Quota{}
		return nil
	}
	if !q.Period.Valid() {
		return invalid("额度要写明按天还是按月：period 应为 day 或 month")
	}
	return nil
}

func quotaPB(q api.Quota) *pb.GwQuota {
	if q == (api.Quota{}) {
		return nil
	}
	return &pb.GwQuota{Monthly: q.Period == api.QuotaMonth, Tokens: q.Tokens, Requests: q.Requests, Images: q.Images, Cost: wire.ToCost(q.Cost)}
}

func (s *Server) zone() *time.Location { return wire.Zone(s.globalSettings().TimeZone) }

// spent 从账本里读出一些对象在现在这个周期的已用量。
func (s *Server) spent(ctx context.Context, subjects []string) (map[string]quotaUse, error) {
	out := map[string]quotaUse{}
	if len(subjects) == 0 {
		return out, nil
	}
	day := time.Now().In(s.zone()).Format(time.DateOnly)
	rows, err := store.Many[quotaRow](ctx, s.db, `SELECT * FROM quota_usage WHERE (period='day' AND start=$1::date OR period='month' AND start=date_trunc('month', $1::date)) AND subject=ANY($2)`, day, subjects)
	for i := range rows {
		k := rows[i].Subject
		out[k] = out[k].roll(day).put(&rows[i])
	}
	return out, err
}

// quotaView 是给人看的已用量；没有设额度时为空。
func (s *Server) quotaView(q api.Quota, u quotaUse) *api.QuotaUsed {
	if q == (api.Quota{}) {
		return nil
	}
	monthly := q.Period == api.QuotaMonth
	n := u.of(monthly)
	return &api.QuotaUsed{Tokens: n[wire.InTokens], Requests: n[wire.InRequests], Images: n[wire.InImages], Cost: wire.FromCost(n[wire.InCost]), ResetsAt: wire.NextPeriod(time.Now().In(s.zone()), monthly)}
}

// SetPersonQuota 定一个项目里每个人的默认额度。
func (s *Server) SetPersonQuota(w http.ResponseWriter, r *http.Request, name string) {
	out, err := func() (api.Project, error) {
		var in api.Quota
		if err := readJSON(w, r, &in); err != nil {
			return api.Project{}, err
		}
		ctx := r.Context()
		auditOf(ctx).object = "project/" + name
		if err := checkQuota(&in); err != nil {
			return api.Project{}, err
		}
		tag, err := s.db.Exec(ctx, `UPDATE projects SET person_quota=$2, version=version+1, updated_at=now() WHERE name=$1`, name, store.JSON(in))
		if err != nil {
			return api.Project{}, err
		}
		if tag.RowsAffected() == 0 {
			return api.Project{}, notFound("项目", name)
		}
		auditOf(ctx).detail = "每个人的默认额度改为：" + quotaText(in)
		s.emit(ctx, api.LevelInfo, "project/"+name, "ProjectUpdated", auditOf(ctx).detail)
		s.wake()
		return s.projectView(ctx, name)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// SetMyApiKeyQuota 改自己一把密钥的额度。
func (s *Server) SetMyApiKeyQuota(w http.ResponseWriter, r *http.Request, id string) { //nolint:revive // 名字由规范生成
	out, err := func() (api.ApiKey, error) {
		var in api.Quota
		if err := readJSON(w, r, &in); err != nil {
			return api.ApiKey{}, err
		}
		ctx := r.Context()
		auditOf(ctx).object = "api-key/" + id
		if err := checkQuota(&in); err != nil {
			return api.ApiKey{}, err
		}
		tag, err := s.db.Exec(ctx, `UPDATE api_keys SET quota=$3, version=version+1 WHERE id=$1 AND person=$2 AND NOT revoked`, id, actor(ctx), store.JSON(in))
		if err != nil {
			return api.ApiKey{}, err
		}
		if tag.RowsAffected() == 0 {
			return api.ApiKey{}, notFound("个人密钥", id)
		}
		auditOf(ctx).detail = "额度改为：" + quotaText(in)
		s.emit(ctx, api.LevelInfo, "api-key/"+id, "ApiKeyUpdated", auditOf(ctx).detail)
		s.wake()
		return s.keyView(ctx, id)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// GetMyUsage 列出自己受哪些额度管，各用了多少。
func (s *Server) GetMyUsage(w http.ResponseWriter, r *http.Request) {
	out, err := s.myQuotas(r.Context())
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) myQuotas(ctx context.Context) ([]api.MyQuota, error) {
	me := auditOf(ctx).user
	keys, err := store.Many[apiKey](ctx, s.db, s.keyQuery()+` WHERE k.person=$1 AND NOT k.revoked ORDER BY k.created_at DESC`, me.Name)
	if err != nil {
		return nil, err
	}
	projects := slices.Clone(me.Projects)
	for i := range keys {
		projects = append(projects, keys[i].Project)
	}
	type row struct {
		Name   string     `db:"name"`
		Quota  api.Quota  `db:"quota"`
		Person api.Quota  `db:"person_quota"`
		Own    *api.Quota `db:"own"`
	}
	ps, err := store.Many[row](ctx, s.db, `SELECT p.name, p.quota, p.person_quota, x.quota AS own FROM projects p LEFT JOIN member_settings x ON x.project=p.name AND x.user_name=$2 WHERE p.name=ANY($1) ORDER BY p.name`, nonNil(projects), me.Name)
	if err != nil {
		return nil, err
	}
	out, subjects := []api.MyQuota{}, []string{}
	add := func(q api.MyQuota, subject string) {
		if q.Quota != (api.Quota{}) {
			out, subjects = append(out, q), append(subjects, subject)
		}
	}
	for _, p := range ps {
		if p.Own != nil {
			p.Person = *p.Own
		}
		add(api.MyQuota{Layer: api.QuotaPerson, Project: p.Name, Quota: p.Person}, wire.PersonSubject(p.Name, me.Name))
		add(api.MyQuota{Layer: api.QuotaProject, Project: p.Name, Quota: p.Quota}, wire.ProjectSubject(p.Name))
	}
	for i := range keys {
		k := &keys[i]
		add(api.MyQuota{Layer: api.QuotaKey, Project: k.Project, Key: k.ID, KeyName: k.Name, Quota: k.Quota}, wire.KeySubject(k.ID))
	}
	used, err := s.spent(ctx, subjects)
	for i := range out {
		out[i].Used = *s.quotaView(out[i].Quota, used[subjects[i]])
	}
	return out, err
}

// quotaText 把一份额度写成一句话，用在审计日志和事件里。
func quotaText(q api.Quota) string {
	if q == (api.Quota{}) {
		return "不限"
	}
	out := map[api.QuotaPeriod]string{api.QuotaDay: "每天", api.QuotaMonth: "每月"}[q.Period]
	for _, x := range []struct {
		n    int64
		unit string
	}{{q.Tokens, " token"}, {q.Requests, " 个请求"}, {q.Images, " 张图片"}} {
		if x.n > 0 {
			out += " " + thousands(x.n) + x.unit
		}
	}
	if q.Cost > 0 {
		out += " 成本 " + wire.CostText(wire.ToCost(q.Cost))
	}
	return out
}

// thousands 给大数加上分隔，免得数错位数。
func thousands(n int64) string {
	s := []byte{}
	for i := 0; n > 0 || i == 0; i++ {
		if i > 0 && i%3 == 0 {
			s = append(s, ',')
		}
		s = append(s, byte('0'+n%10))
		n /= 10
	}
	slices.Reverse(s)
	return string(s)
}

// ---------- 网关列表 ----------

// loadAway 读出上一任留下的、还没有正常退出的网关。它们还没有连到这个实例。
func (s *Server) loadAway(ctx context.Context) (map[string]*awayGateway, error) {
	type row struct {
		ID     string                `db:"id"`
		Since  *time.Time            `db:"away_since"`
		Shares map[string]quotaShare `db:"shares"`
	}
	rows, err := store.Many[row](ctx, s.db, `SELECT id, away_since, shares FROM gateways WHERE farewell`)
	out := map[string]*awayGateway{}
	for _, r := range rows {
		a := &awayGateway{since: time.Now()}
		if r.Since != nil { // 上一任在的时候就断开了
			if a.since, a.shares = *r.Since, r.Shares; a.shares == nil {
				a.shares = map[string]quotaShare{}
			}
		}
		out[r.ID] = a
	}
	return out, err
}

// ListGateways 列出连着的网关，和断开了但还替它留着的。
func (s *Server) ListGateways(w http.ResponseWriter, r *http.Request) {
	out, err := s.gatewayViews(r.Context())
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) gatewayViews(ctx context.Context) ([]api.Gateway, error) {
	type row struct {
		ID        string   `db:"id"`
		Version   string   `db:"version"`
		Pool      string   `db:"pool"`
		Addresses []string `db:"addresses"`
	}
	gone, on := s.gateways.ledger.gone(), map[string]bool{}
	s.gateways.mu.Lock()
	for id := range s.gateways.conns {
		on[id] = true
	}
	s.gateways.mu.Unlock()
	rows, err := store.Many[row](ctx, s.db, `SELECT id, version, pool, addresses FROM gateways ORDER BY id`)
	out := []api.Gateway{}
	for _, x := range rows {
		since, away := gone[x.ID]
		if !on[x.ID] && !away {
			continue // 正常退出了
		}
		v := api.Gateway{Id: x.ID, Version: x.Version, Pool: x.Pool, Addresses: x.Addresses, Online: on[x.ID]}
		if !v.Online {
			v.AwaySince = &since
		}
		out = append(out, v)
	}
	return out, err
}

// RemoveGateway 移除不会再回来的网关。
func (s *Server) RemoveGateway(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	auditOf(ctx).object, auditOf(ctx).detail = "gateway/"+id, "移除网关"
	err := func() error {
		s.gateways.mu.Lock()
		_, on := s.gateways.conns[id]
		s.gateways.mu.Unlock()
		if on {
			return conflict("网关 %s 还连着。先停掉它，正常退出的网关会自动从这里消失", id)
		}
		tag, err := s.db.Exec(ctx, `DELETE FROM gateways WHERE id=$1`, id)
		if err == nil && tag.RowsAffected() == 0 {
			err = notFound("网关", id)
		}
		return err
	}()
	if err == nil {
		s.gateways.ledger.settled(id)
		s.gateways.ledger.hurry()
		s.wake()
		s.emit(ctx, api.LevelInfo, "gateway/"+id, "GatewayRemoved", "移除了网关 "+id+"，不再替它留着限流和额度")
	}
	noContent(w, r, err)
}

// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// 外部来源：别人的模型服务，规则见设计 17“外部来源”。只有管理员能建和放行。
// 能不能发由网关在每个请求上判断；这里保存时先查一遍，写错了早点知道。

const maxExternalModels = 200

type externalProvider struct {
	Name      string                   `db:"name"`
	Version   int64                    `db:"version"`
	Spec      api.ExternalProviderSpec `db:"spec"`
	CreatedAt time.Time                `db:"created_at"`
	UpdatedAt time.Time                `db:"updated_at"`
}

func getExternals(ctx context.Context, q store.Querier) (map[string]*externalProvider, error) {
	rows, err := store.Many[externalProvider](ctx, q, `SELECT * FROM external_providers ORDER BY name`)
	out := make(map[string]*externalProvider, len(rows))
	for i := range rows {
		out[rows[i].Name] = &rows[i]
	}
	return out, err
}

// externalQuota 是月上限写成额度的样子，和额度用同一本账。
func externalQuota(l api.ExternalLimit) api.Quota {
	if l == (api.ExternalLimit{}) {
		return api.Quota{}
	}
	return api.Quota{Period: api.QuotaMonth, Tokens: l.Tokens, Requests: l.Requests, Cost: l.Cost}
}

func (p *externalProvider) exhausted(u quotaUse) bool {
	limit, used := wire.QuotaLimit(quotaPB(externalQuota(p.Spec.MonthlyLimit))), u.month
	for i := range limit {
		if limit[i] > 0 && used[i] >= limit[i] {
			return true
		}
	}
	return false
}

// externalUse 是每个外部来源这个月用了多少。
func (s *Server) externalUse(ctx context.Context, es map[string]*externalProvider) (map[string]quotaUse, error) {
	var subjects []string
	for name := range es {
		subjects = append(subjects, wire.ExternalTarget(name))
	}
	return s.spent(ctx, subjects)
}

// ---------- 检查 ----------

func checkExternal(ctx context.Context, q store.Querier, name string, sp *api.ExternalProviderSpec) error {
	if !objectRe.MatchString(name) {
		return invalid("外部来源的%s", objectRule)
	}
	sp.BaseUrl = strings.TrimRight(strings.TrimSpace(sp.BaseUrl), "/")
	u, err := url.Parse(sp.BaseUrl)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return invalid("baseUrl 应为 https:// 开头的地址，例如 https://dashscope.aliyuncs.com/compatible-mode/v1")
	}
	if u.Scheme != "https" {
		return invalid("外部来源只支持 https：%s", sp.BaseUrl)
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.EscapedPath() != u.Path || u.Path != "" && path.Clean(u.Path) != u.Path {
		return invalid("baseUrl 只写主机和路径，不能带账号、? 后面的参数和编码过的字符；密钥放在凭据里")
	}
	if !sp.Format.Valid() {
		return invalid("format 应为 openai 或 anthropic")
	}
	if sp.Secret == "" {
		return invalid("请填写 secret：先建一个凭据，把对方给的密钥放进去")
	}
	sec, err := store.One[secret](ctx, q, `SELECT * FROM secrets WHERE name=$1`, sp.Secret)
	if err != nil {
		return orNotFound(err, "凭据", sp.Secret)
	}
	if sec.Type != api.SecretToken && sec.Type != api.SecretOpaque {
		return invalid("凭据 %s 的类型是 %s，这里需要 token 或 opaque", sp.Secret, sec.Type)
	}
	if len(sp.Models) == 0 || len(sp.Models) > maxExternalModels {
		return invalid("models 要写明能用哪些模型，1–%d 个", maxExternalModels)
	}
	for i, m := range sp.Models {
		if m == "" || len(m) > 200 || strings.ContainsFunc(m, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }) {
			return invalid("模型名不能为空，不能包含空格，最长 200 个字符：%q", m)
		}
		if slices.Contains(sp.Models[:i], m) {
			return invalid("模型 %s 重复出现", m)
		}
	}
	sp.Projects = slices.Compact(slices.Sorted(slices.Values(sp.Projects)))
	if err := checkNames(ctx, q, "项目", "projects", sp.Projects); err != nil {
		return err
	}
	quota := externalQuota(sp.MonthlyLimit)
	if err := checkQuota(&quota); err != nil {
		return err
	}
	for _, m := range slices.Sorted(maps.Keys(sp.Prices)) {
		p := sp.Prices[m]
		if !slices.Contains(sp.Models, m) {
			return invalid("prices 里的模型 %s 不在 models 里", m)
		}
		if err := checkPrice(&p); err != nil {
			return err
		}
	}
	return nil
}

// checkTarget 检查一个目标的写法：部署和外部来源写一个。
func checkTarget(t api.ServiceTarget) error {
	switch {
	case (t.Deployment == "") == (t.External == ""):
		return invalid("每个目标要写 deployment 或 external，写一个")
	case t.External != "" && t.Model == "":
		return invalid("用外部来源 %s 时，要写明用哪个 model", t.External)
	case t.External != "" && t.Adapter != "":
		return invalid("外部来源 %s 没有适配器，请去掉 adapter", t.External)
	case t.Deployment != "" && (t.Model != "" || t.OnOverload):
		return invalid("model 和 onOverload 只用在外部来源上，部署 %s 不用写", t.Deployment)
	}
	return nil
}

// checkOutside 检查服务用的外部来源：有这个模型，也放行了服务所在的项目。kept 表示服务原来就用着它，不再看放行。
func checkOutside(t api.ServiceTarget, project string, known map[string]*externalProvider, kept bool) error {
	p := known[t.External]
	if p == nil {
		return notFound("外部来源", t.External)
	}
	if !kept && !slices.Contains(p.Spec.Projects, project) {
		return invalid("外部来源 %s 没有放行项目 %s。请管理员先在“系统设置 → 外部来源”里放行", t.External, project)
	}
	if !slices.Contains(p.Spec.Models, t.Model) {
		return invalid("外部来源 %s 里没有模型 %s，可以用的是 %s", t.External, t.Model, strings.Join(p.Spec.Models, "、"))
	}
	return nil
}

// targetKey 是目标在网关、用量和响应头里的名字。
func targetKey(t api.ServiceTarget) string {
	if t.External != "" {
		return wire.ExternalTarget(t.External)
	}
	return t.Deployment
}

func targetPB(t api.ServiceTarget) *pb.GwTarget {
	return &pb.GwTarget{Deployment: targetKey(t), Weight: int32(t.Weight), Adapter: t.Adapter + t.Model, OnOverload: t.OnOverload} //nolint:gosec // 权重已校验上限；适配器和模型只会写一个
}

// outsideServices 列出每个外部来源被哪些服务用着，和用了哪些模型。
func outsideServices(svcs []service) map[string]map[string][]string {
	out := map[string]map[string][]string{}
	for _, v := range svcs {
		for _, t := range targetsOf(&v.Spec) {
			if t.External == "" {
				continue
			}
			if out[t.External] == nil {
				out[t.External] = map[string][]string{}
			}
			if names := out[t.External][t.Model]; !slices.Contains(names, v.Name) {
				out[t.External][t.Model] = append(names, v.Name)
			}
		}
	}
	return out
}

func usersOf(models map[string][]string) []string {
	out := []string{}
	for _, names := range models {
		out = append(out, names...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// snapshotExternals 生成网关要的外部来源，只给有服务在用的：凭据少一处是一处。
func (s *Server) snapshotExternals(ctx context.Context, svcs []service) ([]*pb.GwExternal, error) {
	used := outsideServices(svcs)
	if len(used) == 0 {
		return nil, nil
	}
	es, err := getExternals(ctx, s.db)
	if err != nil {
		return nil, err
	}
	var out []*pb.GwExternal
	for _, name := range slices.Sorted(maps.Keys(used)) {
		p := es[name]
		if p == nil {
			continue
		}
		_, key, err := s.openSecret(ctx, s.db, p.Spec.Secret)
		if err != nil { // 不能因为它一个，让别的改动都发不下去
			slog.Error("读不出外部来源的凭据，先不用它", "external", name, "err", err)
			continue
		}
		g := &pb.GwExternal{Name: name, BaseUrl: p.Spec.BaseUrl, Key: strings.TrimSpace(key), Format: string(p.Spec.Format), Models: p.Spec.Models, Projects: p.Spec.Projects, Limit: quotaPB(externalQuota(p.Spec.MonthlyLimit))}
		for m, price := range p.Spec.Prices {
			if x := pricePB(&price); x != nil {
				if g.Prices == nil {
					g.Prices = map[string]*pb.GwPrice{}
				}
				g.Prices[m] = x
			}
		}
		out = append(out, g)
	}
	return out, nil
}

// egress 是网关连外部来源时用的代理和内部 CA，和控制面访问外网用的一样。
func (s *Server) egress(ctx context.Context) *pb.GwEgress {
	ca, err := s.internalCA(ctx)
	if err != nil {
		slog.Error("读不出内部 CA，网关连外部来源时先不用它", "err", err)
		ca = ""
	}
	env := s.globalSettings().Env
	return &pb.GwEgress{HttpsProxy: env.HttpsProxy, NoProxy: env.NoProxy, Ca: ca}
}

// keepExternals 只留下还有服务在用的外部来源。
func keepExternals(snap *pb.GatewaySnapshot) {
	used := map[string]bool{}
	for _, v := range snap.Services {
		for _, t := range slices.Concat(v.Targets, v.Fallback) {
			used[t.Deployment] = true
		}
	}
	snap.Externals = slices.DeleteFunc(snap.Externals, func(e *pb.GwExternal) bool { return !used[wire.ExternalTarget(e.Name)] })
	if len(snap.Externals) == 0 && snap.Tracing == nil {
		snap.Egress = nil
	}
}

// failing 列出最近一次请求失败了的外部来源。平台不探测，所以要等下一个请求成功了才知道好了。
func (h *gatewayHub) failing() map[string]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]bool{}
	for _, c := range h.conns {
		c.mu.Lock()
		for _, id := range c.ejected {
			if name, ok := wire.External(id); ok {
				out[name] = true
			}
		}
		c.mu.Unlock()
	}
	return out
}

// ---------- 接口 ----------

func (s *Server) externalViews(ctx context.Context, name string) ([]api.ExternalProvider, error) {
	es, err := getExternals(ctx, s.db)
	if err != nil {
		return nil, err
	}
	svcs, err := store.Many[service](ctx, s.db, `SELECT * FROM services WHERE $1::text[] IS NULL OR project=ANY($1) ORDER BY name`, scopeOf(ctx))
	if err != nil {
		return nil, err
	}
	use, err := s.externalUse(ctx, es)
	if err != nil {
		return nil, err
	}
	users, failing, scope := outsideServices(svcs), s.gateways.failing(), scopeOf(ctx)
	out := []api.ExternalProvider{}
	for _, k := range slices.Sorted(maps.Keys(es)) {
		p := es[k]
		if name != "" && name != k {
			continue
		}
		if p.Spec.Projects = nonNil(p.Spec.Projects); scope != nil { // 别的项目放没放行，不用知道
			p.Spec.Projects = slices.DeleteFunc(p.Spec.Projects, func(x string) bool { return !slices.Contains(scope, x) })
			if len(p.Spec.Projects) == 0 {
				continue
			}
		}
		u := use[wire.ExternalTarget(k)]
		x := api.ExternalProvider{Name: k, Version: p.Version, Spec: p.Spec, Services: usersOf(users[k]), State: api.ExternalAvailable, Used: *s.quotaView(api.Quota{Period: api.QuotaMonth, Tokens: 1}, u), CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt}
		switch {
		case p.exhausted(u):
			x.State = api.ExternalExhausted
		case failing[k]:
			x.State = api.ExternalFailing
		}
		out = append(out, x)
	}
	if name != "" && len(out) == 0 {
		return nil, notFound("外部来源", name)
	}
	return out, nil
}

func (s *Server) externalView(ctx context.Context, name string) (api.ExternalProvider, error) {
	vs, err := s.externalViews(ctx, name)
	if err != nil {
		return api.ExternalProvider{}, err
	}
	return vs[0], nil
}

// saveExternal 写入外部来源，返回改了什么；没有变化时为空。
func (s *Server) saveExternal(ctx context.Context, tx pgx.Tx, in *api.ExternalProviderInput, create bool) (string, error) {
	if err := checkExternal(ctx, tx, in.Name, &in.Spec); err != nil {
		return "", err
	}
	old, err := store.One[externalProvider](ctx, tx, `SELECT * FROM external_providers WHERE name=$1 FOR UPDATE`, in.Name)
	exists := err == nil
	switch {
	case !exists && !errors.Is(err, store.ErrNotFound):
		return "", err
	case !exists && !create:
		return "", notFound("外部来源", in.Name)
	case exists && create:
		return "", conflict("外部来源 %s 已存在", in.Name)
	case exists && in.Version > 0 && in.Version != old.Version:
		return "", staleVersion("外部来源", in.Name)
	}
	text := "创建了外部来源，地址 " + in.Spec.BaseUrl
	if exists {
		if len(diffFields(old.Spec, in.Spec)) == 0 {
			return "", nil
		}
		svcs, err := store.Many[service](ctx, tx, `SELECT * FROM services ORDER BY name`)
		if err != nil {
			return "", err
		}
		for m, names := range outsideServices(svcs)[in.Name] {
			if !slices.Contains(in.Spec.Models, m) {
				return "", conflict("服务 %s 还在用模型 %s，请先改服务", strings.Join(names, "、"), m)
			}
		}
		was, now := old.Spec, in.Spec
		was.Projects, now.Projects = nil, nil
		text = changeSummary(diffFields(was, now))
	}
	text += approvals(old.Spec.Projects, in.Spec.Projects)
	_, err = tx.Exec(ctx, `INSERT INTO external_providers (name, spec) VALUES ($1,$2) ON CONFLICT (name) DO UPDATE SET spec=excluded.spec, version=external_providers.version+1, updated_at=now()`, in.Name, store.JSON(in.Spec))
	return strings.TrimPrefix(text, "；"), err
}

// approvals 写明放行和收回了哪些项目。
func approvals(was, now []string) (out string) {
	without := func(a, b []string) []string {
		return slices.DeleteFunc(slices.Clone(a), func(x string) bool { return slices.Contains(b, x) })
	}
	if add := without(now, was); len(add) > 0 {
		out += "；放行了项目 " + strings.Join(add, "、")
	}
	if gone := without(was, now); len(gone) > 0 {
		out += "；不再放行项目 " + strings.Join(gone, "、")
	}
	return out
}

func (s *Server) emitExternal(ctx context.Context, name, text string, create bool) {
	reason := "ExternalUpdated"
	if create {
		reason = "ExternalCreated"
	}
	s.emit(ctx, api.LevelInfo, wire.ExternalTarget(name), reason, text)
}

func (s *Server) putExternal(w http.ResponseWriter, r *http.Request, name string, create bool) (api.ExternalProvider, error) {
	var in api.ExternalProviderInput
	if err := readJSON(w, r, &in); err != nil {
		return api.ExternalProvider{}, err
	}
	if name != "" {
		in.Name = name
	}
	ctx := r.Context()
	auditOf(ctx).object = wire.ExternalTarget(in.Name)
	if !create && in.Version == 0 {
		return api.ExternalProvider{}, invalid("更新时要带上 version")
	}
	var text string
	err := s.locked(ctx, func(tx pgx.Tx) (err error) {
		text, err = s.saveExternal(ctx, tx, &in, create)
		return err
	})
	if err != nil {
		return api.ExternalProvider{}, err
	}
	if text != "" {
		auditOf(ctx).detail = text
		s.emitExternal(ctx, in.Name, text, create)
		s.wake()
	}
	return s.externalView(ctx, in.Name)
}

// ListExternalProviders 列出外部来源。
func (s *Server) ListExternalProviders(w http.ResponseWriter, r *http.Request) {
	out, err := s.externalViews(r.Context(), "")
	reply(w, r, http.StatusOK, out, err)
}

// GetExternalProvider 返回一个外部来源。
func (s *Server) GetExternalProvider(w http.ResponseWriter, r *http.Request, name string) {
	out, err := s.externalView(r.Context(), name)
	reply(w, r, http.StatusOK, out, err)
}

// CreateExternalProvider 新建外部来源。
func (s *Server) CreateExternalProvider(w http.ResponseWriter, r *http.Request) {
	out, err := s.putExternal(w, r, "", true)
	reply(w, r, http.StatusCreated, out, err)
}

// UpdateExternalProvider 修改外部来源。收回放行马上生效，不看还有没有服务在用。
func (s *Server) UpdateExternalProvider(w http.ResponseWriter, r *http.Request, name string) {
	out, err := s.putExternal(w, r, name, false)
	reply(w, r, http.StatusOK, out, err)
}

// DeleteExternalProvider 删除外部来源。还有服务在用时拒绝。
func (s *Server) DeleteExternalProvider(w http.ResponseWriter, r *http.Request, name string) {
	ctx, object := r.Context(), wire.ExternalTarget(name)
	auditOf(ctx).object = object
	err := s.locked(ctx, func(tx pgx.Tx) error {
		svcs, err := store.Many[service](ctx, tx, `SELECT * FROM services ORDER BY name`)
		if err != nil {
			return err
		}
		if names := usersOf(outsideServices(svcs)[name]); len(names) > 0 {
			return conflict("服务 %s 还在用外部来源 %s，请先改服务。只想马上停掉的话，把放行的项目都去掉就行", strings.Join(names, "、"), name)
		}
		tag, err := tx.Exec(ctx, `DELETE FROM external_providers WHERE name=$1`, name)
		if err == nil && tag.RowsAffected() == 0 {
			return notFound("外部来源", name)
		}
		if err == nil { // 以后建同名的，这个月的用量从头算
			_, err = tx.Exec(ctx, `DELETE FROM quota_usage WHERE subject=$1`, object)
		}
		return err
	})
	if err == nil {
		s.emit(ctx, api.LevelInfo, object, "ExternalDeleted", "删除了外部来源")
		s.wake()
	}
	noContent(w, r, err)
}

// dropApproval 在删除项目时收回放行：以后建同名的项目，不能一来就能把数据发出去。
func dropApproval(ctx context.Context, tx pgx.Tx, project string) error {
	_, err := tx.Exec(ctx, `UPDATE external_providers SET spec=jsonb_set(spec, '{projects}', (spec->'projects')-$1::text), version=version+1, updated_at=now() WHERE spec->'projects' ? $1`, project)
	return err
}

// externalAttention 是总览里要管理员处理的外部来源。
func (s *Server) externalAttention(ctx context.Context, add func(level api.Level, object, title, message string, since time.Time)) error {
	vs, err := s.externalViews(ctx, "")
	for _, v := range vs {
		if len(v.Services) == 0 {
			continue
		}
		users := "用着它的服务有 " + strings.Join(v.Services, "、")
		switch v.State {
		case api.ExternalExhausted:
			add(api.LevelWarn, wire.ExternalTarget(v.Name), "外部来源 "+v.Name+" 这个月的上限用完了", fmt.Sprintf("请求不再发给它，%s 恢复。%s", v.Used.ResetsAt.In(s.zone()).Format("2006-01-02 15:04"), users), time.Time{})
		case api.ExternalFailing:
			add(api.LevelWarn, wire.ExternalTarget(v.Name), "外部来源 "+v.Name+" 最近一次请求失败了", "请求先转给了别的目标。平台不主动探测，下一个请求成功后就好了。"+users, time.Time{})
		case api.ExternalAvailable:
		}
	}
	return err
}

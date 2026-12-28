// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

type engineVersion struct {
	Engine    string                `db:"engine"`
	Name      string                `db:"name"`
	Version   int64                 `db:"version"`
	Builtin   bool                  `db:"builtin"`
	YAML      string                `db:"yaml"`
	Spec      api.EngineVersionSpec `db:"spec"`
	CreatedAt time.Time             `db:"created_at"`
}

func (e *engineVersion) view() api.EngineVersion {
	return api.EngineVersion{Engine: e.Engine, Name: e.Name, Version: e.Version, Builtin: e.Builtin, Yaml: e.YAML, Spec: e.Spec, CreatedAt: e.CreatedAt}
}

// putEngineVersion 写入一份引擎版本，引擎不存在时一并创建。
func putEngineVersion(ctx context.Context, tx pgx.Tx, ev *api.EngineVersionSpec, text string, builtin bool) error {
	title := ev.Title
	if title == "" {
		title = ev.Engine
	}
	if _, err := tx.Exec(ctx, `INSERT INTO engines (name, title, description) VALUES ($1,$2,$3) ON CONFLICT (name) DO UPDATE SET
		title=CASE WHEN $4 THEN excluded.title ELSE engines.title END, description=CASE WHEN $4 THEN excluded.description ELSE engines.description END`, ev.Engine, title, ev.Description, builtin); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO engine_versions (engine, name, builtin, yaml, spec) VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (engine, name) DO UPDATE SET yaml=excluded.yaml, spec=excluded.spec, builtin=excluded.builtin, version=engine_versions.version+1
		WHERE engine_versions.yaml<>excluded.yaml OR engine_versions.builtin<>excluded.builtin`, ev.Engine, ev.Name, builtin, text, *ev)
	return err
}

// ListEngines 列出引擎。
func (s *Server) ListEngines(w http.ResponseWriter, r *http.Request) {
	type row struct {
		Name        string   `db:"name"`
		Title       string   `db:"title"`
		Description string   `db:"description"`
		Versions    []string `db:"versions"`
	}
	rows, err := store.Many[row](r.Context(), s.db, `SELECT e.*, coalesce((SELECT array_agg(v.name ORDER BY v.created_at DESC, v.name DESC) FROM engine_versions v WHERE v.engine=e.name), '{}') AS versions FROM engines e ORDER BY e.name`)
	out := make([]api.Engine, len(rows))
	for i, e := range rows {
		out[i] = api.Engine{Name: e.Name, Title: e.Title, Description: e.Description, Versions: e.Versions}
	}
	reply(w, r, http.StatusOK, out, err)
}

// ListEngineVersions 列出某个引擎的版本。
func (s *Server) ListEngineVersions(w http.ResponseWriter, r *http.Request, engine string) {
	vs, err := store.Many[engineVersion](r.Context(), s.db, `SELECT * FROM engine_versions WHERE engine=$1 ORDER BY created_at DESC, name DESC`, engine)
	out := make([]api.EngineVersion, len(vs))
	for i := range vs {
		out[i] = vs[i].view()
	}
	reply(w, r, http.StatusOK, out, err)
}

// GetEngineVersion 返回一份引擎版本。
func (s *Server) GetEngineVersion(w http.ResponseWriter, r *http.Request, engine, version string) {
	e, err := getEngineVersion(r.Context(), s.db, engine, version)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, e.view())
}

func (s *Server) saveEngineVersion(ctx context.Context, tx pgx.Tx, ev *api.EngineVersionSpec, text string, create bool, expect int64) error {
	old, err := getEngineVersion(ctx, tx, ev.Engine, ev.Name)
	if err == nil {
		switch {
		case create:
			return conflict("引擎版本 %s %s 已存在，请换一个名字", ev.Engine, ev.Name)
		case old.Builtin && old.YAML != text:
			return conflict("内置引擎版本不能修改；请以它为模板新增一个版本")
		case expect > 0 && old.Version != expect:
			return staleVersion("引擎版本", ev.Engine+" "+ev.Name)
		}
	} else if !create {
		return err
	}
	return putEngineVersion(ctx, tx, ev, text, old != nil && old.Builtin)
}

func (s *Server) putEngine(w http.ResponseWriter, r *http.Request, engine, version string, create bool) (api.EngineVersion, error) {
	var in api.EngineVersionInput
	if err := readJSON(w, r, &in); err != nil {
		return api.EngineVersion{}, err
	}
	ev, err := catalog.ParseEngineVersion([]byte(in.Yaml))
	if err != nil {
		return api.EngineVersion{}, invalid("引擎版本配置有误：%v", err)
	}
	if ev.Engine != engine || (version != "" && ev.Name != version) {
		return api.EngineVersion{}, invalid("YAML 里的 engine、name 与地址不一致")
	}
	ctx := r.Context()
	obj := "engine/" + engine + "/" + ev.Name
	auditOf(ctx).object = obj
	if err := s.locked(ctx, func(tx pgx.Tx) error {
		return s.saveEngineVersion(ctx, tx, ev, in.Yaml, create, in.Version)
	}); err != nil {
		return api.EngineVersion{}, err
	}
	msg := "修改了引擎版本；已有部署不受影响，下次修改部署时生效"
	if create {
		msg = "新增了引擎版本"
	}
	s.emit(ctx, api.LevelInfo, obj, "EngineVersionSaved", msg)
	e, err := getEngineVersion(ctx, s.db, engine, ev.Name)
	if err != nil {
		return api.EngineVersion{}, err
	}
	return e.view(), nil
}

// CreateEngineVersion 新增引擎版本。
func (s *Server) CreateEngineVersion(w http.ResponseWriter, r *http.Request, engine string) {
	out, err := s.putEngine(w, r, engine, "", true)
	reply(w, r, http.StatusCreated, out, err)
}

// UpdateEngineVersion 修改引擎版本。
func (s *Server) UpdateEngineVersion(w http.ResponseWriter, r *http.Request, engine, version string) {
	out, err := s.putEngine(w, r, engine, version, false)
	reply(w, r, http.StatusOK, out, err)
}

// DeleteEngineVersion 删除自定义引擎版本。
func (s *Server) DeleteEngineVersion(w http.ResponseWriter, r *http.Request, engine, version string) {
	ctx := r.Context()
	obj := "engine/" + engine + "/" + version
	auditOf(ctx).object = obj
	err := s.locked(ctx, func(tx pgx.Tx) error {
		e, err := getEngineVersion(ctx, tx, engine, version)
		if err != nil {
			return err
		}
		if e.Builtin {
			return conflict("内置引擎版本不能删除")
		}
		var used []string
		if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(d.name), '{}') FROM deployments d JOIN revisions v ON v.deployment=d.name AND v.number=d.revision WHERE v.spec->>'engine'=$1 AND v.spec->>'engineVersion'=$2`, engine, version).Scan(&used); err != nil {
			return err
		}
		if len(used) > 0 {
			return conflict("部署 %s 正在使用这个引擎版本", strings.Join(used, "、"))
		}
		if _, err := tx.Exec(ctx, `DELETE FROM engine_versions WHERE engine=$1 AND name=$2`, engine, version); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM engines e WHERE name=$1 AND NOT EXISTS (SELECT 1 FROM engine_versions v WHERE v.engine=e.name)`, engine)
		return err
	})
	if err == nil {
		s.emit(ctx, api.LevelInfo, obj, "EngineVersionDeleted", "删除了引擎版本")
	}
	noContent(w, r, err)
}

// ---------- 服务 ----------

type service struct {
	Name      string          `db:"name"`
	Version   int64           `db:"version"`
	Spec      api.ServiceSpec `db:"spec"`
	CreatedAt time.Time       `db:"created_at"`
	UpdatedAt time.Time       `db:"updated_at"`
	Project   string          `db:"project"`
}

func checkService(ctx context.Context, q store.Querier, name string, sp *api.ServiceSpec, also ...string) error {
	if len(name) == 0 || len(name) > 128 || strings.ContainsAny(name, " \t\r\n\"\\") {
		return invalid("服务名不能为空，不能包含空格和引号，最长 128 个字符")
	}
	if len(sp.Targets) == 0 {
		return invalid("服务至少要指向一个部署或外部来源")
	}
	total := 0
	seen := map[string]bool{}
	for _, t := range sp.Targets {
		if t.Weight < 0 || t.Weight > 10000 {
			return invalid("分流权重应在 0–10000 之间")
		}
		if seen[targetTitle(t)] {
			return invalid("%s 重复出现", targetTitle(t))
		}
		seen[targetTitle(t)] = true
		total += t.Weight
	}
	if err := checkFallback(sp); err != nil {
		return err
	}
	for _, t := range targetsOf(sp) {
		if t.External != "" || slices.Contains(also, t.Deployment) {
			continue
		}
		var ok bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM deployments WHERE name=$1 AND NOT deleting)`, t.Deployment).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return notFound("部署", t.Deployment)
		}
		if t.Adapter != "" {
			// 滚动更新期间新旧修订并存，以当前修订为准。
			if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM deployments d JOIN revisions r ON r.deployment=d.name AND r.number=d.revision, jsonb_array_elements(coalesce(r.spec->'adapters','[]')) a WHERE d.name=$1 AND a->>'name'=$2)`, t.Deployment, t.Adapter).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return invalid("部署 %s 里没有适配器 %s", t.Deployment, t.Adapter)
			}
		}
	}
	if _, ok := balancingText[sp.Routing]; !ok {
		return invalid("routing 应为 least_inflight、least_load 或 prefix：%q", sp.Routing)
	}
	if total == 0 {
		return invalid("至少一个目标的分流权重要大于 0")
	}
	if err := checkPrice(sp.Price); err != nil {
		return err
	}
	if err := checkQueue(sp); err != nil {
		return err
	}
	for k, v := range map[string]string{"streamIdleTimeout": sp.StreamIdleTimeout, "requestTimeout": sp.RequestTimeout} {
		if v != "" {
			if d, err := time.ParseDuration(v); err != nil || d < time.Second {
				return invalid("%s 应为 5m、90s 这样的时长：%q", k, v)
			}
		}
	}
	return nil
}

func (s *Server) saveService(ctx context.Context, q pgx.Tx, in api.ServiceInput, create bool) (bool, error) {
	old, err := store.One[service](ctx, q, `SELECT * FROM services WHERE name=$1 FOR UPDATE`, in.Name)
	exists := err == nil
	switch {
	case !exists && !create:
		return false, orNotFound(err, "服务", in.Name)
	case exists && create:
		return false, conflict("服务 %s 已存在", in.Name)
	case exists && in.Version > 0 && in.Version != old.Version:
		return false, staleVersion("服务", in.Name)
	}
	if exists {
		ch := diffFields(old.Spec, in.Spec)
		if len(ch) == 0 {
			return false, nil
		}
		auditOf(ctx).detail = changeSummary(ch)
	}
	_, err = q.Exec(ctx, `INSERT INTO services (name, spec, project) VALUES ($1,$2,$3) ON CONFLICT (name) DO UPDATE SET spec=excluded.spec, version=services.version+1, updated_at=now()`, in.Name, in.Spec, in.Project)
	return true, err
}

func (s *Server) putService(ctx context.Context, in api.ServiceInput, create bool) (api.Service, error) {
	auditOf(ctx).object = "service/" + in.Name
	var changed bool
	err := s.locked(ctx, func(tx pgx.Tx) (err error) {
		old, err := store.One[service](ctx, tx, `SELECT * FROM services WHERE name=$1`, in.Name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if in.Project, err = resolveProject(ctx, tx, in.Project, old.Project); err != nil {
			return err
		}
		if err := checkTargetsProject(ctx, tx, in.Project, &in.Spec, &old.Spec, nil, nil); err != nil {
			return err
		}
		if err := checkService(ctx, tx, in.Name, &in.Spec); err != nil {
			return err
		}
		changed, err = s.saveService(ctx, tx, in, create)
		return err
	})
	if err != nil {
		return api.Service{}, err
	}
	if changed {
		s.emitService(ctx, in.Name, in.Spec, create)
	}
	s.wake()
	return s.serviceView(ctx, in.Name)
}

func (s *Server) emitService(ctx context.Context, name string, sp api.ServiceSpec, create bool) {
	var parts []string
	for _, t := range sp.Targets {
		parts = append(parts, fmt.Sprintf("%s=%d", targetTitle(t), t.Weight))
	}
	reason, verb := "ServiceUpdated", "修改了服务，分流 "
	if create {
		reason, verb = "ServiceCreated", "创建了服务，分流 "
	}
	msg := verb + strings.Join(parts, "、")
	if len(sp.Fallback) > 0 {
		msg += "，备用 " + strings.Join(fallbackTitles(&sp), "、")
	}
	s.emit(ctx, api.LevelInfo, "service/"+name, reason, msg)
}

// CreateService 新建服务。
func (s *Server) CreateService(w http.ResponseWriter, r *http.Request) {
	var in api.ServiceInput
	err := readJSON(w, r, &in)
	var out api.Service
	if err == nil {
		out, err = s.putService(r.Context(), in, true)
	}
	reply(w, r, http.StatusCreated, out, err)
}

// UpdateService 修改服务，例如调整分流权重。
func (s *Server) UpdateService(w http.ResponseWriter, r *http.Request, name string) {
	var in api.ServiceInput
	err := readJSON(w, r, &in)
	var out api.Service
	if err == nil {
		in.Name = name
		if in.Version == 0 {
			err = invalid("更新时要带上 version")
		} else {
			out, err = s.putService(r.Context(), in, false)
		}
	}
	reply(w, r, http.StatusOK, out, err)
}

// DeleteService 删除服务。
func (s *Server) DeleteService(w http.ResponseWriter, r *http.Request, name string) {
	auditOf(r.Context()).object = "service/" + name
	tag, err := s.db.Exec(r.Context(), `DELETE FROM services WHERE name=$1`, name)
	if err == nil && tag.RowsAffected() == 0 {
		err = notFound("服务", name)
	}
	if err == nil {
		s.emit(r.Context(), api.LevelInfo, "service/"+name, "ServiceDeleted", "删除了服务")
		s.wake()
	}
	noContent(w, r, err)
}

var balancingText = map[string]string{"": "最少在途请求", "least_inflight": "最少在途请求", "least_load": "按排队数和待处理 token 数", "prefix": "按前缀，开头相同的去同一个副本"}

func (s *Server) serviceViews(ctx context.Context, name string) ([]api.Service, error) {
	vs, err := store.Many[service](ctx, s.db, `SELECT * FROM services WHERE ($1='' OR name=$1) AND ($2::text[] IS NULL OR project=ANY($2)) ORDER BY name`, name, scopeOf(ctx))
	if err != nil {
		return nil, err
	}
	type depInfo struct {
		Name   string `db:"name"`
		Kind   string `db:"kind"`
		Vision *bool  `db:"vision"`
		Ready  int    `db:"ready"`
	}
	ds, err := store.Many[depInfo](ctx, s.db, `SELECT d.name, d.kind, d.vision, count(r.id) FILTER (WHERE r.state='running') AS ready FROM deployments d LEFT JOIN replicas r ON r.deployment=d.name GROUP BY d.name`)
	if err != nil {
		return nil, err
	}
	info := map[string]depInfo{}
	for _, d := range ds {
		info[d.Name] = d
	}
	using, err := s.usingFallbacks(ctx)
	if err != nil {
		return nil, err
	}
	busy, err := s.overloaded(ctx)
	if err != nil {
		return nil, err
	}
	outside, err := getExternals(ctx, s.db)
	if err != nil {
		return nil, err
	}
	spent, err := s.externalUse(ctx, outside)
	if err != nil {
		return nil, err
	}
	reachable := func(name, project string) bool {
		p := outside[name]
		return p != nil && slices.Contains(p.Spec.Projects, project) && !p.exhausted(spent[wire.ExternalTarget(name)])
	}
	_, sessions := s.gateways.sessions()
	out := make([]api.Service, 0, len(vs))
	for _, v := range vs {
		x := api.Service{Name: v.Name, Project: v.Project, Version: v.Version, Spec: v.Spec, CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt, Balancing: balancingText[v.Spec.Routing], Sessions: sessions[v.Name], State: "available"}
		down := 0
		weighted := 0
		for _, t := range v.Spec.Targets {
			if t.External != "" {
				if t.Weight > 0 {
					x.External = true
					if weighted++; !reachable(t.External, v.Project) {
						down++
					}
				}
				continue
			}
			d := info[t.Deployment]
			x.ReadyReplicas += d.Ready
			if x.Kind == "" {
				x.Kind = d.Kind
			}
			if x.Vision == nil {
				x.Vision = d.Vision
			}
			if t.Weight > 0 {
				weighted++
				if d.Ready == 0 {
					down++
				}
			}
		}
		spare := false
		for _, t := range v.Spec.Fallback {
			x.External = x.External || t.External != ""
			spare = spare || info[t.Deployment].Ready > 0 || t.External != "" && reachable(t.External, v.Project)
		}
		if x.Kind == "" && x.External {
			x.Kind = "chat"
		}
		if down == weighted && !spare {
			x.State = "unavailable"
		} else if down > 0 {
			x.State = "partial"
		}
		if u, ok := using[v.Name]; ok {
			x.UsingFallback = &api.UsingFallback{Target: u.Target, Busy: u.Busy, Since: u.Since}
		}
		if o, ok := busy[v.Name]; ok {
			x.OverloadedSince = &o.Since
		}
		x.RequestsPerMinute, x.TtftP95 = s.metrics.serviceRecent(v.Name)
		x.CacheHitRate = s.metrics.cacheHits(v.Name)
		if plainUser(ctx) != nil { // 使用者看不到它由哪些部署提供
			x = api.Service{Name: x.Name, Project: x.Project, Version: x.Version, Spec: api.ServiceSpec{Targets: []api.ServiceTarget{}, Price: v.Spec.Price}, State: x.State, External: x.External, Kind: x.Kind, Vision: x.Vision, CreatedAt: x.CreatedAt, UpdatedAt: x.UpdatedAt}
		}
		out = append(out, x)
	}
	return out, nil
}

func (s *Server) serviceView(ctx context.Context, name string) (api.Service, error) {
	vs, err := s.serviceViews(ctx, name)
	if err != nil {
		return api.Service{}, err
	}
	if len(vs) == 0 {
		return api.Service{}, notFound("服务", name)
	}
	return vs[0], nil
}

// usedBy 是用着一个部署的服务：分流给它的，和把它当备用的。
type usedBy struct{ services, fallback []string }

func (s *Server) servicesByDeployment(ctx context.Context) (map[string]usedBy, error) {
	vs, err := store.Many[service](ctx, s.db, `SELECT * FROM services ORDER BY name`)
	out := map[string]usedBy{}
	for _, v := range vs {
		for _, t := range v.Spec.Targets { // 外部来源的部署名是空的，没有人会查它
			u := out[t.Deployment]
			u.services = append(u.services, v.Name)
			out[t.Deployment] = u
		}
		for _, t := range v.Spec.Fallback {
			u := out[t.Deployment]
			u.fallback = append(u.fallback, v.Name)
			out[t.Deployment] = u
		}
	}
	return out, err
}

// ListServices 列出服务。
func (s *Server) ListServices(w http.ResponseWriter, r *http.Request) {
	out, err := s.serviceViews(r.Context(), "")
	reply(w, r, http.StatusOK, out, err)
}

// GetService 返回一个服务。
func (s *Server) GetService(w http.ResponseWriter, r *http.Request, name string) {
	out, err := s.serviceView(r.Context(), name)
	reply(w, r, http.StatusOK, out, err)
}

// ---------- API 密钥 ----------

type apiKey struct {
	ID          string          `db:"id"`
	Name        string          `db:"name"`
	Version     int64           `db:"version"`
	Hash        string          `db:"hash"`
	Prefix      string          `db:"prefix"`
	Services    []string        `db:"services"`
	Owner       string          `db:"owner"`
	ExpiresAt   *time.Time      `db:"expires_at"`
	MaxInflight int             `db:"max_inflight"`
	Revoked     bool            `db:"revoked"`
	CreatedAt   time.Time       `db:"created_at"`
	LastUsedAt  *time.Time      `db:"last_used_at"`
	Today       int64           `db:"today"`
	Project     string          `db:"project"`
	Person      string          `db:"person"` // 个人密钥是谁的
	Paused      string          `db:"paused"` // 见 pausedWhen
	RPM         int64           `db:"rpm"`
	TPM         int64           `db:"tpm"`
	IPM         int64           `db:"ipm"`
	MaxSessions int             `db:"max_sessions"`
	Quota       api.Quota       `db:"quota"`
	EndUsers    api.EndUsers    `db:"end_users"`
	Priority    api.KeyPriority `db:"priority"`
}

func (k *apiKey) view(idle int) api.ApiKey {
	return api.ApiKey{Person: k.Person, Paused: k.pausedText(idle), Id: k.ID, Name: k.Name, Project: k.Project, Version: k.Version, Prefix: k.Prefix, Services: k.Services, Owner: k.Owner, ExpiresAt: k.ExpiresAt,
		MaxInflight: k.MaxInflight, Rpm: k.RPM, Tpm: k.TPM, Ipm: k.IPM, MaxSessions: k.MaxSessions, Quota: k.Quota, EndUsers: k.EndUsers, Priority: k.Priority, Revoked: k.Revoked, CreatedAt: k.CreatedAt, LastUsedAt: k.LastUsedAt, RequestsToday: k.Today}
}

func checkKey(ctx context.Context, q store.Querier, in *api.ApiKeyInput) error {
	if strings.TrimSpace(in.Name) == "" || len(in.Name) > 128 {
		return invalid("请填写密钥名称，最长 128 个字符")
	}
	if in.MaxInflight < 0 || in.MaxInflight > 1_000_000 {
		return invalid("在途请求上限应在 0–1000000 之间，0 表示不限")
	}
	if in.Rpm < 0 || in.Rpm > 1e9 || in.Tpm < 0 || in.Tpm > 1e12 || in.Ipm < 0 || in.Ipm > 1e9 || in.MaxSessions < 0 || in.MaxSessions > 1_000_000 {
		return invalid("限流的上限不能是负数，也不能过大；0 表示不限")
	}
	if err := checkQuota(&in.Quota); err != nil {
		return err
	}
	if in.EndUsers = cmp.Or(in.EndUsers, api.EndUsersOff); !in.EndUsers.Valid() {
		return invalid("endUsers 应为 off、plain 或 hash")
	}
	if in.Priority = cmp.Or(in.Priority, api.PriorityNormal); !in.Priority.Valid() {
		return invalid("priority 应为 high、normal 或 low")
	}
	for _, n := range in.Services {
		var ok bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM services WHERE name=$1)`, n).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return notFound("服务", n)
		}
	}
	return nil
}

// checkKeyServices 限制项目管理员往密钥上加的服务：只能是本项目的。已经在上面的可以留着，那是管理员放的。
func checkKeyServices(ctx context.Context, q store.Querier, project string, services, old []string) error {
	if u := auditOf(ctx).user; u == nil || u.Role == api.RoleAdmin {
		return nil
	}
	other, err := otherServices(ctx, q, project, services, old)
	if other != "" {
		err = forbidden("服务 %s 不属于项目 %s。项目管理员只能选本项目的服务，跨项目的请让管理员来加", other, project)
	}
	return err
}

// onlyServicesOf 要求服务都在这个项目里。个人密钥不能跨项目，谁来改都一样。
func onlyServicesOf(ctx context.Context, q store.Querier, project string, services []string) error {
	other, err := otherServices(ctx, q, project, services, nil)
	if other != "" {
		err = invalid("服务 %s 不属于项目 %s。个人密钥只能用本项目的服务", other, project)
	}
	return err
}

// otherServices 找出一个不属于这个项目的服务，except 里的不算。看不到的服务说成不存在。
func otherServices(ctx context.Context, q store.Querier, project string, services, except []string) (string, error) {
	for _, n := range services {
		if slices.Contains(except, n) {
			continue
		}
		var owner string
		if err := q.QueryRow(ctx, `SELECT project FROM services WHERE name=$1`, n).Scan(&owner); err != nil {
			return "", err
		}
		if !sees(ctx, owner) {
			return "", notFound("服务", n)
		}
		if owner != project {
			return n, nil
		}
	}
	return "", nil
}

// ListApiKeys 列出 API 密钥，不含明文。
func (s *Server) ListApiKeys(w http.ResponseWriter, r *http.Request) { //nolint:revive // 名字由规范生成
	ks, err := store.Many[apiKey](r.Context(), s.db, s.keyQuery()+` WHERE $1::text[] IS NULL OR k.project=ANY($1) ORDER BY k.created_at DESC`, managedScope(r.Context()))
	s.replyKeys(w, r, ks, err)
}

func (s *Server) keyView(ctx context.Context, id string) (api.ApiKey, error) {
	k, err := store.One[apiKey](ctx, s.db, s.keyQuery()+` WHERE k.id=$1`, id)
	if err != nil {
		return api.ApiKey{}, orNotFound(err, "API 密钥", id)
	}
	vs, err := s.keyViews(ctx, []apiKey{k})
	if err != nil {
		return api.ApiKey{}, err
	}
	return vs[0], nil
}

// CreateApiKey 新建密钥，明文只返回这一次。
func (s *Server) CreateApiKey(w http.ResponseWriter, r *http.Request) { //nolint:revive // 名字由规范生成
	out, err := func() (api.ApiKeyCreated, error) {
		var in api.ApiKeyInput
		if err := readJSON(w, r, &in); err != nil {
			return api.ApiKeyCreated{}, err
		}
		ctx := r.Context()
		if err := checkKey(ctx, s.db, &in); err != nil {
			return api.ApiKeyCreated{}, err
		}
		if u := auditOf(ctx).user; in.Project == "" && u.Role != api.RoleAdmin && len(u.Admins) == 1 {
			in.Project = u.Admins[0]
		}
		project, err := resolveProject(ctx, s.db, in.Project, "")
		if err == nil {
			err = mustManage(ctx, project)
		}
		if err == nil {
			err = checkKeyServices(ctx, s.db, project, in.Services, nil)
		}
		if err == nil {
			err = checkPriority(ctx, in.Priority, api.PriorityNormal)
		}
		if err != nil {
			return api.ApiKeyCreated{}, err
		}
		if in.ExpiresAt != nil && in.ExpiresAt.Before(time.Now()) {
			return api.ApiKeyCreated{}, invalid("有效期应晚于现在")
		}
		if in.Owner == "" {
			in.Owner = actor(ctx)
		}
		id, key := wire.ReplicaID(), wire.NewSecret("yk-")
		auditOf(ctx).object, auditOf(ctx).detail = "api-key/"+id, "名称 "+in.Name
		if _, err := s.db.Exec(ctx, `INSERT INTO api_keys (id, name, hash, prefix, services, owner, expires_at, max_inflight, project, rpm, tpm, max_sessions, ipm, quota, end_users, priority) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
			id, in.Name, wire.HashKey(key), key[:9], nonNil(in.Services), in.Owner, in.ExpiresAt, in.MaxInflight, project, in.Rpm, in.Tpm, in.MaxSessions, in.Ipm, store.JSON(in.Quota), in.EndUsers, in.Priority); err != nil {
			return api.ApiKeyCreated{}, err
		}
		s.emit(ctx, api.LevelInfo, "api-key/"+id, "ApiKeyCreated", "创建了 API 密钥 "+in.Name)
		s.wake()
		v, err := s.keyView(ctx, id)
		return api.ApiKeyCreated{Key: key, ApiKey: v}, err
	}()
	w.Header().Set("Cache-Control", "no-store")
	reply(w, r, http.StatusCreated, out, err)
}

// checkPersonal 检查对个人密钥的修改。项目管理员可以收紧它，但它还是那个人的，也不能变成长期的。
func checkPersonal(ctx context.Context, q store.Querier, old *api.ApiKey, in *api.ApiKeyInput) error {
	if in.Owner != "" && in.Owner != old.Person {
		return invalid("这是 %s 的个人密钥，不能改归属人。要给应用用，请新建一把", old.Person)
	}
	in.Owner = old.Person
	if in.ExpiresAt == nil || in.ExpiresAt.After(time.Now().Add((personalMaxDays+1)*24*time.Hour)) {
		return invalid("个人密钥要有有效期，最长 %d 天", personalMaxDays)
	}
	return onlyServicesOf(ctx, q, old.Project, in.Services)
}

// UpdateApiKey 修改名称、可访问的服务、归属人、有效期和上限。
func (s *Server) UpdateApiKey(w http.ResponseWriter, r *http.Request, id string) { //nolint:revive // 名字由规范生成
	out, err := func() (api.ApiKey, error) {
		var in api.ApiKeyInput
		if err := readJSON(w, r, &in); err != nil {
			return api.ApiKey{}, err
		}
		ctx := r.Context()
		auditOf(ctx).object = "api-key/" + id
		if err := checkKey(ctx, s.db, &in); err != nil {
			return api.ApiKey{}, err
		}
		if in.Version == 0 {
			return api.ApiKey{}, invalid("更新时要带上 version")
		}
		old, err := s.keyView(ctx, id)
		if err != nil {
			return api.ApiKey{}, err
		}
		if old.Person != "" {
			err = checkPersonal(ctx, s.db, &old, &in)
		} else {
			err = checkKeyServices(ctx, s.db, old.Project, in.Services, old.Services)
		}
		if err == nil {
			err = checkPriority(ctx, in.Priority, old.Priority)
		}
		if err != nil {
			return api.ApiKey{}, err
		}
		tag, err := s.db.Exec(ctx, `UPDATE api_keys SET name=$3, services=$4, owner=$5, expires_at=$6, max_inflight=$7, rpm=$8, tpm=$9, max_sessions=$10, ipm=$11, quota=$12, end_users=$13, priority=$14, version=version+1 WHERE id=$1 AND version=$2 AND NOT revoked`,
			id, in.Version, in.Name, nonNil(in.Services), in.Owner, in.ExpiresAt, in.MaxInflight, in.Rpm, in.Tpm, in.MaxSessions, in.Ipm, store.JSON(in.Quota), in.EndUsers, in.Priority)
		if err != nil {
			return api.ApiKey{}, err
		}
		v, err := s.keyView(ctx, id)
		if err != nil {
			return v, err
		}
		if tag.RowsAffected() == 0 {
			if v.Revoked {
				return v, conflict("密钥已吊销，不能修改")
			}
			return v, staleVersion("API 密钥", v.Name)
		}
		s.emit(ctx, api.LevelInfo, "api-key/"+id, "ApiKeyUpdated", "修改了 API 密钥 "+in.Name)
		s.wake()
		return v, nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

// RevokeApiKey 吊销密钥。用量记录保留。
func (s *Server) RevokeApiKey(w http.ResponseWriter, r *http.Request, id string) { //nolint:revive // 名字由规范生成
	ctx := r.Context()
	auditOf(ctx).object = "api-key/" + id
	v, err := s.keyView(ctx, id)
	if err == nil {
		_, err = s.db.Exec(ctx, `UPDATE api_keys SET revoked=true, version=version+1 WHERE id=$1`, id)
	}
	if err == nil {
		s.emit(ctx, api.LevelInfo, "api-key/"+id, "ApiKeyRevoked", "吊销了 API 密钥 "+v.Name)
		s.wake()
	}
	noContent(w, r, err)
}

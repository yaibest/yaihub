// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// defaultProject 是升级前的对象和没有指明项目的对象所在的项目，不能删除。
const defaultProject = "default"

// Project 是一个团队的部署、服务、API 密钥和凭据的归属，也是配额和限流的单位。
type Project struct {
	Name        string    `db:"name"`
	Version     int64     `db:"version"`
	Description string    `db:"description"`
	DeviceQuota int       `db:"device_quota"`
	Pools       []string  `db:"pools"`
	RPM         int64     `db:"rpm"`
	TPM         int64     `db:"tpm"`
	IPM         int64     `db:"ipm"`
	MaxSessions int       `db:"max_sessions"`
	MaxInflight int       `db:"max_inflight"`
	SelfService bool      `db:"self_service"`
	Quota       api.Quota `db:"quota"`
	PersonQuota api.Quota `db:"person_quota"`
	CreatedAt   time.Time `db:"created_at"`
	UpdatedAt   time.Time `db:"updated_at"`
}

func (p *Project) limits() api.Limits {
	return api.Limits{Rpm: p.RPM, Tpm: p.TPM, Ipm: p.IPM, MaxSessions: p.MaxSessions, MaxInflight: p.MaxInflight}
}

// ---------- 可见范围 ----------

// sees 判断当前用户能不能看到某个项目的对象。没有用户的是控制面自己，不受限制。
func sees(ctx context.Context, project string) bool {
	u := auditOf(ctx).user
	return u == nil || u.Role == api.RoleAdmin || slices.Contains(u.Projects, project)
}

// scopeOf 返回当前用户能看到的项目，用作 SQL 参数；nil 表示全部。
func scopeOf(ctx context.Context) []string {
	u := auditOf(ctx).user
	if u == nil || u.Role == api.RoleAdmin {
		return nil
	}
	return nonNil(u.Projects)
}

// projectObjects 是属于项目的对象：接口路径 → 怎么查它的项目。
// 路径以它开头的接口都先查归属，以后新增的子接口自动受保护。
var projectObjects = []struct{ path, param, what, query string }{
	{"/deployments/{name}", "name", "部署", `SELECT project FROM deployments WHERE name=$1`},
	{"/services/{name}", "name", "服务", `SELECT project FROM services WHERE name=$1`},
	{"/secrets/{name}", "name", "凭据", `SELECT project FROM secrets WHERE name=$1`},
	{"/api-keys/{id}", "id", "API 密钥", `SELECT project FROM api_keys WHERE id=$1`},
	{"/voices/{name}", "name", "音色", `SELECT project FROM voices WHERE lower(name)=lower($1)`},
	{"/presets/{name}", "name", "预设", `SELECT project FROM presets WHERE name=$1`},
	{"/benchmarks/{id}", "id", "压测", `SELECT ` + benchProject + ` FROM benchmarks b WHERE id=$1`},
	{"/tunings/{id}", "id", "调优", `SELECT ` + tuneProject + ` FROM tunings t WHERE id=$1`},
	{"/projects/{name}", "name", "项目", `SELECT name FROM projects WHERE name=$1`},
}

// checkScope 拦下对其他项目的对象的访问，返回对象所在的项目。回答“不存在”，不透露有这个对象。
func (s *Server) checkScope(r *http.Request, op string) (string, error) {
	_, p, _ := strings.Cut(op, " ")
	for _, o := range projectObjects {
		if p != o.path && !strings.HasPrefix(p, o.path+"/") {
			continue
		}
		if scopeOf(r.Context()) == nil {
			return "", nil
		}
		name := r.PathValue(o.param)
		var project string
		err := s.db.QueryRow(r.Context(), o.query, name).Scan(&project)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !sees(r.Context(), project)) {
			return "", notFound(o.what, name)
		}
		return project, err
	}
	return "", nil
}

// mustManage 要求当前用户是管理员，或这个项目的项目管理员。
func mustManage(ctx context.Context, project string) error {
	if u := auditOf(ctx).user; u != nil && !u.manages(project) {
		return forbidden("需要是项目 %s 的项目管理员", project)
	}
	return nil
}

// plainUser 在当前用户是使用者时返回他，否则返回空。使用者看不到部署、副本、网关，返回给他的内容都要去掉这些。
func plainUser(ctx context.Context) *user {
	if u := auditOf(ctx).user; u != nil && u.Role == api.RoleUser {
		return u
	}
	return nil
}

// managedScope 返回能看到全部密钥、用量和请求记录的项目，用作 SQL 参数；nil 表示全部。
// 使用者只有当了项目管理员的项目才算，其余的只看得到自己的。
func managedScope(ctx context.Context) []string {
	if u := plainUser(ctx); u != nil {
		return nonNil(u.Admins)
	}
	return scopeOf(ctx)
}

// resolveProject 决定对象属于哪个项目。old 是已有对象的项目，新建时为空。
func resolveProject(ctx context.Context, q store.Querier, want, old string) (string, error) {
	if old != "" {
		switch {
		case !sees(ctx, old):
			return "", conflict("这个名字已被占用，请换一个")
		case want != "" && want != old:
			return "", invalid("它属于项目 %s，不能在这里换项目。要换项目，请由管理员在项目页里移动", old)
		}
		return old, nil
	}
	if want == "" {
		want = defaultProject
		if u := auditOf(ctx).user; u != nil && u.Role != api.RoleAdmin && len(u.Projects) == 1 {
			want = u.Projects[0]
		}
	}
	if !sees(ctx, want) {
		return "", forbidden("你不在项目 %s 里。请选择自己所在的项目，或让管理员把你加进去", want)
	}
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM projects WHERE name=$1)`, want).Scan(&ok); err != nil {
		return "", err
	}
	if !ok {
		return "", notFound("项目", want)
	}
	return want, nil
}

// checkSecretProject 要求部署引用的凭据和部署在同一个项目里。
func checkSecretProject(ctx context.Context, q store.Querier, project string, sp *api.DeploymentSpec) error {
	var bad []string
	if err := q.QueryRow(ctx, `SELECT coalesce(array_agg(name ORDER BY name), '{}') FROM secrets WHERE name=ANY($1) AND project<>$2`, specSecrets(sp), project).Scan(&bad); err != nil {
		return err
	}
	if len(bad) > 0 {
		return invalid("凭据 %s 不属于项目 %s，部署只能使用本项目的凭据", strings.Join(bad, "、"), project)
	}
	return nil
}

// objectProject 查事件所属的项目。集群事件返回空；查不到归属的、说到具体的人的返回“-”，只有管理员能看到。
const objectProject = `SELECT CASE split_part($1::text,'/',1)
	WHEN 'deployment' THEN coalesce((SELECT project FROM deployments WHERE name=split_part($1,'/',2)), last.project, '-')
	WHEN 'service' THEN coalesce((SELECT project FROM services WHERE name=substr($1, 9)), last.project, '-')
	WHEN 'secret' THEN coalesce((SELECT project FROM secrets WHERE name=split_part($1,'/',2)), last.project, '-')
	WHEN 'api-key' THEN coalesce((SELECT project FROM api_keys WHERE id=split_part($1,'/',2)), last.project, '-')
	WHEN 'voice' THEN coalesce((SELECT project FROM voices WHERE lower(name)=lower(substr($1, 7))), last.project, '-')
	WHEN 'preset' THEN coalesce((SELECT project FROM presets WHERE name=substr($1, 8)), last.project, '-')
	WHEN 'project' THEN split_part($1,'/',2)
	WHEN 'user' THEN '-' WHEN 'directory' THEN '-' WHEN 'external' THEN '-'
	ELSE '' END
	FROM (SELECT (SELECT project FROM events WHERE object=$1 ORDER BY time DESC LIMIT 1) AS project) last`

// ---------- 配额和资源池 ----------

// projectCards 列出一个项目的副本占着的卡。正被替代的副本不算，否则配额用满时故障迁移永远等不到位置。
func projectCards(w *World, project, replacing string) map[string]bool {
	mine := map[string]bool{}
	for _, d := range w.Deployments {
		if d.Project == project {
			mine[d.Name] = true
		}
	}
	replaced := map[string]bool{}
	for _, r := range w.Replicas {
		if !r.gone && r.Replaces != "" {
			replaced[r.Replaces] = true
		}
	}
	cards := map[string]bool{}
	for _, r := range w.Replicas {
		if r.gone || !mine[r.Deployment] || r.ID == replacing || replaced[r.ID] || !r.holdsDevices() {
			continue
		}
		for _, m := range r.Members {
			if m.NodeState == wire.MemberGone && (r.State == api.ReplicaStopping || r.State == api.ReplicaFailed) {
				continue
			}
			for _, d := range m.Devices {
				cards[d] = true
			}
		}
	}
	return cards
}

// quotaReject 判断再放一个副本会不会超过项目的卡数配额；超过时返回原因。
func quotaReject(w *World, req Request) string {
	p := req.Project
	if p == nil || p.DeviceQuota <= 0 {
		return ""
	}
	used := len(projectCards(w, p.Name, req.Replaces))
	if used+req.Devices <= p.DeviceQuota {
		return ""
	}
	return fmt.Sprintf("项目 %s 的卡数配额不够：已用 %d/%d 张，还需要 %d 张。请停掉不用的副本，或让管理员提高配额", p.Name, used, p.DeviceQuota, req.Devices)
}

// placeInQuota 处理配额已满的情况：共享一张卡的副本还可以挤进本项目已经占着的卡，不多占卡；其余的只能等。
func placeInQuota(w *World, req Request, u *usage, full string) (*Placement, string) {
	if req.Budget == 0 {
		return nil, full
	}
	mine := projectCards(w, req.Project.Name, req.Replaces)
	only := &usage{maps.Clone(u.whole), u.shared, u.sharers}
	for _, n := range w.Nodes {
		for _, d := range n.Devices {
			if !mine[d.UUID] {
				only.whole[d.UUID] = true
			}
		}
	}
	p := *req.Project
	p.DeviceQuota = 0
	req.Project = &p
	if pl, _ := place(w, req, only, nil); pl != nil {
		return pl, ""
	}
	return nil, full
}

// allows 判断项目能不能用某个资源池。
func (p *Project) allows(pool string) bool {
	return p == nil || len(p.Pools) == 0 || slices.Contains(p.Pools, pool)
}

// poolReject 说明节点为什么不能给这个项目用。
func poolReject(n *Node, p *Project) string {
	if p.allows(n.Pool) {
		return ""
	}
	return fmt.Sprintf("在资源池 %s，项目 %s 不能使用", n.Pool, p.Name)
}

// loadProjects 读出项目，并挂到每个修订上，调度由此知道配额和资源池。
func loadProjects(ctx context.Context, q store.Querier, w *World) error {
	ps, err := store.Many[Project](ctx, q, `SELECT * FROM projects`)
	if err != nil {
		return err
	}
	w.Projects = map[string]*Project{}
	for i := range ps {
		w.Projects[ps[i].Name] = &ps[i]
	}
	for _, d := range w.Deployments {
		for _, v := range d.Revisions {
			v.Project = w.Projects[d.Project]
		}
	}
	return nil
}

// ---------- 网关快照 ----------

// noService 是任何服务都不会用的名字。快照里密钥的服务列表为空表示全部，项目里一个服务都没有时要用它占位。
const noService = "\n"

// scopeKeys 把“本项目的全部服务”展开成名单。
func scopeKeys(w *World, snap *pb.GatewaySnapshot, svcs []service, keys []apiKey, people []memberQuota) {
	w.Services, w.ServiceProject = svcs, map[string]string{}
	byProject := map[string][]string{}
	for _, v := range svcs {
		w.ServiceProject[v.Name] = v.Project
		byProject[v.Project] = append(byProject[v.Project], v.Name)
	}
	some := func(names []string) []string {
		if len(names) == 0 {
			return []string{noService}
		}
		return names
	}
	project := map[string]string{}
	for _, k := range keys {
		project[k.ID] = k.Project
	}
	for _, k := range snap.Keys {
		k.Project = project[k.Id]
		if len(k.Services) == 0 {
			k.Services = some(byProject[k.Project])
		}
	}
	for _, name := range catalog.SortedKeys(w.Projects) {
		p := w.Projects[name]
		g := &pb.GwProject{Name: p.Name, Rpm: p.RPM, Tpm: p.TPM, Ipm: p.IPM, MaxSessions: int32(p.MaxSessions), MaxInflight: int32(p.MaxInflight), Quota: quotaPB(p.Quota), PersonQuota: quotaPB(p.PersonQuota)} //nolint:gosec // 已校验上限
		for _, x := range people {
			if x.Project != p.Name {
				continue
			}
			if g.People == nil {
				g.People = map[string]*pb.GwQuota{}
			}
			if g.People[x.User] = quotaPB(x.Quota); g.People[x.User] == nil {
				g.People[x.User] = &pb.GwQuota{} // 单独给他定的是不限
			}
		}
		snap.Projects = append(snap.Projects, g)
	}
}

// 体验页的请求在用量里的名字。密钥编号由 wire.PersonKeyID 得出；升级前记的都是 oldPlaygroundID，分不出是谁。
const (
	oldPlaygroundID = "internal"
	playgroundName  = "控制台体验"
)

// keyTitle 补上体验页的名字和使用人。person 是个人密钥的主人。
func keyTitle(id, name, person string) (string, string) {
	if p := wire.PersonOf(id); p != "" || id == oldPlaygroundID {
		return playgroundName, p
	}
	return name, person
}

// ---------- 接口 ----------

type projectRow struct {
	Project
	Used        int `db:"used"`
	Deployments int `db:"deployments"`
	Services    int `db:"services"`
	Keys        int `db:"keys"`
	Secrets     int `db:"secrets"`
}

func (s *Server) projectViews(ctx context.Context, name string) ([]api.Project, error) {
	rows, err := store.Many[projectRow](ctx, s.db, `SELECT p.*,
		(SELECT count(DISTINCT u) FROM deployments d JOIN replicas r ON r.deployment=d.name JOIN members m ON m.replica_id=r.id, unnest(m.devices) u
			WHERE d.project=p.name AND r.state<>'waiting' AND NOT (r.state='failed' AND m.node_state='gone')) AS used,
		(SELECT count(*) FROM deployments WHERE project=p.name) AS deployments, (SELECT count(*) FROM services WHERE project=p.name) AS services,
		(SELECT count(*) FROM api_keys WHERE project=p.name AND NOT revoked) AS keys, (SELECT count(*) FROM secrets WHERE project=p.name) AS secrets
		FROM projects p WHERE ($1='' OR p.name=$1) AND ($2::text[] IS NULL OR p.name=ANY($2)) ORDER BY p.name`, name, scopeOf(ctx))
	if err != nil {
		return nil, err
	}
	type member struct {
		Project string     `db:"project"`
		User    string     `db:"user_name"`
		Role    api.Role   `db:"role"`
		Group   bool       `db:"from_group"`
		Admin   bool       `db:"admin"`
		Off     bool       `db:"disabled"`
		Quota   *api.Quota `db:"quota"`
	}
	ms, err := store.Many[member](ctx, s.db, `SELECT m.project, m.user_name, u.role, bool_and(m.source='directory') AS from_group, coalesce(bool_or(x.admin), false) AS admin, coalesce(bool_or(x.disabled), false) AS disabled, x.quota
		FROM project_members m JOIN users u ON u.name=m.user_name LEFT JOIN member_settings x ON x.project=m.project AND x.user_name=m.user_name
		WHERE ($1='' OR m.project=$1) AND m.source<>'service' GROUP BY m.project, m.user_name, u.role, x.quota ORDER BY m.user_name`, name)
	if err != nil {
		return nil, err
	}
	var subjects []string
	for i := range rows {
		p := &rows[i]
		subjects = append(subjects, wire.ProjectSubject(p.Name))
		for _, m := range ms {
			if m.Project == p.Name && (m.Quota != nil || p.PersonQuota != (api.Quota{})) {
				subjects = append(subjects, wire.PersonSubject(p.Name, m.User))
			}
		}
	}
	used, err := s.spent(ctx, subjects)
	if err != nil {
		return nil, err
	}
	out := make([]api.Project, 0, len(rows))
	for i := range rows {
		p := &rows[i]
		v := api.Project{Name: p.Name, Version: p.Version, Description: p.Description, DeviceQuota: p.DeviceQuota, DevicesUsed: p.Used, Pools: p.Pools, Limits: p.limits(),
			Deployments: p.Deployments, Services: p.Services, ApiKeys: p.Keys, Secrets: p.Secrets, Members: []api.ProjectMember{}, SelfService: p.SelfService, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
			Quota: p.Quota, QuotaUsed: s.quotaView(p.Quota, used[wire.ProjectSubject(p.Name)]), PersonQuota: p.PersonQuota}
		for _, m := range ms {
			if m.Project == p.Name {
				q := p.PersonQuota
				if m.Quota != nil {
					q = *m.Quota
				}
				v.Members = append(v.Members, api.ProjectMember{User: m.User, Role: m.Role, FromGroup: m.Group, Admin: m.Admin, Disabled: m.Off, Quota: m.Quota, QuotaUsed: s.quotaView(q, used[wire.PersonSubject(p.Name, m.User)])})
			}
		}
		if u := plainUser(ctx); u != nil {
			v = trimProject(v, u.manages(v.Name))
		}
		out = append(out, v)
	}
	return out, nil
}

// trimProject 只留下使用者该看到的：名字、说明，和能不能自己建密钥。项目管理员要管成员和密钥，再加上这两样、项目的上限和额度。
func trimProject(v api.Project, manages bool) api.Project {
	out := api.Project{Name: v.Name, Version: v.Version, Description: v.Description, Pools: []string{}, Members: []api.ProjectMember{}, SelfService: v.SelfService, CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt}
	if manages {
		out.Members, out.Limits, out.ApiKeys, out.Services = v.Members, v.Limits, v.ApiKeys, v.Services
		out.Quota, out.QuotaUsed, out.PersonQuota = v.Quota, v.QuotaUsed, v.PersonQuota
	}
	return out
}

func (s *Server) projectView(ctx context.Context, name string) (api.Project, error) {
	vs, err := s.projectViews(ctx, name)
	if err != nil {
		return api.Project{}, err
	}
	if len(vs) == 0 {
		return api.Project{}, notFound("项目", name)
	}
	return vs[0], nil
}

// ListProjects 列出能看到的项目。
func (s *Server) ListProjects(w http.ResponseWriter, r *http.Request) {
	out, err := s.projectViews(r.Context(), "")
	reply(w, r, http.StatusOK, out, err)
}

// GetProject 返回一个项目。
func (s *Server) GetProject(w http.ResponseWriter, r *http.Request, name string) {
	out, err := s.projectView(r.Context(), name)
	reply(w, r, http.StatusOK, out, err)
}

func checkProject(ctx context.Context, q store.Querier, in *api.ProjectInput) error {
	if !objectRe.MatchString(in.Name) {
		return invalid("项目%s", objectRule)
	}
	l := in.Limits
	if in.DeviceQuota < 0 || in.DeviceQuota > 1_000_000 {
		return invalid("卡数配额应在 0–1000000 之间，0 表示不限")
	}
	if min(l.Rpm, l.Tpm, l.Ipm, int64(l.MaxSessions), int64(l.MaxInflight)) < 0 || max(l.MaxSessions, l.MaxInflight) > 1_000_000 || max(l.Rpm, l.Tpm, l.Ipm) > 1e12 {
		return invalid("限流的数值不能是负数，也不能过大；0 表示不限")
	}
	if err := checkQuota(&in.Quota); err != nil {
		return err
	}
	return checkNames(ctx, q, "资源池", "pools", in.Pools)
}

// checkNames 确认名单里的对象都存在。table 是代码里写死的表名。
func checkNames(ctx context.Context, q store.Querier, what, table string, names []string) error {
	var bad []string
	if err := q.QueryRow(ctx, `SELECT coalesce(array_agg(x), '{}') FROM unnest($1::text[]) x WHERE NOT EXISTS (SELECT 1 FROM `+pgx.Identifier{table}.Sanitize()+` t WHERE t.name=x)`, nonNil(names)).Scan(&bad); err != nil {
		return err
	}
	if len(bad) > 0 {
		return notFound(what, bad[0])
	}
	return nil
}

func setMembers(ctx context.Context, tx pgx.Tx, project string, users []string) error {
	if users == nil {
		return nil
	}
	if err := checkNames(ctx, tx, "用户", "users", users); err != nil {
		return err
	}
	var bad []string
	if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(name ORDER BY name), '{}') FROM users WHERE name=ANY($1) AND source='service'`, users).Scan(&bad); err != nil {
		return err
	}
	if len(bad) > 0 {
		return invalid("%s 是服务账号。它能管哪些项目，请在“用户与角色 → 服务账号”里改", bad[0])
	}
	if _, err := tx.Exec(ctx, `DELETE FROM project_members WHERE project=$1 AND source='manual'`, project); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO project_members (project, user_name) SELECT $1, x FROM unnest($2::text[]) x ON CONFLICT DO NOTHING`, project, users); err != nil {
		return err
	}
	return forgetMarks(ctx, tx)
}

// forgetMarks 去掉已经不在项目里的人的项目管理员标记，以后再加进来要重新指定。
// “停用”留着：用户组下次登录把他带回来时，仍然是停用的。
func forgetMarks(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `UPDATE member_settings x SET admin=false WHERE x.admin AND NOT EXISTS (SELECT 1 FROM project_members m WHERE m.project=x.project AND m.user_name=x.user_name)`)
	return err
}

// projectMember 读出要改的那个人。项目的版本加一：管理员那边开着的编辑框里有旧的成员名单，保存时要被拦下。
func projectMember(ctx context.Context, tx pgx.Tx, project, name string) (user, error) {
	tag, err := tx.Exec(ctx, `UPDATE projects SET version=version+1, updated_at=now() WHERE name=$1`, project)
	if err != nil {
		return user{}, err
	}
	if tag.RowsAffected() == 0 {
		return user{}, notFound("项目", project)
	}
	u, err := store.One[user](ctx, tx, userQuery+` WHERE u.name=$1 AND u.source<>'service'`, name)
	return u, orNotFound(err, "用户", name)
}

// errOwnMark 避免项目管理员一不小心把自己关在外面。
var errOwnMark = invalid("不能移出、停用自己，也不能去掉自己的项目管理员。请让另一位项目管理员或管理员来改")

func onSelf(ctx context.Context, name string) bool {
	u := auditOf(ctx).user
	return u != nil && u.Name == name && u.Role != api.RoleAdmin
}

// SetProjectMember 把人加进项目，或修改他在这个项目里的标记。
func (s *Server) SetProjectMember(w http.ResponseWriter, r *http.Request, name, member string) {
	out, err := func() (api.Project, error) {
		var in api.ProjectMemberInput
		if err := readJSON(w, r, &in); err != nil {
			return api.Project{}, err
		}
		ctx := r.Context()
		auditOf(ctx).object = "project/" + name
		if err := checkQuota(in.Quota); err != nil {
			return api.Project{}, err
		}
		if onSelf(ctx, member) && (in.Disabled || !in.Admin) {
			return api.Project{}, errOwnMark
		}
		reason, detail := "MemberUpdated", ""
		err := s.locked(ctx, func(tx pgx.Tx) error {
			u, err := projectMember(ctx, tx, name, member)
			if err != nil {
				return err
			}
			if in.Disabled && u.Role == api.RoleAdmin {
				return invalid("%s 是管理员，能管全部项目，不能只在一个项目里停用。要限制他，请先改他的角色", member)
			}
			if !slices.Contains(u.Projects, name) {
				reason = "MemberAdded"
				if _, err := tx.Exec(ctx, `INSERT INTO project_members (project, user_name) VALUES ($1,$2)`, name, member); err != nil {
					return err
				}
			}
			_, err = tx.Exec(ctx, `INSERT INTO member_settings (project, user_name, admin, disabled, quota) VALUES ($1,$2,$3,$4,$5) ON CONFLICT (project, user_name) DO UPDATE SET admin=excluded.admin, disabled=excluded.disabled, quota=excluded.quota`, name, member, in.Admin, in.Disabled, in.Quota)
			return err
		})
		if err != nil {
			return api.Project{}, err
		}
		detail = map[string]string{"MemberAdded": "加入成员 ", "MemberUpdated": "修改成员 "}[reason] + member
		if in.Admin {
			detail += "，项目管理员"
		}
		if in.Disabled {
			detail += "，在这个项目里停用"
		}
		if in.Quota != nil {
			detail += "，额度" + quotaText(*in.Quota)
		}
		auditOf(ctx).detail = detail
		s.emit(ctx, api.LevelInfo, "project/"+name, reason, detail)
		s.wake() // 他的个人密钥跟着变
		return s.projectView(ctx, name)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// RemoveProjectMember 把人移出项目，他在这个项目里的标记一起删掉。
func (s *Server) RemoveProjectMember(w http.ResponseWriter, r *http.Request, name, member string) {
	ctx := r.Context()
	auditOf(ctx).object, auditOf(ctx).detail = "project/"+name, "移出成员 "+member
	err := func() error {
		if onSelf(ctx, member) {
			return errOwnMark
		}
		return s.locked(ctx, func(tx pgx.Tx) error {
			if _, err := projectMember(ctx, tx, name, member); err != nil {
				return err
			}
			var manual, group bool
			if err := tx.QueryRow(ctx, `SELECT coalesce(bool_or(source='manual'), false), coalesce(bool_or(source='directory'), false) FROM project_members WHERE project=$1 AND user_name=$2`, name, member).Scan(&manual, &group); err != nil {
				return err
			}
			switch {
			case group:
				return conflict("%s 是用户组带进来的，移出后下次登录又会加入。请改用户组或它的映射；急着处理时，先在这个项目里停用他", member)
			case !manual:
				return notFound("项目成员", member)
			}
			if _, err := tx.Exec(ctx, `DELETE FROM project_members WHERE project=$1 AND user_name=$2`, name, member); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `DELETE FROM member_settings WHERE project=$1 AND user_name=$2`, name, member)
			return err
		})
	}()
	if err == nil {
		s.emit(ctx, api.LevelInfo, "project/"+name, "MemberRemoved", "移出成员 "+member)
		s.wake()
	}
	noContent(w, r, err)
}

// CreateProject 新建项目。
func (s *Server) CreateProject(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.Project, error) {
		var in api.ProjectInput
		if err := readJSON(w, r, &in); err != nil {
			return api.Project{}, err
		}
		ctx := r.Context()
		auditOf(ctx).object = "project/" + in.Name
		if err := checkProject(ctx, s.db, &in); err != nil {
			return api.Project{}, err
		}
		err := s.locked(ctx, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `INSERT INTO projects (name, description, device_quota, pools, rpm, tpm, max_sessions, max_inflight, ipm, quota) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT DO NOTHING`,
				in.Name, in.Description, in.DeviceQuota, nonNil(in.Pools), in.Limits.Rpm, in.Limits.Tpm, in.Limits.MaxSessions, in.Limits.MaxInflight, in.Limits.Ipm, store.JSON(in.Quota))
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return conflict("项目 %s 已存在", in.Name)
			}
			return setMembers(ctx, tx, in.Name, in.Members)
		})
		if err != nil {
			return api.Project{}, err
		}
		s.emit(ctx, api.LevelInfo, "project/"+in.Name, "ProjectCreated", "创建了项目")
		s.wake()
		return s.projectView(ctx, in.Name)
	}()
	reply(w, r, http.StatusCreated, out, err)
}

// UpdateProject 修改配额、限流、资源池和成员。
func (s *Server) UpdateProject(w http.ResponseWriter, r *http.Request, name string) {
	out, err := func() (api.Project, error) {
		var in api.ProjectInput
		if err := readJSON(w, r, &in); err != nil {
			return api.Project{}, err
		}
		in.Name = name
		ctx := r.Context()
		auditOf(ctx).object = "project/" + name
		if in.Version == 0 {
			return api.Project{}, invalid("更新时要带上 version")
		}
		if err := checkProject(ctx, s.db, &in); err != nil {
			return api.Project{}, err
		}
		var detail string
		err := s.locked(ctx, func(tx pgx.Tx) error {
			old, err := store.One[Project](ctx, tx, `SELECT * FROM projects WHERE name=$1`, name)
			if err != nil {
				return orNotFound(err, "项目", name)
			}
			if old.Version != in.Version {
				return staleVersion("项目", name)
			}
			if _, err := tx.Exec(ctx, `UPDATE projects SET version=version+1, description=$2, device_quota=$3, pools=$4, rpm=$5, tpm=$6, max_sessions=$7, max_inflight=$8, ipm=$9, quota=$10, updated_at=now() WHERE name=$1`,
				name, in.Description, in.DeviceQuota, nonNil(in.Pools), in.Limits.Rpm, in.Limits.Tpm, in.Limits.MaxSessions, in.Limits.MaxInflight, in.Limits.Ipm, store.JSON(in.Quota)); err != nil {
				return err
			}
			var members []string
			if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(user_name ORDER BY user_name), '{}') FROM project_members WHERE project=$1 AND source='manual'`, name).Scan(&members); err != nil {
				return err
			}
			if in.Members != nil {
				in.Members = slices.Compact(slices.Sorted(slices.Values(in.Members)))
			}
			if err := setMembers(ctx, tx, name, in.Members); err != nil {
				return err
			}
			before := api.ProjectInput{Description: old.Description, DeviceQuota: old.DeviceQuota, Pools: old.Pools, Limits: old.limits(), Quota: old.Quota, Members: members}
			after := in
			after.Name, after.Version = "", 0
			if in.Members == nil {
				after.Members = members
			}
			detail = changeSummary(diffFields(before, after))
			return nil
		})
		if err != nil {
			return api.Project{}, err
		}
		auditOf(ctx).detail = detail
		s.emit(ctx, api.LevelInfo, "project/"+name, "ProjectUpdated", detail)
		s.wake()
		return s.projectView(ctx, name)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// DeleteProject 删除空项目。
func (s *Server) DeleteProject(w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	auditOf(ctx).object = "project/" + name
	err := func() error {
		if name == defaultProject {
			return invalid("默认项目不能删除")
		}
		g := s.globalSettings()
		for _, x := range g.Identity.GroupRules {
			if slices.Contains(x.Projects, name) {
				return conflict("用户组 %s 还映射到这个项目，请先在设置里去掉", x.Group)
			}
		}
		if slices.Contains(g.Identity.DefaultProjects, name) {
			return conflict("用默认角色登录的人会加入这个项目，请先在设置里去掉")
		}
		for _, c := range g.Channels {
			if slices.Contains(c.Projects, name) {
				return conflict("推送渠道 %s 还在使用这个项目，请先在设置里去掉", c.Name)
			}
		}
		return s.locked(ctx, func(tx pgx.Tx) error {
			for _, t := range [][2]string{{"deployments", "部署"}, {"services", "服务"}, {"secrets", "凭据"}, {"voices", "音色"}} {
				var names []string
				if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(name ORDER BY name), '{}') FROM `+t[0]+` WHERE project=$1`, name).Scan(&names); err != nil {
					return err
				}
				if len(names) > 0 {
					return conflict("项目里还有%s %s，请先删除或移到其他项目", t[1], strings.Join(names, "、"))
				}
			}
			var keys int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM api_keys WHERE project=$1 AND NOT revoked`, name).Scan(&keys); err != nil {
				return err
			}
			if keys > 0 {
				return conflict("项目里还有 %d 个 API 密钥，请先吊销或移到其他项目", keys)
			}
			// 已吊销的密钥留着是为了用量记录，归到默认项目。
			if _, err := tx.Exec(ctx, `UPDATE api_keys SET project=$2 WHERE project=$1`, name, defaultProject); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `DELETE FROM projects WHERE name=$1`, name)
			if err == nil && tag.RowsAffected() == 0 {
				return notFound("项目", name)
			}
			if err == nil {
				err = dropApproval(ctx, tx, name)
			}
			if err == nil { // 以后建同名的项目，额度从头算
				_, err = tx.Exec(ctx, `DELETE FROM quota_usage WHERE subject=$1 OR starts_with(subject, $2)`, wire.ProjectSubject(name), wire.PersonSubject(name, ""))
			}
			return err
		})
	}()
	if err == nil {
		s.emit(ctx, api.LevelInfo, "project/"+name, "ProjectDeleted", "删除了项目")
		s.wake()
	}
	noContent(w, r, err)
}

// MoveToProject 把一组对象移到这个项目。要么全部移完并且引用关系仍在同一个项目里，要么都不动。
func (s *Server) MoveToProject(w http.ResponseWriter, r *http.Request, name string) {
	out, err := func() (api.Project, error) {
		var in api.ProjectMove
		if err := readJSON(w, r, &in); err != nil {
			return api.Project{}, err
		}
		ctx := r.Context()
		auditOf(ctx).object = "project/" + name
		var moved []string
		err := s.locked(ctx, func(tx pgx.Tx) error {
			if err := checkNames(ctx, tx, "项目", "projects", []string{name}); err != nil {
				return err
			}
			for _, k := range []struct {
				update, what, object string
				names                []string
			}{
				{`deployments SET project=$1, version=version+1 WHERE name=$2`, "部署", "deployment/", in.Deployments},
				{`services SET project=$1, version=version+1 WHERE name=$2`, "服务", "service/", in.Services},
				{`api_keys SET project=$1, version=version+1 WHERE id=$2`, "API 密钥", "api-key/", in.ApiKeys},
				{`secrets SET project=$1, version=version+1 WHERE name=$2`, "凭据", "secret/", in.Secrets},
				{`voices SET project=$1 WHERE name=$2`, "音色", "voice/", in.Voices},
			} {
				for _, n := range k.names {
					tag, err := tx.Exec(ctx, `UPDATE `+k.update, name, n)
					if err != nil {
						return err
					}
					if tag.RowsAffected() == 0 {
						return notFound(k.what, n)
					}
					// 历史事件跟着走，新项目的成员才看得到它的来历。
					if _, err := tx.Exec(ctx, `UPDATE events SET project=$1 WHERE object=$2`, name, k.object+n); err != nil {
						return err
					}
					moved = append(moved, k.object+n)
				}
			}
			var mine []string
			if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(name), '{}') FROM api_keys WHERE id=ANY($1) AND person<>''`, nonNil(in.ApiKeys)).Scan(&mine); err != nil {
				return err
			}
			if len(mine) > 0 {
				return invalid("%s 是个人密钥，不能换项目。让他到新项目里自己建一把", mine[0])
			}
			return checkSameProject(ctx, tx)
		})
		if err != nil {
			return api.Project{}, err
		}
		if len(moved) > 0 {
			auditOf(ctx).detail = "移入 " + strings.Join(moved, " ")
			s.emit(ctx, api.LevelInfo, "project/"+name, "ObjectsMoved", "移入 "+strings.Join(moved, "、"))
			s.wake()
		}
		return s.projectView(ctx, name)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// checkSameProject 核对引用关系：服务和它的部署、部署和它的凭据、音色和限定的服务必须在同一个项目里。
func checkSameProject(ctx context.Context, tx pgx.Tx) error {
	svcs, err := store.Many[service](ctx, tx, `SELECT * FROM services ORDER BY name`)
	if err != nil {
		return err
	}
	var voice, svc string
	err = tx.QueryRow(ctx, `SELECT v.name, s.name FROM voices v JOIN services s ON s.name=ANY(v.services) WHERE s.project<>v.project ORDER BY 1, 2 LIMIT 1`).Scan(&voice, &svc)
	if err == nil {
		return conflict("音色 %s 限定了服务 %s，它们不在同一个项目里。请把它们一起移动", voice, svc)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	w := &World{}
	if err := loadDeployments(ctx, tx, w, ""); err != nil {
		return err
	}
	outside, err := getExternals(ctx, tx)
	if err != nil {
		return err
	}
	for _, v := range svcs {
		for _, t := range targetsOf(&v.Spec) {
			if p := outside[t.External]; p != nil && !slices.Contains(p.Spec.Projects, v.Project) {
				return conflict("服务 %s 用了外部来源 %s，项目 %s 没有放行。请先放行，或先从服务里去掉它", v.Name, t.External, v.Project)
			}
			if d := w.deployment(t.Deployment); d != nil && d.Project != v.Project {
				return conflict("服务 %s 在项目 %s，它指向的部署 %s 在项目 %s。请把它们一起移动", v.Name, v.Project, d.Name, d.Project)
			}
		}
	}
	for _, d := range w.Deployments {
		if v := d.Revisions[d.Revision]; v != nil {
			if err := checkSecretProject(ctx, tx, d.Project, &v.Input); err != nil {
				return conflict("部署 %s：%v。请把它们一起移动", d.Name, err)
			}
		}
	}
	return nil
}

// checkTargetsProject 要求服务指向的部署和服务在同一个项目里，外部来源放行了这个项目。
// known 是同一次提交里还没写库的部署和它的项目，externals 是还没写库的外部来源。
// old 是服务原来的样子：里面已经用着的外部来源，收回放行以后还能留着，不然改别的也改不了。请求反正由网关挡住。
func checkTargetsProject(ctx context.Context, q store.Querier, project string, sp, old *api.ServiceSpec, known map[string]string, externals map[string]*externalProvider) error {
	var outside map[string]*externalProvider
	had := targetsOf(old)
	for _, t := range targetsOf(sp) {
		if err := checkTarget(t); err != nil {
			return err
		}
		if t.External != "" {
			if outside == nil {
				var err error
				if outside, err = getExternals(ctx, q); err != nil {
					return err
				}
				maps.Copy(outside, externals)
			}
			kept := slices.ContainsFunc(had, func(x api.ServiceTarget) bool { return x.External == t.External })
			if err := checkOutside(t, project, outside, kept); err != nil {
				return err
			}
			continue
		}
		have, ok := known[t.Deployment]
		if !ok {
			err := q.QueryRow(ctx, `SELECT project FROM deployments WHERE name=$1`, t.Deployment).Scan(&have)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && !sees(ctx, have)) {
				return notFound("部署", t.Deployment)
			}
			if err != nil {
				return err
			}
		}
		if have != project {
			return invalid("部署 %s 在项目 %s，服务在项目 %s。服务只能指向本项目的部署", t.Deployment, have, project)
		}
	}
	return nil
}

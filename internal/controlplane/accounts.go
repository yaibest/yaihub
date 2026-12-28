// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	serviceTokenPrefix = "ysa-" // 和会话令牌分开，泄露时一眼认得出是什么
	maxServiceTokens   = 2      // 先换新的，再停旧的，两个就够
	maxTokenDays       = 365
	usedEvery          = "1 minute" // 最近使用时间最多多久写一次
)

var errServiceToken = &apiError{http.StatusUnauthorized, "unauthorized", "服务账号的令牌不对、已过期，或账号已停用。请让管理员在“用户与角色 → 服务账号”里换一个"}

// authenticateService 按服务账号的令牌找到账号，顺便记下用过它：换令牌时，靠这个看出旧的还有没有人用。
func (s *Server) authenticateService(ctx context.Context, token string) (*user, error) {
	hash := wire.HashKey(token)
	u, err := store.One[user](ctx, s.db, userQuery+` JOIN service_tokens k ON k.user_name=u.name WHERE k.token_hash=$1 AND k.expires_at>now() AND NOT u.disabled`, hash)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errServiceToken
	}
	if err != nil {
		return nil, err
	}
	_, err = s.db.Exec(ctx, `UPDATE service_tokens SET last_used_at=now() WHERE token_hash=$1 AND (last_used_at IS NULL OR last_used_at<now()-$2::interval)`, hash, usedEvery)
	return u.settle(), err
}

type serviceToken struct {
	ID       string     `db:"id"`
	User     string     `db:"user_name"`
	Created  time.Time  `db:"created_at"`
	Expires  time.Time  `db:"expires_at"`
	LastUsed *time.Time `db:"last_used_at"`
}

// serviceAccounts 列出服务账号和它们的令牌。name 为空表示全部。
func (s *Server) serviceAccounts(ctx context.Context, name string) ([]api.ServiceAccount, error) {
	us, err := store.Many[user](ctx, s.db, userQuery+` WHERE u.source='service' AND ($1='' OR u.name=$1) ORDER BY u.name`, name)
	if err != nil {
		return nil, err
	}
	ts, err := store.Many[serviceToken](ctx, s.db, `SELECT id, user_name, created_at, expires_at, last_used_at FROM service_tokens WHERE $1='' OR user_name=$1 ORDER BY created_at`, name)
	if err != nil {
		return nil, err
	}
	out := make([]api.ServiceAccount, len(us))
	for i, u := range us {
		x := api.ServiceAccount{Name: u.Name, Description: u.Description, Role: u.Role, AllProjects: u.AllProjects, Disabled: u.Disabled, CreatedAt: u.CreatedAt, Tokens: []api.ServiceToken{}}
		if !u.AllProjects {
			x.Projects, x.AdminProjects = u.Projects, u.Admins
		}
		for _, t := range ts {
			if t.User == u.Name {
				x.Tokens = append(x.Tokens, api.ServiceToken{Id: t.ID, CreatedAt: t.Created, ExpiresAt: t.Expires, LastUsedAt: deref(t.LastUsed)})
			}
		}
		out[i] = x
	}
	return out, nil
}

func (s *Server) serviceAccount(ctx context.Context, name string) (api.ServiceAccount, error) {
	xs, err := s.serviceAccounts(ctx, name)
	if err == nil && len(xs) == 0 {
		err = notFound("服务账号", name)
	}
	if err != nil {
		return api.ServiceAccount{}, err
	}
	return xs[0], nil
}

// ListServiceAccounts 列出服务账号。
func (s *Server) ListServiceAccounts(w http.ResponseWriter, r *http.Request) {
	out, err := s.serviceAccounts(r.Context(), "")
	reply(w, r, http.StatusOK, out, err)
}

// readServiceAccount 读出并检查提交的内容。能管哪些项目没有默认值：少写一项就管到全部，是最容易出的错。
func readServiceAccount(w http.ResponseWriter, r *http.Request) (in api.ServiceAccountInput, err error) {
	if err := readJSON(w, r, &in); err != nil {
		return in, err
	}
	scope := "全部项目"
	if !in.AllProjects {
		scope = "项目 " + strings.Join(in.Projects, "、")
	}
	a := auditOf(r.Context())
	a.object, a.detail = "service-account/"+in.Name, fmt.Sprintf("角色 %s，%s", in.Role, scope)
	if len(in.AdminProjects) > 0 {
		a.detail += "，项目管理员 " + strings.Join(in.AdminProjects, "、")
	}
	if in.Disabled {
		a.detail += "，停用"
	}
	switch {
	case !userRe.MatchString(in.Name):
		return in, invalid("名字只能包含字母、数字和 . _ @ -")
	case in.Role != api.RoleOperator && in.Role != api.RoleViewer:
		return in, invalid("服务账号的角色只能是 operator（运维）或 viewer（只读），不能是管理员")
	case in.AllProjects && len(in.Projects) > 0:
		return in, invalid("列出了项目，又选了全部项目。请只写一样")
	case !in.AllProjects && len(in.Projects) == 0:
		return in, invalid("请写明它能管哪些项目：列出几个，或选全部项目")
	case slices.ContainsFunc(in.AdminProjects, func(p string) bool { return !slices.Contains(in.Projects, p) }):
		return in, invalid("项目管理员只能选它能管的那几个项目；选了全部项目的，不能当项目管理员")
	}
	return in, nil
}

func setServiceProjects(ctx context.Context, tx pgx.Tx, in *api.ServiceAccountInput) error {
	if err := checkNames(ctx, tx, "项目", "projects", in.Projects); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM project_members WHERE user_name=$1`, in.Name); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO project_members (project, user_name, source) SELECT DISTINCT x, $1, 'service' FROM unnest($2::text[]) x`, in.Name, nonNil(in.Projects)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM member_settings WHERE user_name=$1`, in.Name); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO member_settings (project, user_name, admin) SELECT DISTINCT x, $1, true FROM unnest($2::text[]) x`, in.Name, nonNil(in.AdminProjects))
	return err
}

// CreateServiceAccount 新建服务账号。令牌另外建。
func (s *Server) CreateServiceAccount(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.ServiceAccount, error) {
		in, err := readServiceAccount(w, r)
		if err != nil {
			return api.ServiceAccount{}, err
		}
		ctx := r.Context()
		if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `INSERT INTO users (name, role, password_hash, source, subject, description, all_projects, disabled) VALUES ($1,$2,'','service',$1,$3,$4,$5) ON CONFLICT DO NOTHING`,
				in.Name, in.Role, in.Description, in.AllProjects, in.Disabled)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return conflict("名字 %s 已被一个用户或服务账号占用", in.Name)
			}
			return setServiceProjects(ctx, tx, &in)
		}); err != nil {
			return api.ServiceAccount{}, err
		}
		return s.serviceAccount(ctx, in.Name)
	}()
	reply(w, r, http.StatusCreated, out, err)
}

// UpdateServiceAccount 修改服务账号，马上生效：每个请求都重新查它的角色、项目和是否停用。
func (s *Server) UpdateServiceAccount(w http.ResponseWriter, r *http.Request, name string) {
	out, err := func() (api.ServiceAccount, error) {
		in, err := readServiceAccount(w, r)
		if err != nil {
			return api.ServiceAccount{}, err
		}
		ctx := r.Context()
		if in.Name != name {
			return api.ServiceAccount{}, invalid("不能改名。请新建一个，换过去以后再删掉旧的")
		}
		if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE users SET role=$2, description=$3, all_projects=$4, disabled=$5 WHERE name=$1 AND source='service'`, name, in.Role, in.Description, in.AllProjects, in.Disabled)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return notFound("服务账号", name)
			}
			return setServiceProjects(ctx, tx, &in)
		}); err != nil {
			return api.ServiceAccount{}, err
		}
		return s.serviceAccount(ctx, name)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// DeleteServiceAccount 删除服务账号，它的令牌马上失效。
func (s *Server) DeleteServiceAccount(w http.ResponseWriter, r *http.Request, name string) {
	auditOf(r.Context()).object = "service-account/" + name
	tag, err := s.db.Exec(r.Context(), `DELETE FROM users WHERE name=$1 AND source='service'`, name)
	if err == nil && tag.RowsAffected() == 0 {
		err = notFound("服务账号", name)
	}
	noContent(w, r, err)
}

// CreateServiceToken 给服务账号建一个令牌，明文只返回这一次。
func (s *Server) CreateServiceToken(w http.ResponseWriter, r *http.Request, name string) {
	out, err := func() (api.ServiceTokenCreated, error) {
		var in api.ServiceTokenInput
		if err := readJSON(w, r, &in); err != nil {
			return api.ServiceTokenCreated{}, err
		}
		ctx := r.Context()
		a := auditOf(ctx)
		a.object = "service-account/" + name
		if in.Days < 1 || in.Days > maxTokenDays {
			return api.ServiceTokenCreated{}, invalid("请写明有效多少天，1–%d", maxTokenDays)
		}
		id, token := wire.ReplicaID(), wire.NewSecret(serviceTokenPrefix)
		out := api.ServiceTokenCreated{Id: id, Token: token, ExpiresAt: time.Now().AddDate(0, 0, in.Days)}
		a.detail = fmt.Sprintf("新建令牌 %s，有效 %d 天", id, in.Days)
		return out, s.db.Tx(ctx, func(tx pgx.Tx) error {
			var locked string // 锁住账号，同时来两个请求也不会超过上限
			if err := tx.QueryRow(ctx, `SELECT name FROM users WHERE name=$1 AND source='service' FOR UPDATE`, name).Scan(&locked); errors.Is(err, pgx.ErrNoRows) {
				return notFound("服务账号", name)
			} else if err != nil {
				return err
			}
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM service_tokens WHERE user_name=$1 AND expires_at>now()`, name).Scan(&n); err != nil {
				return err
			}
			if n >= maxServiceTokens {
				return conflict("已经有 %d 个令牌在用。先吊销不用的那个，再建新的", n)
			}
			_, err := tx.Exec(ctx, `INSERT INTO service_tokens (id, user_name, token_hash, expires_at) VALUES ($1,$2,$3,$4)`, id, name, wire.HashKey(token), out.ExpiresAt)
			return err
		})
	}()
	reply(w, r, http.StatusCreated, out, err)
}

// DeleteServiceToken 吊销一个令牌，马上失效。
func (s *Server) DeleteServiceToken(w http.ResponseWriter, r *http.Request, name, id string) {
	a := auditOf(r.Context())
	a.object, a.detail = "service-account/"+name, "吊销令牌 "+id
	tag, err := s.db.Exec(r.Context(), `DELETE FROM service_tokens WHERE id=$2 AND user_name=$1`, name, id)
	if err == nil && tag.RowsAffected() == 0 {
		err = notFound("令牌", id)
	}
	noContent(w, r, err)
}

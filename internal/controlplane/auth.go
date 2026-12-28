// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	sessionLife = 24 * time.Hour
	minPassword = 10
	// AdminUser 是安装时创建的第一个管理员。
	AdminUser = "admin"
)

type user struct {
	Name       string     `db:"name"`
	Role       api.Role   `db:"role"`
	Hash       string     `db:"password_hash"`
	MustChange bool       `db:"must_change"`
	Disabled   bool       `db:"disabled"`
	CreatedAt  time.Time  `db:"created_at"`
	LastLogin  *time.Time `db:"last_login_at"`

	Source    api.UserSource `db:"source"`
	Subject   string         `db:"subject"`
	Projects  []string       `db:"projects"`       // 所在的全部项目；通过鉴权之后，只剩没有停用他的
	Admins    []string       `db:"admin_projects"` // 其中他是项目管理员的
	Suspended []string       `db:"suspended"`      // 其中停用了他的

	Lost string `db:"lost_reason"` // 和 LDAP 核对时，为什么不能再用了

	Description string `db:"description"` // 下面两项只有服务账号用
	AllProjects bool   `db:"all_projects"`
}

// userQuery 读出用户和他所在的项目。能管全部项目的服务账号，每次都现查有哪些项目。
const userQuery = `SELECT u.*, CASE WHEN u.all_projects THEN (SELECT coalesce(array_agg(name ORDER BY name), '{}') FROM projects)
	ELSE (SELECT coalesce(array_agg(DISTINCT m.project ORDER BY m.project), '{}') FROM project_members m WHERE m.user_name=u.name) END AS projects,
	(SELECT coalesce(array_agg(x.project ORDER BY x.project), '{}') FROM member_settings x WHERE x.user_name=u.name AND x.admin AND EXISTS (SELECT 1 FROM project_members m WHERE m.project=x.project AND m.user_name=u.name)) AS admin_projects,
	(SELECT coalesce(array_agg(x.project), '{}') FROM member_settings x WHERE x.user_name=u.name AND x.disabled) AS suspended FROM users u`

// settle 去掉停用了他的项目：在那里他什么都看不到、做不了，和不在里面一样。
func (u *user) settle() *user {
	out := func(p string) bool { return slices.Contains(u.Suspended, p) }
	u.Projects, u.Admins = slices.DeleteFunc(u.Projects, out), slices.DeleteFunc(u.Admins, out)
	return u
}

// manages 判断他能不能管一个项目的成员和密钥。
func (u *user) manages(project string) bool {
	return u.Role == api.RoleAdmin || slices.Contains(u.Admins, project)
}

// paused 说明他的个人密钥为什么都暂停了。停用的不用说，状态里已经写着。
func (u *user) paused(idle int) string {
	last := u.CreatedAt
	if u.LastLogin != nil {
		last = *u.LastLogin
	}
	switch {
	case u.Disabled || u.Source == api.UserService:
		return ""
	case u.Lost != "":
		return u.Lost
	case time.Since(last) > time.Duration(idle)*24*time.Hour:
		return fmt.Sprintf("超过 %d 天没有登录", idle)
	}
	return ""
}

func (u *user) view() api.User {
	return api.User{Name: u.Name, Role: u.Role, Source: u.Source, Projects: u.Projects, AdminProjects: u.Admins, Disabled: u.Disabled, MustChangePassword: u.MustChange, CreatedAt: u.CreatedAt, LastLoginAt: deref(u.LastLogin)}
}

func randomPassword() string {
	const chars = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	var b strings.Builder
	for range 16 {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		b.WriteByte(chars[n.Int64()])
	}
	return b.String()
}

func hashPassword(p string) (string, error) {
	if len([]rune(p)) < minPassword {
		return "", invalid("密码至少 %d 个字符", minPassword)
	}
	if len(p) > 72 {
		return "", invalid("密码最长 72 字节")
	}
	b, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.DefaultCost)
	return string(b), err
}

// seedAdmin 在没有任何用户时创建管理员，初始密码只打印一次。
func (s *Server) seedAdmin(ctx context.Context) error {
	var n int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n); err != nil || n > 0 {
		return err
	}
	p := randomPassword()
	h, err := hashPassword(p)
	if err != nil {
		return err
	}
	tag, err := s.db.Exec(ctx, `INSERT INTO users (name, role, password_hash, must_change) VALUES ($1,'admin',$2,true) ON CONFLICT DO NOTHING`, AdminUser, h)
	if err == nil && tag.RowsAffected() == 1 {
		slog.Warn("已创建管理员账号，初始密码只显示这一次，首次登录后必须修改", "address", s.cfg.PublicURL, "username", AdminUser, "password", p)
	}
	return err
}

// ResetPassword 重置密码并返回新的临时密码。只能在控制节点上通过命令行调用。
func ResetPassword(ctx context.Context, db *store.DB, name string) (string, error) {
	p := randomPassword()
	h, err := hashPassword(p)
	if err != nil {
		return "", err
	}
	tag, err := db.Exec(ctx, `UPDATE users SET password_hash=$2, must_change=true, disabled=false WHERE name=$1 AND source='local'`, name, h)
	if err == nil && tag.RowsAffected() == 0 {
		return "", notFound("本地用户", name)
	}
	if err == nil {
		_, err = db.Exec(ctx, `DELETE FROM sessions WHERE user_name=$1`, name)
	}
	return p, err
}

var errUnauthorized = &apiError{http.StatusUnauthorized, "unauthorized", "没有登录，或登录已过期。请重新登录"}

func (s *Server) authenticate(ctx context.Context, token string) (*user, error) {
	if token == "" {
		return nil, errUnauthorized
	}
	ctx, cancel := context.WithTimeout(ctx, store.Timeout)
	defer cancel()
	if strings.HasPrefix(token, serviceTokenPrefix) {
		return s.authenticateService(ctx, token)
	}
	u, err := store.One[user](ctx, s.db, userQuery+` JOIN sessions s ON u.name=s.user_name WHERE s.token_hash=$1 AND s.expires_at>now() AND NOT u.disabled`, wire.HashKey(token))
	if errors.Is(err, store.ErrNotFound) {
		return nil, errUnauthorized
	}
	return u.settle(), err
}

// loginGuard 限制密码猜测：同一账号或同一来源连续失败 5 次后等 1 分钟。
type loginGuard struct {
	mu   sync.Mutex
	fail map[string]*loginFailures
}
type loginFailures struct {
	n    int
	last time.Time
}

func newLoginGuard() *loginGuard { return &loginGuard{fail: map[string]*loginFailures{}} }

func (g *loginGuard) blocked(keys ...string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k, f := range g.fail {
		if time.Since(f.last) > time.Minute {
			delete(g.fail, k)
		}
	}
	for _, k := range keys {
		if f := g.fail[k]; f != nil && f.n >= 5 {
			return true
		}
	}
	return false
}

func (g *loginGuard) record(ok bool, keys ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, k := range keys {
		if ok {
			delete(g.fail, k)
			continue
		}
		f := g.fail[k]
		if f == nil {
			f = &loginFailures{}
			g.fail[k] = f
		}
		f.n, f.last = f.n+1, time.Now()
	}
}

// 用户不存在时也做一次哈希，避免从耗时看出账号是否存在。
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("yaihub-dummy"), bcrypt.DefaultCost)

// Login 实现登录。
func (s *Server) Login(w http.ResponseWriter, r *http.Request) {
	var in api.Login
	if err := readJSON(w, r, &in); err != nil {
		writeError(w, r, err)
		return
	}
	a := auditOf(r.Context())
	a.object, a.user = "user/"+in.Username, &user{Name: in.Username}
	keys := []string{"u:" + in.Username, "ip:" + clientIP(r)}
	if s.logins.blocked(keys...) {
		writeError(w, r, &apiError{http.StatusTooManyRequests, "unauthorized", "登录失败次数过多，请 1 分钟后再试"})
		return
	}
	out, err := s.login(r.Context(), in)
	// 身份系统连不上、没有角色都不是猜密码。
	var e *apiError
	if err == nil || (errors.As(err, &e) && e.status == http.StatusUnauthorized) {
		s.logins.record(err == nil, keys...)
	}
	reply(w, r, http.StatusOK, out, err)
}

// login 校验用户名和密码。本地账号只认本地密码，所以 LDAP 出问题时本地管理员照样能登录；其余的交给 LDAP。
func (s *Server) login(ctx context.Context, in api.Login) (api.LoginResult, error) {
	u, err := store.One[user](ctx, s.db, `SELECT * FROM users WHERE name=$1`, in.Username)
	found := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return api.LoginResult{}, err
	}
	name := u.Name
	if (!found || u.Source == api.UserLdap) && s.globalSettings().Identity.Ldap.Enabled {
		if name, err = s.ldapLogin(ctx, in.Username, in.Password); err != nil {
			return api.LoginResult{}, err
		}
	} else {
		hash := []byte(u.Hash)
		if !found || u.Source != api.UserLocal {
			hash = dummyHash
		}
		if bcrypt.CompareHashAndPassword(hash, []byte(in.Password)) != nil || !found || u.Source != api.UserLocal || u.Disabled {
			return api.LoginResult{}, errBadPassword
		}
	}
	token, exp, err := s.newSession(ctx, name)
	return api.LoginResult{Token: token, MustChangePassword: u.MustChange, ExpiresAt: exp}, err
}

// Logout 实现退出登录。
func (s *Server) Logout(w http.ResponseWriter, r *http.Request) {
	_, err := s.db.Exec(r.Context(), `DELETE FROM sessions WHERE token_hash=$1`, wire.HashKey(bearer(r)))
	noContent(w, r, err)
}

// GetMe 返回当前用户。
func (s *Server) GetMe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, auditOf(r.Context()).user.view())
}

// ChangePassword 修改自己的密码，其他会话全部失效。
func (s *Server) ChangePassword(w http.ResponseWriter, r *http.Request) {
	noContent(w, r, func() error {
		var in api.PasswordChange
		if err := readJSON(w, r, &in); err != nil {
			return err
		}
		u := auditOf(r.Context()).user
		auditOf(r.Context()).object = "user/" + u.Name
		switch u.Source {
		case api.UserLocal:
		case api.UserService:
			return invalid("服务账号没有密码，只有令牌")
		default:
			return invalid("你用的是企业账号，请在企业身份系统里修改密码")
		}
		if bcrypt.CompareHashAndPassword([]byte(u.Hash), []byte(in.OldPassword)) != nil {
			return invalid("原密码不对")
		}
		if in.OldPassword == in.NewPassword {
			return invalid("新密码不能和原密码相同")
		}
		h, err := hashPassword(in.NewPassword)
		if err != nil {
			return err
		}
		return s.db.Tx(r.Context(), func(tx pgx.Tx) error {
			if _, err := tx.Exec(r.Context(), `UPDATE users SET password_hash=$2, must_change=false WHERE name=$1`, u.Name, h); err != nil {
				return err
			}
			_, err := tx.Exec(r.Context(), `DELETE FROM sessions WHERE user_name=$1 AND token_hash<>$2`, u.Name, wire.HashKey(bearer(r)))
			return err
		})
	}())
}

// ListUsers 列出用户。
func (s *Server) ListUsers(w http.ResponseWriter, r *http.Request) {
	us, err := store.Many[user](r.Context(), s.db, userQuery+` WHERE u.source<>'service' ORDER BY u.name`)
	out := make([]api.User, len(us))
	idle := s.idle()
	for i := range us {
		out[i] = us[i].view()
		out[i].Paused = us[i].paused(idle)
	}
	reply(w, r, http.StatusOK, out, err)
}

var errBadRole = invalid("角色应为 admin、operator、viewer 或 user")

var userRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@-]{0,63}$`)

// CreateUser 新建用户，首次登录必须改密码。
func (s *Server) CreateUser(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.User, error) {
		var in api.UserInput
		if err := readJSON(w, r, &in); err != nil {
			return api.User{}, err
		}
		auditOf(r.Context()).object = "user/" + in.Name
		auditOf(r.Context()).detail = "角色 " + string(in.Role)
		if !userRe.MatchString(in.Name) {
			return api.User{}, invalid("用户名只能包含字母、数字和 . _ @ -")
		}
		if !in.Role.Valid() {
			return api.User{}, errBadRole
		}
		h, err := hashPassword(in.Password)
		if err != nil {
			return api.User{}, err
		}
		if in.Projects == nil && in.Role != api.RoleAdmin {
			in.Projects = []string{defaultProject}
		}
		if err := s.db.Tx(r.Context(), func(tx pgx.Tx) error {
			tag, err := tx.Exec(r.Context(), `INSERT INTO users (name, role, password_hash, must_change, disabled) VALUES ($1,$2,$3,true,$4) ON CONFLICT DO NOTHING`, in.Name, in.Role, h, in.Disabled)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return conflict("名字 %s 已被一个用户或服务账号占用", in.Name)
			}
			return setProjects(r.Context(), tx, in.Name, in.Projects)
		}); err != nil {
			return api.User{}, err
		}
		s.wake()
		return s.userView(r.Context(), in.Name)
	}()
	reply(w, r, http.StatusCreated, out, err)
}

func (s *Server) userView(ctx context.Context, name string) (api.User, error) {
	u, err := store.One[user](ctx, s.db, userQuery+` WHERE u.name=$1`, name)
	return u.view(), orNotFound(err, "用户", name)
}

// setProjects 换掉由管理员指定的项目；nil 表示不改。
func setProjects(ctx context.Context, tx pgx.Tx, name string, projects []string) error {
	if projects == nil {
		return nil
	}
	if err := checkNames(ctx, tx, "项目", "projects", projects); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM project_members WHERE user_name=$1 AND source='manual'`, name); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO project_members (project, user_name) SELECT x, $1 FROM unnest($2::text[]) x ON CONFLICT DO NOTHING`, name, projects); err != nil {
		return err
	}
	return forgetMarks(ctx, tx)
}

// keepAdmin 保证至少留一个可用的本地管理员：企业身份系统出问题时，靠他进来处理。
func keepAdmin(ctx context.Context, tx pgx.Tx) error {
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE role='admin' AND source='local' AND NOT disabled`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return invalid("至少要保留一个可用的本地管理员")
	}
	return nil
}

// UpdateUser 修改角色、停用或重置密码。
func (s *Server) UpdateUser(w http.ResponseWriter, r *http.Request, name string) {
	out, err := func() (api.User, error) {
		var in api.UserInput
		if err := readJSON(w, r, &in); err != nil {
			return api.User{}, err
		}
		a := auditOf(r.Context())
		a.object, a.detail = "user/"+name, "角色 "+string(in.Role)
		if in.Disabled {
			a.detail += "，停用"
		}
		if in.Password != "" {
			a.detail += "，重置密码"
		}
		if in.Projects != nil {
			a.detail += "，项目 " + strings.Join(in.Projects, "、")
		}
		if !in.Role.Valid() {
			return api.User{}, errBadRole
		}
		var hash string
		if in.Password != "" {
			h, err := hashPassword(in.Password)
			if err != nil {
				return api.User{}, err
			}
			hash = h
		}
		err := s.locked(r.Context(), func(tx pgx.Tx) error {
			old, err := store.One[user](r.Context(), tx, `SELECT * FROM users WHERE name=$1 AND source<>'service'`, name)
			if err != nil {
				return orNotFound(err, "用户", name)
			}
			if old.Source != api.UserLocal && (hash != "" || in.Role != old.Role) {
				return invalid("企业账号的密码在企业身份系统里改，角色由用户组映射决定，不能在这里修改")
			}
			if err := setProjects(r.Context(), tx, name, in.Projects); err != nil {
				return err
			}
			tag, err := tx.Exec(r.Context(), `UPDATE users SET role=$2, disabled=$3, password_hash=CASE WHEN $4='' THEN password_hash ELSE $4 END, must_change=must_change OR $4<>'' WHERE name=$1`, name, in.Role, in.Disabled, hash)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return notFound("用户", name)
			}
			if in.Disabled || hash != "" {
				if _, err := tx.Exec(r.Context(), `DELETE FROM sessions WHERE user_name=$1`, name); err != nil {
					return err
				}
			}
			return keepAdmin(r.Context(), tx)
		})
		if err != nil {
			return api.User{}, err
		}
		s.wake()
		return s.userView(r.Context(), name)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// DeleteUser 删除用户，他的个人密钥永久吊销，用量记录保留。
func (s *Server) DeleteUser(w http.ResponseWriter, r *http.Request, name string) {
	auditOf(r.Context()).object = "user/" + name
	err := s.locked(r.Context(), func(tx pgx.Tx) error {
		tag, err := tx.Exec(r.Context(), `DELETE FROM users WHERE name=$1 AND source<>'service'`, name)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return notFound("用户", name)
		}
		if tag, err = tx.Exec(r.Context(), `UPDATE api_keys SET revoked=true, version=version+1 WHERE person=$1 AND NOT revoked`, name); err != nil {
			return err
		}
		if n := tag.RowsAffected(); n > 0 {
			auditOf(r.Context()).detail = fmt.Sprintf("吊销了他的 %d 把个人密钥", n)
		}
		return keepAdmin(r.Context(), tx)
	})
	if err == nil {
		s.wake()
	}
	noContent(w, r, err)
}

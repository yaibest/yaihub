// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-ldap/ldap/v3"
	"github.com/jackc/pgx/v5"
	"golang.org/x/net/http/httpproxy"
	"golang.org/x/oauth2"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	ssoCookie     = "__Host-yaihub-sso"
	ssoLife       = 10 * time.Minute // 从点按钮到在企业身份系统登录完
	exchangeLife  = time.Minute
	outboundLimit = 10 * time.Second
	defaultFilter = "(&(objectClass=person)(uid={username}))"
)

// person 是外部身份系统确认过的一个人。
type person struct {
	source   api.UserSource
	subject  string // 改名后不变的标识
	username string
	groups   []string
	locked   bool // 账号在那边已停用
}

// ---------- 对外连接 ----------

// trustPool 是系统信任的 CA 加上全局设置里的内部 CA。
func (s *Server) trustPool(ctx context.Context) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	ca, err := s.internalCA(ctx)
	if err == nil && ca != "" {
		pool.AppendCertsFromPEM([]byte(ca))
	}
	return pool, err
}

// internalCA 返回全局设置里的内部 CA，没有设时为空。
func (s *Server) internalCA(ctx context.Context) (string, error) {
	name := s.globalSettings().Env.CaSecret
	if name == "" {
		return "", nil
	}
	_, v, err := s.openSecret(ctx, s.db, name)
	if err == nil && !x509.NewCertPool().AppendCertsFromPEM([]byte(v)) {
		err = fmt.Errorf("凭据 %s 里没有可用的 PEM 证书", name)
	}
	return v, err
}

// outbound 是控制面访问企业身份系统、推送渠道、日志系统用的客户端：信任内部 CA，走全局设置里的代理，不跟随跳转。
func (s *Server) outbound(ctx context.Context) (*http.Client, error) {
	pool, err := s.trustPool(ctx)
	if err != nil {
		return nil, err
	}
	env := s.globalSettings().Env
	proxy := (&httpproxy.Config{HTTPProxy: env.HttpProxy, HTTPSProxy: env.HttpsProxy, NoProxy: env.NoProxy}).ProxyFunc()
	return &http.Client{Timeout: outboundLimit, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			Proxy: func(r *http.Request) (*url.URL, error) { return proxy(r.URL) }, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext}}, nil
}

// ---------- 设置 ----------

func checkIdentity(ctx context.Context, q store.Querier, in *api.Identity) error {
	o, l := &in.Oidc, &in.Ldap
	if o.Enabled {
		if u, err := url.Parse(o.Issuer); err != nil || u.Scheme != "https" || u.Host == "" {
			return invalid("单点登录的 issuer 应为 https:// 开头的地址")
		}
		if o.ClientId == "" {
			return invalid("请填写单点登录的 clientId")
		}
	}
	if l.Enabled {
		u, err := url.Parse(l.Url)
		if err != nil || u.Host == "" || (u.Scheme != "ldaps" && u.Scheme != "ldap") {
			return invalid("LDAP 地址应为 ldaps:// 或 ldap:// 开头的地址")
		}
		if l.BaseDn == "" {
			return invalid("请填写 LDAP 的 baseDn")
		}
		if (l.BindDn == "") != (l.BindSecret == "") {
			return invalid("LDAP 的 bindDn 和 bindSecret 要一起填写")
		}
		for name, f := range map[string]string{"userFilter": orElse(l.UserFilter, defaultFilter), "groupFilter": orElse(l.GroupFilter, "(member={dn})")} {
			want := map[string]string{"userFilter": "{username}", "groupFilter": "{dn}"}[name]
			if !strings.Contains(f, want) {
				return invalid("%s 里要有 %s", name, want)
			}
			if _, err := ldap.CompileFilter(strings.ReplaceAll(f, want, "x")); err != nil {
				return invalid("%s 不是合法的 LDAP 过滤条件：%v", name, err)
			}
		}
	}
	for _, ref := range []string{o.ClientSecret, l.BindSecret} {
		if err := checkSecret(ctx, q, ref, ""); err != nil {
			return err
		}
	}
	for _, r := range in.GroupRules {
		if strings.TrimSpace(r.Group) == "" || !r.Role.Valid() {
			return invalid("用户组映射要写明用户组和角色")
		}
		if err := checkNames(ctx, q, "项目", "projects", r.Projects); err != nil {
			return err
		}
	}
	if in.DefaultRole != api.NoDefaultRole && !in.DefaultRole.Valid() {
		return invalid("没有匹配用户组时的角色只能是使用者、只读或运维，或者不允许登录")
	}
	if in.DefaultRole == api.NoDefaultRole && len(in.DefaultProjects) > 0 {
		return invalid("默认项目是给用默认角色进来的人的。请先选默认角色，或者去掉默认项目")
	}
	if in.IdleDays < 0 || in.IdleDays > 365 {
		return invalid("多少天没登录就暂停个人密钥，应在 1–365 之间；0 表示默认的 %d 天", idleDays)
	}
	return checkNames(ctx, q, "项目", "projects", in.DefaultProjects)
}

func orElse(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// sameGroup 判断用户组是否匹配规则。LDAP 的规则写完整 DN 时按 DN 比较，否则只比 CN。
func sameGroup(source api.UserSource, rule, group string) bool {
	if source != api.UserLdap {
		return rule == group
	}
	g, err := ldap.ParseDN(group)
	if err != nil {
		return strings.EqualFold(rule, group)
	}
	if r, err := ldap.ParseDN(rule); err == nil && strings.Contains(rule, "=") {
		return r.EqualFold(g)
	}
	return len(g.RDNs) > 0 && len(g.RDNs[0].Attributes) > 0 && strings.EqualFold(g.RDNs[0].Attributes[0].Type, "cn") && strings.EqualFold(g.RDNs[0].Attributes[0].Value, rule)
}

// mapGroups 把用户组换成角色和项目。角色取匹配到的最高的，项目取并集；都没匹配时用默认角色和默认项目。
func mapGroups(set *api.Identity, source api.UserSource, groups []string) (api.Role, []string) {
	var role api.Role
	projects, matched := map[string]bool{}, false
	for _, r := range set.GroupRules {
		if !slices.ContainsFunc(groups, func(g string) bool { return sameGroup(source, r.Group, g) }) {
			continue
		}
		matched = true
		if roleRank[r.Role] > roleRank[role] {
			role = r.Role
		}
		for _, p := range r.Projects {
			projects[p] = true
		}
	}
	if !matched {
		return api.Role(set.DefaultRole), set.DefaultProjects
	}
	return role, slices.Sorted(maps.Keys(projects))
}

// ---------- 账号 ----------

var errNoRole = &apiError{http.StatusForbidden, "forbidden", "你的账号没有权限登录：所在的用户组都没有对应的角色。请联系管理员"}

// admit 让外部身份系统确认过的人进来：第一次登录时建账号，每次登录都按用户组更新角色和项目。
// 外部账号永远不会顶替同名的本地账号，也不会顶替另一个人的外部账号。
func (s *Server) admit(ctx context.Context, p person) (string, error) {
	set := s.globalSettings().Identity
	role, projects := mapGroups(&set, p.source, p.groups)
	if role == "" {
		return "", errNoRole
	}
	if !userRe.MatchString(p.username) {
		return "", invalid("企业账号的用户名 %q 含有不支持的字符", p.username)
	}
	name := p.username
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		u, err := store.One[user](ctx, tx, `SELECT * FROM users WHERE source=$1 AND subject=$2 FOR UPDATE`, p.source, p.subject)
		switch {
		case err == nil:
			if name = u.Name; u.Disabled {
				return forbidden("账号已停用，请联系管理员")
			}
		case errors.Is(err, store.ErrNotFound):
			tag, err := tx.Exec(ctx, `INSERT INTO users (name, role, password_hash, source, subject) VALUES ($1,$2,'',$3,$4) ON CONFLICT DO NOTHING`, name, role, p.source, p.subject)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return conflict("用户名 %s 已被另一个账号使用。请联系管理员", name)
			}
		default:
			return err
		}
		if err := placePerson(ctx, tx, name, role, projects); err != nil {
			return err
		}
		return forgetMarks(ctx, tx)
	})
	if err == nil {
		s.wake() // 个人密钥能用的范围可能变了
	}
	return name, err
}

// placePerson 按用户组换掉一个人的角色和项目。管理员另外指定的项目不动。
func placePerson(ctx context.Context, tx pgx.Tx, name string, role api.Role, projects []string) error {
	if _, err := tx.Exec(ctx, `UPDATE users SET role=$2, lost_reason='' WHERE name=$1`, name, role); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM project_members WHERE user_name=$1 AND source='directory'`, name); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO project_members (project, user_name, source) SELECT name, $1, 'directory' FROM projects WHERE name=ANY($2)`, name, nonNil(projects))
	return err
}

// newSession 给用户发一个会话令牌。
func (s *Server) newSession(ctx context.Context, name string) (string, time.Time, error) {
	token, exp := wire.NewSecret("ys-"), time.Now().Add(sessionLife)
	var idle bool
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT coalesce(last_login_at, created_at)<now()-make_interval(days=>$2) FROM users WHERE name=$1`, name, s.idle()).Scan(&idle); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO sessions (token_hash, user_name, expires_at) VALUES ($1,$2,$3)`, wire.HashKey(token), name, exp); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE users SET last_login_at=now() WHERE name=$1`, name)
		return err
	})
	if err == nil && idle {
		s.wake() // 太久没登录而暂停的个人密钥，马上恢复
	}
	return token, exp, err
}

// GetLoginMethods 告诉登录页能用哪些方式。
func (s *Server) GetLoginMethods(w http.ResponseWriter, _ *http.Request) {
	set := s.globalSettings().Identity
	out := api.LoginMethods{Ldap: set.Ldap.Enabled}
	if set.Oidc.Enabled {
		out.Oidc = orElse(set.Oidc.Title, "企业账号登录")
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- OIDC ----------

// ssoState 加密后放在浏览器的 Cookie 里：既不用在库里存没登录的人的状态，也把这次登录绑在这个浏览器上。
type ssoState struct {
	State     string    `json:"state"`
	Nonce     string    `json:"nonce"`
	Verifier  string    `json:"verifier"`
	Port      int       `json:"port,omitempty"`
	Challenge string    `json:"challenge,omitempty"`
	Expires   time.Time `json:"expires"`
}

func (s *Server) oidcClient(ctx context.Context, set api.OidcSettings) (context.Context, *oidc.Provider, *oauth2.Config, error) {
	c, err := s.outbound(ctx)
	if err != nil {
		return ctx, nil, nil, err
	}
	ctx = oidc.ClientContext(ctx, c)
	p, err := oidc.NewProvider(ctx, set.Issuer)
	if err != nil {
		return ctx, nil, nil, err
	}
	cfg := &oauth2.Config{ClientID: set.ClientId, Endpoint: p.Endpoint(), RedirectURL: strings.TrimRight(s.cfg.PublicURL, "/") + apiPrefix + "/auth/oidc/callback", Scopes: set.Scopes}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{oidc.ScopeOpenID, "profile", "email"}
	}
	if set.ClientSecret != "" {
		if _, cfg.ClientSecret, err = s.openSecret(ctx, s.db, set.ClientSecret); err != nil {
			return ctx, nil, nil, err
		}
	}
	return ctx, p, cfg, nil
}

// backToLogin 带着结果回到登录页；命令行登录时回到本机监听的端口。参数放在 # 后面，不会进入任何服务器的日志。
func backToLogin(w http.ResponseWriter, r *http.Request, port int, key, value string) {
	q := url.Values{key: {value}}.Encode()
	target := "/#/login?" + q
	if port > 0 {
		target = "http://127.0.0.1:" + strconv.Itoa(port) + "/?" + q
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusFound)
}

// OidcLogin 跳转到企业身份系统：授权码方式，加 PKCE、state、nonce。
func (s *Server) OidcLogin(w http.ResponseWriter, r *http.Request, p api.OidcLoginParams) {
	set := s.globalSettings().Identity.Oidc
	if !set.Enabled {
		backToLogin(w, r, 0, "error", "没有启用单点登录")
		return
	}
	if p.Port != 0 || p.Challenge != "" {
		if _, err := hex.DecodeString(p.Challenge); err != nil || len(p.Challenge) != 64 || p.Port < 1024 || p.Port > 65535 {
			writeError(w, r, invalid("命令行登录的参数不对"))
			return
		}
	}
	_, _, cfg, err := s.oidcClient(r.Context(), set)
	if err != nil {
		slog.Error("连不上企业身份系统", "issuer", set.Issuer, "err", err)
		backToLogin(w, r, p.Port, "error", "连不上企业身份系统，请稍后再试；本地账号仍可登录")
		return
	}
	st := ssoState{State: wire.NewSecret(""), Nonce: wire.NewSecret(""), Verifier: oauth2.GenerateVerifier(), Port: p.Port, Challenge: p.Challenge, Expires: time.Now().Add(ssoLife)}
	http.SetCookie(w, &http.Cookie{Name: ssoCookie, Value: base64.RawURLEncoding.EncodeToString(s.box.Seal("sso", string(store.JSON(st)))), Path: "/", MaxAge: int(ssoLife.Seconds()), Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, cfg.AuthCodeURL(st.State, oidc.Nonce(st.Nonce), oauth2.S256ChallengeOption(st.Verifier)), http.StatusFound)
}

func (s *Server) readSSOCookie(r *http.Request) (st ssoState, ok bool) {
	c, err := r.Cookie(ssoCookie)
	if err != nil {
		return st, false
	}
	b, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return st, false
	}
	v, err := s.box.Open("sso", b)
	return st, err == nil && json.Unmarshal([]byte(v), &st) == nil && time.Now().Before(st.Expires)
}

// OidcCallback 校验企业身份系统的回答，成功后带着一次性代码回到登录页。
func (s *Server) OidcCallback(w http.ResponseWriter, r *http.Request, p api.OidcCallbackParams) {
	st, ok := s.readSSOCookie(r)
	http.SetCookie(w, &http.Cookie{Name: ssoCookie, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	if !ok || p.State == "" || subtle.ConstantTimeCompare([]byte(p.State), []byte(st.State)) != 1 {
		backToLogin(w, r, 0, "error", "登录已超时，或不是从这个浏览器发起的。请重新登录")
		return
	}
	a := auditOf(r.Context())
	who, err := s.oidcFinish(r.Context(), p, st)
	a.user, a.object = &user{Name: orElse(who.username, "-")}, "user/"+orElse(who.username, "-")
	var name string
	if err == nil {
		name, err = s.admit(r.Context(), who)
	}
	if err != nil {
		msg := "登录失败。请重试；仍失败时联系管理员"
		var e *apiError
		if errors.As(err, &e) {
			msg = e.message
		} else {
			slog.Warn("单点登录失败", "err", err)
		}
		a.detail = "单点登录失败"
		s.audit(r, "GET /auth/oidc/callback", a, http.StatusUnauthorized)
		backToLogin(w, r, st.Port, "error", msg)
		return
	}
	code := wire.NewSecret("yc-")
	if _, err := s.db.Exec(r.Context(), `INSERT INTO login_flows (id_hash, kind, data, expires_at) VALUES ($1,'exchange',$2,$3)`, wire.HashKey(code), exchange{User: name, Challenge: st.Challenge}, time.Now().Add(exchangeLife)); err != nil {
		slog.Error("保存单点登录结果失败", "err", err)
		backToLogin(w, r, st.Port, "error", "控制面内部错误，请稍后再试")
		return
	}
	backToLogin(w, r, st.Port, "code", code)
}

// oidcFinish 用授权码换令牌，校验签名、受众、有效期和 nonce，读出用户名和用户组。
func (s *Server) oidcFinish(ctx context.Context, in api.OidcCallbackParams, st ssoState) (person, error) {
	who := person{source: api.UserOidc}
	set := s.globalSettings().Identity.Oidc
	if !set.Enabled {
		return who, forbidden("没有启用单点登录")
	}
	if in.Error != "" || in.Code == "" {
		return who, &apiError{http.StatusUnauthorized, "unauthorized", "企业身份系统没有同意这次登录"}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*outboundLimit)
	defer cancel()
	ctx, provider, cfg, err := s.oidcClient(ctx, set)
	if err != nil {
		return who, err
	}
	tok, err := cfg.Exchange(ctx, in.Code, oauth2.VerifierOption(st.Verifier))
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) { // 原始错误里有对方的完整回答，不写进日志
			return who, fmt.Errorf("用授权码换令牌失败：HTTP %d %s", re.Response.StatusCode, re.ErrorCode)
		}
		return who, err
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return who, errors.New("对方没有返回 id_token")
	}
	id, err := provider.VerifierContext(ctx, &oidc.Config{ClientID: set.ClientId}).Verify(ctx, raw)
	if err != nil {
		return who, err
	}
	if subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(st.Nonce)) != 1 {
		return who, errors.New("nonce 对不上")
	}
	claims := map[string]any{}
	if err := id.Claims(&claims); err != nil {
		return who, err
	}
	nameClaim, groupClaim := orElse(set.UsernameClaim, "preferred_username"), orElse(set.GroupsClaim, "groups")
	if (claims[nameClaim] == nil || claims[groupClaim] == nil) && provider.UserInfoEndpoint() != "" {
		if info, err := provider.UserInfo(ctx, oauth2.StaticTokenSource(tok)); err == nil && info.Subject == id.Subject {
			more := map[string]any{}
			if info.Claims(&more) == nil {
				for k, v := range more {
					if claims[k] == nil {
						claims[k] = v
					}
				}
			}
		}
	}
	who.subject = id.Issuer + "\n" + id.Subject
	who.username, _ = claims[nameClaim].(string)
	if who.username == "" {
		return who, invalid("企业身份系统没有给出用户名（%s）。请让管理员检查 usernameClaim", nameClaim)
	}
	switch g := claims[groupClaim].(type) {
	case string:
		who.groups = []string{g}
	case []any:
		for _, x := range g {
			if v, ok := x.(string); ok {
				who.groups = append(who.groups, v)
			}
		}
	}
	return who, nil
}

// exchange 是一次性代码对应的登录结果。
type exchange struct {
	User      string `json:"user"`
	Challenge string `json:"challenge,omitempty"`
}

// OidcExchange 用一次性代码换会话令牌。代码只能用一次，一分钟内有效。
func (s *Server) OidcExchange(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.LoginResult, error) {
		var in api.OidcExchange
		if err := readJSON(w, r, &in); err != nil {
			return api.LoginResult{}, err
		}
		ctx := r.Context()
		bad := &apiError{http.StatusUnauthorized, "unauthorized", "登录代码无效或已过期，请重新登录"}
		var x exchange
		err := s.db.QueryRow(ctx, `DELETE FROM login_flows WHERE id_hash=$1 AND kind='exchange' AND expires_at>now() RETURNING data`, wire.HashKey(in.Code)).Scan(&x)
		if errors.Is(err, pgx.ErrNoRows) {
			return api.LoginResult{}, bad
		}
		if err != nil {
			return api.LoginResult{}, err
		}
		a := auditOf(ctx)
		a.object, a.user, a.detail = "user/"+x.User, &user{Name: x.User}, "单点登录"
		if x.Challenge != "" && subtle.ConstantTimeCompare([]byte(wire.HashKey(in.Verifier)), []byte(strings.ToLower(x.Challenge))) != 1 {
			return api.LoginResult{}, bad
		}
		token, exp, err := s.newSession(ctx, x.User)
		return api.LoginResult{Token: token, ExpiresAt: exp}, err
	}()
	w.Header().Set("Cache-Control", "no-store")
	reply(w, r, http.StatusOK, out, err)
}

// ---------- LDAP ----------

var errBadPassword = &apiError{http.StatusUnauthorized, "unauthorized", "用户名或密码不对"}

// ldapDial 建立加密连接：ldaps:// 直接用 TLS，ldap:// 必须先升级到 TLS，不行就失败。
func (s *Server) ldapDial(ctx context.Context, set api.LdapSettings) (*ldap.Conn, error) {
	pool, err := s.trustPool(ctx)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(set.Url)
	if err != nil {
		return nil, err
	}
	tc := &tls.Config{RootCAs: pool, ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
	c, err := ldap.DialURL(set.Url, ldap.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}), ldap.DialWithTLSConfig(tc))
	if err != nil {
		return nil, err
	}
	c.SetTimeout(outboundLimit)
	if u.Scheme != "ldaps" {
		if err := c.StartTLS(tc); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("LDAP 服务器不支持 StartTLS：%w", err)
		}
	}
	return c, nil
}

// ldapFind 查出用户的条目和用户组。没有或不止一个时返回 errBadPassword。
func (s *Server) ldapFind(ctx context.Context, c *ldap.Conn, set api.LdapSettings, username string) (person, string, error) {
	if err := s.ldapBind(ctx, c, set); err != nil {
		return person{source: api.UserLdap}, "", err
	}
	return ldapEntry(c, set, set.BaseDn, ldap.ScopeWholeSubtree, userFilter(set, ldap.EscapeFilter(username)), username)
}

func userFilter(set api.LdapSettings, username string) string {
	return strings.ReplaceAll(orElse(set.UserFilter, defaultFilter), "{username}", username)
}

// ldapBind 用查找账号登录。
func (s *Server) ldapBind(ctx context.Context, c *ldap.Conn, set api.LdapSettings) error {
	if set.BindDn == "" {
		return nil
	}
	_, pw, err := s.openSecret(ctx, s.db, set.BindSecret)
	if err != nil {
		return err
	}
	if err := c.Bind(set.BindDn, pw); err != nil {
		return fmt.Errorf("查找账号登录 LDAP 失败：%w", err)
	}
	return nil
}

// ldapEntry 查出一个人的条目和用户组。
func ldapEntry(c *ldap.Conn, set api.LdapSettings, base string, scope int, filter, username string) (person, string, error) {
	who := person{source: api.UserLdap}
	nameAttr, groupAttr := orElse(set.UsernameAttribute, "uid"), orElse(set.GroupAttribute, "memberOf")
	find := func(base string, scope int, filter string, limit int, attrs ...string) ([]*ldap.Entry, error) {
		r, err := c.Search(ldap.NewSearchRequest(base, scope, ldap.NeverDerefAliases, limit, int(outboundLimit.Seconds()), false, filter, attrs, nil))
		if ldap.IsErrorWithCode(err, ldap.LDAPResultSizeLimitExceeded) || ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject) {
			err = nil
		}
		if r == nil {
			return nil, err
		}
		return r.Entries, err
	}
	es, err := find(base, scope, filter, 2, nameAttr, groupAttr, "entryUUID", "objectGUID", "userAccountControl", "nsAccountLock", "pwdAccountLockedTime")
	if err != nil {
		return who, "", fmt.Errorf("在 LDAP 里查找用户失败：%w", err)
	}
	if len(es) != 1 {
		return who, "", errBadPassword
	}
	e := es[0]
	who.username, who.locked = orElse(e.GetEqualFoldAttributeValue(nameAttr), username), lockedEntry(e)
	who.subject = e.GetEqualFoldAttributeValue("entryUUID")
	if b := e.GetRawAttributeValue("objectGUID"); who.subject == "" && len(b) > 0 {
		who.subject = hex.EncodeToString(b)
	}
	if who.subject == "" {
		who.subject = strings.ToLower(e.DN)
	}
	who.groups = e.GetEqualFoldAttributeValues(groupAttr)
	if set.GroupBaseDn != "" {
		gs, err := find(set.GroupBaseDn, ldap.ScopeWholeSubtree, strings.ReplaceAll(orElse(set.GroupFilter, "(member={dn})"), "{dn}", ldap.EscapeFilter(e.DN)), 1000, "cn")
		if err != nil {
			return who, "", fmt.Errorf("在 LDAP 里查找用户组失败：%w", err)
		}
		who.groups = nil
		for _, g := range gs {
			who.groups = append(who.groups, g.DN)
		}
	}
	return who, e.DN, nil
}

// lockedEntry 判断账号是不是已停用。公司多半是停用账号，不是删掉，条目和用户组都还在。
func lockedEntry(e *ldap.Entry) bool {
	uac, _ := strconv.ParseInt(e.GetEqualFoldAttributeValue("userAccountControl"), 10, 64)
	return uac&2 != 0 || // AD 的 ACCOUNTDISABLE
		strings.EqualFold(e.GetEqualFoldAttributeValue("nsAccountLock"), "true") || // FreeIPA、389 DS
		e.GetEqualFoldAttributeValue("pwdAccountLockedTime") == "000001010000Z" // OpenLDAP 的永久锁定；别的值是输错密码的临时锁定
}

// ldapLogin 先查出用户的 DN，再用他的密码绑定一次。空密码会被服务器当成匿名绑定而通过，所以先拒绝。
func (s *Server) ldapLogin(ctx context.Context, username, password string) (string, error) {
	if password == "" {
		return "", errBadPassword
	}
	set := s.globalSettings().Identity.Ldap
	down := func(err error) error {
		slog.Error("LDAP 登录失败", "url", set.Url, "err", err)
		return &apiError{http.StatusServiceUnavailable, "unavailable", "LDAP 服务器暂时不可用，请稍后再试；本地账号仍可登录"}
	}
	c, err := s.ldapDial(ctx, set)
	if err != nil {
		return "", down(err)
	}
	defer func() { _ = c.Close() }()
	who, dn, err := s.ldapFind(ctx, c, set, username)
	if err != nil {
		if errors.Is(err, errBadPassword) {
			return "", err
		}
		return "", down(err)
	}
	if err := c.Bind(dn, password); err != nil {
		if ldap.IsErrorAnyOf(err, ldap.LDAPResultInvalidCredentials, ldap.LDAPResultConstraintViolation, ldap.LDAPResultUnwillingToPerform, ldap.LDAPResultInappropriateAuthentication) {
			return "", errBadPassword
		}
		return "", down(err)
	}
	if who.locked { // 有的服务器只是标记，不会拒绝绑定
		return "", forbidden("你的企业账号已停用，请联系管理员")
	}
	return s.admit(ctx, who)
}

// ---------- 试一次 ----------

func (s *Server) testOIDC(ctx context.Context) []api.CheckResult {
	set := s.globalSettings().Identity.Oidc
	r := api.CheckResult{Name: "读取企业身份系统的配置", Target: set.Issuer}
	if _, _, cfg, err := s.oidcClient(ctx, set); err != nil {
		r.Message, r.Fix = err.Error(), "核对 issuer；用内部 CA 签发证书时，在环境配置里设置内部 CA"
	} else {
		r.Ok, r.Message = true, "可以连接。请在企业身份系统里把回调地址设为 "+cfg.RedirectURL
	}
	return []api.CheckResult{r}
}

func (s *Server) testLDAP(ctx context.Context, username string) []api.CheckResult {
	set := s.globalSettings().Identity
	r := api.CheckResult{Name: "连接 LDAP", Target: set.Ldap.Url}
	c, err := s.ldapDial(ctx, set.Ldap)
	if err != nil {
		r.Message, r.Fix = err.Error(), "核对地址和端口；用内部 CA 签发证书时，在环境配置里设置内部 CA"
		return []api.CheckResult{r}
	}
	defer func() { _ = c.Close() }()
	r.Ok, r.Message = true, "已建立加密连接"
	f := api.CheckResult{Name: "查找用户", Target: orElse(username, "-")}
	who, dn, err := s.ldapFind(ctx, c, set.Ldap, orElse(username, "yaihub-test"))
	switch {
	case errors.Is(err, errBadPassword) && username == "":
		f.Ok, f.Message = true, "查找账号可用。填上一个用户名可以看到他的角色和项目"
	case errors.Is(err, errBadPassword):
		f.Message, f.Fix = "没有找到这个用户，或不止一个", "核对 baseDn 和 userFilter"
	case err != nil:
		f.Message, f.Fix = err.Error(), "核对 bindDn 和它的密码"
	default:
		role, projects := mapGroups(&set, api.UserLdap, who.groups)
		f.Ok = role != ""
		f.Message = fmt.Sprintf("%s，用户组 %s，角色 %s，项目 %s", dn, orElse(strings.Join(who.groups, "；"), "无"), orElse(roleNames[role], "无（不能登录）"), orElse(strings.Join(projects, "、"), "无"))
	}
	return []api.CheckResult{r, f}
}

// drainBody 读掉并丢弃应答，最多读 64 KB，返回内容供判断业务错误码。
func drainBody(r *http.Response) []byte {
	b, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	_ = r.Body.Close()
	return bytes.TrimSpace(b)
}

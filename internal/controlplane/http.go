// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// apiError 是返回给用户的错误：原因和下一步。
type apiError struct {
	status        int
	code, message string
}

func (e *apiError) Error() string { return e.message }

func invalid(format string, a ...any) error {
	return &apiError{http.StatusBadRequest, "invalid", fmt.Sprintf(format, a...)}
}

func conflict(format string, a ...any) error {
	return &apiError{http.StatusConflict, "conflict", fmt.Sprintf(format, a...)}
}

func confirmRequired(format string, a ...any) error {
	return &apiError{http.StatusConflict, "confirm_required", fmt.Sprintf(format, a...)}
}

func forbidden(format string, a ...any) error {
	return &apiError{http.StatusForbidden, "forbidden", fmt.Sprintf(format, a...)}
}

func notFound(what, name string) error {
	return &apiError{http.StatusNotFound, "not_found", fmt.Sprintf("%s %q 不存在", what, name)}
}

// orNotFound 把“查不到”换成带对象名的错误。
func orNotFound(err error, what, name string) error {
	if errors.Is(err, store.ErrNotFound) {
		return notFound(what, name)
	}
	return err
}

// staleVersion 是乐观锁冲突。
func staleVersion(what, name string) error {
	return &apiError{http.StatusConflict, "stale", fmt.Sprintf("%s %s 已被其他人修改。请刷新后在最新内容上重新修改", what, name)}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var e *apiError
	if !errors.As(err, &e) {
		if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
			return
		}
		slog.Error("请求处理失败", "method", r.Method, "path", r.URL.Path, "err", err)
		e = &apiError{http.StatusInternalServerError, "internal", "控制面内部错误，请稍后重试；仍失败时查看控制面日志"}
	}
	writeJSON(w, e.status, api.Error{Code: e.code, Message: e.message})
}

// reply 统一处理返回值和错误。
func reply[T any](w http.ResponseWriter, r *http.Request, status int, v T, err error) {
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, status, v)
}

func noContent(w http.ResponseWriter, r *http.Request, err error) {
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

const maxBody = 4 << 20

func readJSON(w http.ResponseWriter, r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return invalid("请求内容不是合法的 JSON：%v", err)
	}
	return nil
}

type ctxKey int

const (
	auditKey ctxKey = iota
	leaderKey
)

// auditInfo 由处理函数补充，请求结束后写进审计日志。
type auditInfo struct {
	user     *user
	object   string
	revision int
	detail   string
}

func auditOf(ctx context.Context) *auditInfo {
	if a, ok := ctx.Value(auditKey).(*auditInfo); ok {
		return a
	}
	return &auditInfo{}
}

// actor 返回当前用户名。
func actor(ctx context.Context) string {
	if u := auditOf(ctx).user; u != nil {
		return u.Name
	}
	return "system"
}

// statusWriter 记录状态码。Unwrap 让流式接口和 WebSocket 能拿到底层能力。
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

const apiPrefix = "/api/v1"

// permissions 是每个接口要求的最低角色，依据设计 13“节点上的操作”和 07。
// 测试保证规范里的每个接口都在这里声明；没有声明的一律拒绝。
var permissions = map[string]api.Role{
	"POST /login": "", "POST /logout": api.RoleUser, "GET /me": api.RoleUser, "POST /me/password": api.RoleUser,
	"GET /users": api.RoleAdmin, "POST /users": api.RoleAdmin, "PUT /users/{name}": api.RoleAdmin, "DELETE /users/{name}": api.RoleAdmin,
	"GET /service-accounts": api.RoleAdmin, "POST /service-accounts": api.RoleAdmin, "PUT /service-accounts/{name}": api.RoleAdmin, "DELETE /service-accounts/{name}": api.RoleAdmin, "POST /service-accounts/{name}/tokens": api.RoleAdmin, "DELETE /service-accounts/{name}/tokens/{id}": api.RoleAdmin,
	"GET /auth/ldap/check": api.RoleAdmin, "POST /auth/ldap/check": api.RoleAdmin,
	"GET /auth/methods": "", "GET /auth/oidc/login": "", "GET /auth/oidc/callback": "", "POST /auth/oidc/exchange": "",
	"GET /projects": api.RoleUser, "POST /projects": api.RoleAdmin, "GET /projects/{name}": api.RoleUser, "PUT /projects/{name}": api.RoleAdmin, "DELETE /projects/{name}": api.RoleAdmin, "POST /projects/{name}/move": api.RoleAdmin, "PUT /projects/{name}/members/{user}": api.RoleAdmin, "DELETE /projects/{name}/members/{user}": api.RoleAdmin, "PUT /projects/{name}/self-service": api.RoleAdmin, "PUT /projects/{name}/person-quota": api.RoleAdmin,
	"GET /pools": api.RoleViewer, "POST /pools": api.RoleAdmin, "GET /pools/{name}": api.RoleViewer, "PUT /pools/{name}": api.RoleAdmin, "DELETE /pools/{name}": api.RoleAdmin,
	"POST /settings/test": api.RoleAdmin, "GET /settings/deliveries": api.RoleViewer,
	"GET /audit-logs": api.RoleAdmin, "GET /overview": api.RoleViewer,
	"POST /node-tokens": api.RoleAdmin, "GET /nodes": api.RoleViewer, "GET /nodes/{name}": api.RoleViewer,
	"PUT /nodes/{name}": api.RoleAdmin, "DELETE /nodes/{name}": api.RoleAdmin,
	"POST /nodes/{name}/actions": api.RoleViewer, // 按具体操作再判断，见 nodeActionRole
	"GET /node-upgrades":         api.RoleViewer, "POST /node-upgrades": api.RoleAdmin, "POST /node-upgrades/{id}/actions": api.RoleAdmin,
	"GET /nodes/{name}/effective-config":        api.RoleViewer,
	"GET /nodes/{name}/devices":                 api.RoleViewer,
	"GET /nodes/{name}/metrics":                 api.RoleViewer,
	"POST /nodes/{name}/devices/{uuid}/actions": api.RoleOperator,
	"GET /models":                               api.RoleViewer, "POST /models": api.RoleOperator, "POST /models/identify": api.RoleOperator,
	"GET /models/{id}": api.RoleViewer, "DELETE /models/{id}": api.RoleOperator, "POST /models/{id}/caches/{node}/actions": api.RoleOperator,
	"GET /engines": api.RoleViewer, "GET /catalog": api.RoleViewer, "POST /engines/refresh": api.RoleAdmin,
	"GET /engines/{engine}/versions": api.RoleViewer, "POST /engines/{engine}/versions": api.RoleOperator,
	"GET /engines/{engine}/versions/{version}": api.RoleViewer, "PUT /engines/{engine}/versions/{version}": api.RoleOperator, "DELETE /engines/{engine}/versions/{version}": api.RoleOperator,
	"GET /deployments": api.RoleViewer, "POST /deployments": api.RoleOperator, "POST /deployments/preview": api.RoleOperator,
	"GET /deployments/{name}": api.RoleViewer, "PUT /deployments/{name}": api.RoleOperator, "DELETE /deployments/{name}": api.RoleOperator,
	"POST /deployments/{name}/actions": api.RoleOperator, "GET /deployments/{name}/revisions": api.RoleViewer, "GET /deployments/{name}/revisions/diff": api.RoleViewer,
	"GET /deployments/{name}/replicas": api.RoleViewer, "POST /deployments/{name}/replicas/{id}/restart": api.RoleOperator,
	"GET /deployments/{name}/logs": api.RoleViewer, "GET /deployments/{name}/metrics": api.RoleViewer,
	"GET /benchmarks": api.RoleViewer, "POST /benchmarks": api.RoleOperator, "GET /benchmarks/{id}": api.RoleViewer, "DELETE /benchmarks/{id}": api.RoleOperator, "POST /benchmarks/{id}/cancel": api.RoleOperator,
	"GET /tunings": api.RoleViewer, "POST /tunings": api.RoleOperator, "GET /tunings/{id}": api.RoleViewer, "DELETE /tunings/{id}": api.RoleOperator, "POST /tunings/{id}/cancel": api.RoleOperator, "POST /tunings/{id}/apply": api.RoleOperator,
	"GET /deployments/{name}/capacity": api.RoleViewer, "GET /capacity-profiles": api.RoleViewer, "GET /recipes": api.RoleViewer, "GET /recipes/upstream": api.RoleViewer, "POST /recipes/upstream/refresh": api.RoleOperator, "POST /recipes/upstream/import": api.RoleAdmin, "GET /presets": api.RoleViewer, "POST /presets": api.RoleOperator, "PUT /presets/{name}": api.RoleOperator, "DELETE /presets/{name}": api.RoleOperator,
	"GET /hub/models": api.RoleViewer, "POST /deployments/recommend": api.RoleOperator, "POST /deployments/import-command": api.RoleOperator,
	"GET /services": api.RoleUser, "POST /services": api.RoleOperator, "GET /services/{name}": api.RoleUser, "PUT /services/{name}": api.RoleOperator, "DELETE /services/{name}": api.RoleOperator,
	"GET /voices": api.RoleUser, "POST /voices": api.RoleOperator, "GET /voices/{name}": api.RoleViewer, "DELETE /voices/{name}": api.RoleOperator, "GET /voices/{name}/audio": api.RoleOperator,
	"GET /me/api-keys": api.RoleUser, "POST /me/api-keys": api.RoleUser, "DELETE /me/api-keys/{id}": api.RoleUser, "POST /me/api-keys/{id}/renew": api.RoleUser, "PUT /me/api-keys/{id}/quota": api.RoleUser, "GET /me/usage": api.RoleUser,
	"GET /api-keys": api.RoleUser, "POST /api-keys": api.RoleAdmin, "PUT /api-keys/{id}": api.RoleAdmin, "DELETE /api-keys/{id}": api.RoleAdmin,
	"GET /secrets": api.RoleViewer, "PUT /secrets/{name}": api.RoleAdmin, "DELETE /secrets/{name}": api.RoleAdmin,
	"GET /external-providers": api.RoleViewer, "POST /external-providers": api.RoleAdmin, "GET /external-providers/{name}": api.RoleViewer, "PUT /external-providers/{name}": api.RoleAdmin, "DELETE /external-providers/{name}": api.RoleAdmin,
	"GET /gateways": api.RoleViewer, "DELETE /gateways/{id}": api.RoleAdmin,
	"GET /settings": api.RoleUser, "PUT /settings": api.RoleAdmin, "GET /backup": api.RoleViewer, "POST /backup": api.RoleAdmin,
	"GET /events": api.RoleViewer, "GET /usage": api.RoleUser, "GET /requests": api.RoleUser, "POST /apply": api.RoleOperator, "GET /prometheus/targets": api.RoleViewer,
	"/playground/": api.RoleUser,
}

// projectAdminCan 是项目管理员在自己的项目里也能用的接口，不看他的角色。
// 路径里有对象的，由 guard 核对对象的项目；新建密钥的项目写在请求里，由处理函数核对。
var projectAdminCan = map[string]bool{
	"PUT /projects/{name}/members/{user}": true, "DELETE /projects/{name}/members/{user}": true, "PUT /projects/{name}/self-service": true, "PUT /projects/{name}/person-quota": true,
	"POST /api-keys": true, "PUT /api-keys/{id}": true, "DELETE /api-keys/{id}": true,
}

var roleRank = map[api.Role]int{"": 0, api.RoleUser: 1, api.RoleViewer: 2, api.RoleOperator: 3, api.RoleAdmin: 4}

var roleNames = map[api.Role]string{api.RoleUser: "使用者", api.RoleViewer: "只读", api.RoleOperator: "运维", api.RoleAdmin: "管理员"}

func allowed(have, need api.Role) bool { return roleRank[have] >= roleRank[need] }

// rest 组装管理接口、体验页转发和控制台静态文件。
func (s *Server) rest() http.Handler {
	mux := http.NewServeMux()
	api.HandlerWithOptions(s, api.StdHTTPServerOptions{BaseURL: apiPrefix, BaseRouter: mux, Middlewares: []api.MiddlewareFunc{s.guard},
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			writeError(w, r, invalid("请求参数不对：%v", err))
		}})
	mux.Handle(apiPrefix+"/playground/", s.guard(s.playground()))
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { writeError(w, r, notFound("接口", r.URL.Path)) })
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		c, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := s.db.Ping(c); err != nil {
			http.Error(w, "数据库不可用", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	// 负载均衡器用它把节点和网关的长连接引到主实例；浏览器和命令行访问哪个实例都可以。
	mux.HandleFunc("GET /healthz/leader", func(w http.ResponseWriter, _ *http.Request) {
		t := s.term()
		if t == nil {
			http.Error(w, "本实例是备用", http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintln(w, t.fencing) // 任期号，换主后变大
	})
	if s.cfg.Console != nil {
		mux.Handle("/", consoleHandler(s.cfg.Console))
	}
	apiHandler := s.forward(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.fromPeer(r) { // 备实例转来的：采信它写的来源地址
			if ip := r.Header.Get(headerClientIP); ip != "" {
				r.RemoteAddr = net.JoinHostPort(ip, "0")
			}
		}
		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					panic(p)
				}
				slog.Error("请求处理崩溃", "path", r.URL.Path, "panic", p, "stack", string(debug.Stack()))
				writeError(w, r, errors.New("panic"))
			}
		}()
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' data: blob:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			apiHandler.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// consoleHandler 提供单页应用：带指纹的资源长期缓存，其余路径返回入口页。
func consoleHandler(files fs.FS) http.Handler {
	fileServer := http.FileServerFS(files)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if st, err := fs.Stat(files, name); name != "" && err == nil && !st.IsDir() {
			if strings.HasPrefix(name, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			fileServer.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		b, err := fs.ReadFile(files, "index.html")
		if err != nil {
			http.Error(w, "控制台没有打包进这个程序；请运行 make build", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
	})
}

// bearer 取出会话令牌。浏览器的 WebSocket 不能带请求头，改放在子协议里。
func bearer(r *http.Request) string {
	if t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return t
	}
	for p := range strings.SplitSeq(r.Header.Get("Sec-WebSocket-Protocol"), ",") {
		if t, ok := strings.CutPrefix(strings.TrimSpace(p), "bearer."); ok {
			return t
		}
	}
	return ""
}

// guard 依次做：鉴权、角色检查、审计。
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op := strings.Replace(r.Pattern, apiPrefix, "", 1)
		info := &auditInfo{}
		r = r.WithContext(context.WithValue(r.Context(), auditKey, info))
		sw := &statusWriter{ResponseWriter: w}
		if r.Method != http.MethodGet {
			defer func() { s.audit(r, op, info, sw.status) }()
		}
		need, known := permissions[op]
		if !known {
			writeError(sw, r, forbidden("接口没有声明权限，已拒绝"))
			return
		}
		// Prometheus 做服务发现时没有人登录，用抓取指标的那个令牌；它只能访问这一个接口。
		if op == "GET /prometheus/targets" && subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.metricsToken)) == 1 {
			need = ""
		}
		if need != "" {
			u, err := s.authenticate(r.Context(), bearer(r))
			if err != nil {
				writeError(sw, r, err)
				return
			}
			info.user = u
			if u.MustChange && !slices.Contains([]string{"GET /me", "POST /me/password", "POST /logout"}, op) {
				writeError(sw, r, forbidden("首次登录必须先修改密码。命令行请运行 yaihub passwd"))
				return
			}
			asRole := allowed(u.Role, need)
			switch {
			case asRole:
			case !projectAdminCan[op]:
				writeError(sw, r, forbidden("需要“%s”角色，当前是“%s”", roleNames[need], roleNames[u.Role]))
				return
			case len(u.Admins) == 0:
				writeError(sw, r, forbidden("需要“%s”角色，或者是这个项目的项目管理员", roleNames[need]))
				return
			}
			if u.Source == api.UserService && op == "/playground/" { // 不然推理就绕过了密钥的限额和用量
				writeError(sw, r, forbidden("体验页是给人用的。程序调用模型请用 API 密钥"))
				return
			}
			if u.Source == api.UserService && strings.Contains(op, " /me/api-keys") {
				writeError(sw, r, forbidden("个人密钥是给人用的。程序调用模型请用应用密钥，由项目管理员来建"))
				return
			}
			project, err := s.checkScope(r, op)
			if err == nil && !asRole && op != "POST /api-keys" {
				err = mustManage(r.Context(), project)
			}
			if err != nil {
				writeError(sw, r, err)
				return
			}
			if streams[op] {
				var stop context.CancelFunc
				r, stop = s.whileValid(r, u)
				defer stop()
			}
		}
		next.ServeHTTP(sw, r)
	})
}

// streams 是可能开很久的接口。
var streams = map[string]bool{"GET /events": true, "GET /deployments/{name}/logs": true, "/playground/": true}

const defaultRecheck = 10 * time.Second

// whileValid 让长连接在账号停用、令牌吊销或权限改变后断开。别的接口每次请求都会查，长连接只在打开时查过。
func (s *Server) whileValid(r *http.Request, u *user) (*http.Request, context.CancelFunc) {
	ctx, cancel := context.WithCancel(r.Context())
	token := bearer(r)
	go func() {
		t := time.NewTicker(s.cfg.Recheck)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				now, err := s.authenticate(ctx, token)
				var denied *apiError // 数据库暂时连不上不算
				if errors.As(err, &denied) || (err == nil && (now.Role != u.Role || !slices.Equal(now.Projects, u.Projects))) {
					cancel()
					return
				}
			}
		}
	}()
	return r.WithContext(ctx), cancel
}

// clientIP 是直接连接的对端地址；前面有反向代理时是代理的地址，不采信可伪造的请求头。
func clientIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

func (s *Server) audit(r *http.Request, op string, a *auditInfo, status int) {
	if status == 0 {
		status = http.StatusOK
	}
	object := a.object
	if object == "" {
		object = strings.TrimPrefix(r.URL.Path, apiPrefix+"/")
	}
	who := "-"
	if a.user != nil {
		who = a.user.Name
	}
	var rev *int
	if a.revision > 0 {
		rev = &a.revision
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), store.Timeout)
	defer cancel()
	if _, err := s.db.Exec(ctx, `INSERT INTO audit_logs (actor, source, action, object, revision, status, detail) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		who, clientIP(r), op, object, rev, status, a.detail); err != nil {
		slog.Error("写审计日志失败", "actor", who, "action", op, "object", object, "status", status, "err", err)
	}
}

// personLife 是体验页给网关的身份证明有效多久：只用来发起这一次请求，放宽是因为两台机器的时钟会有差别。
const personLife = 10 * time.Minute

// playground 把体验页的请求转发给网关，带上他的身份证明，不需要 API 密钥。
func (s *Server) playground() http.Handler {
	target, err := url.Parse(s.cfg.GatewayURL)
	if err != nil || target.Host == "" {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeError(w, r, invalid("控制面没有配置网关地址（--gateway-url），体验页不可用"))
		})
	}
	return &httputil.ReverseProxy{
		Transport: s.gatewayClient.Transport, FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host = target.Scheme, target.Host
			p.Out.URL.Path = strings.TrimPrefix(p.In.URL.Path, apiPrefix+"/playground")
			p.Out.URL.RawPath = ""
			p.Out.Host = target.Host
			// 请求算在他本人头上；只能调用自己项目的服务，由网关把关。
			ctx := p.In.Context()
			p.Out.Header.Set("Authorization", "Bearer "+wire.SignPerson(s.gateways.tokenKey(), wire.Person{Name: actor(ctx), Projects: scopeOf(ctx), Expires: time.Now().Add(personLife).Unix()}))
			p.Out.Header.Del("Cookie")
		},
		ModifyResponse: func(resp *http.Response) error {
			if plainUser(resp.Request.Context()) != nil { // 使用者看不到副本
				resp.Header.Del("X-Yaihub-Replica")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeError(w, r, &apiError{http.StatusBadGateway, "internal", "连不上网关：" + err.Error()})
		},
	}
}

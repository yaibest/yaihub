// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

// headerReplica 是回给体验页的响应头，写着是哪个副本回答的。
const headerReplica = "X-Yaihub-Replica"

// headerTarget 是回给所有调用方的响应头，写着请求由哪个目标处理。用了备用目标时，看它就知道。
const headerTarget = "X-Yaihub-Target"

// headerEndUser 写着请求是替哪个最终用户发的，只用来统计，不转给引擎。
const headerEndUser = "X-Yaihub-End-User"

const (
	defaultStreamIdle     = 5 * time.Minute
	defaultRequestTimeout = 30 * time.Minute
	dialTimeout           = 3 * time.Second
	readBodyTimeout       = 10 * time.Minute
	writeStall            = time.Minute // 调用方这么久不收数据就断开
	maxRetries            = 2
	statusClientClosed    = 499

	codeClientClosed = "client_closed"
	codeReplica      = "replica_error" // 引擎返回的错误，原样转给调用方
	codeDisconnected = "replica_disconnected"
	codeOverloaded   = "overloaded" // 副本都满了，也排不上队
)

// apiError 是返回给调用方的错误，格式与 OpenAI 一致。
type apiError struct {
	status          int
	typ, code, text string
	retryAfter      string
	final           bool   // 等一会儿再试也没有用，告诉 SDK 不要自动重试
	request         string // 请求编号
}

func (e *apiError) Error() string { return e.text }

// withID 在错误信息里写上请求编号，调用方报障时给出它就能查到这个请求。
func (e *apiError) withID(id string) *apiError {
	out := *e
	if id != "" {
		out.request, out.text = id, e.text+"（请求编号 "+id+"）"
	}
	return &out
}

func (e *apiError) body() []byte {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": e.text, "type": e.typ, "param": nil, "code": e.code}})
	return b
}

// anthropicTypes 是 Anthropic 接口的错误类型。
var anthropicTypes = map[int]string{
	http.StatusBadRequest: "invalid_request_error", http.StatusUnauthorized: "authentication_error", http.StatusForbidden: "permission_error",
	http.StatusNotFound: "not_found_error", http.StatusRequestEntityTooLarge: "request_too_large", http.StatusTooManyRequests: "rate_limit_error",
	http.StatusServiceUnavailable: "overloaded_error", http.StatusGatewayTimeout: "timeout_error",
}

// pathCounting 只数 token，不生成内容。
const pathCounting = "/v1/messages/count_tokens"

func isMessages(path string) bool {
	return path == "/v1/messages" || strings.HasPrefix(path, "/v1/messages/")
}

// bodyFor 按接口选择错误格式。
func (e *apiError) bodyFor(path string) []byte {
	if !isMessages(path) {
		return e.body()
	}
	t := anthropicTypes[e.status]
	if t == "" {
		t = "api_error"
	}
	b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": t, "message": e.text}, "request_id": e.request})
	return b
}

// eventFor 是流式响应中途出错时补发的事件。
func (e *apiError) eventFor(path string) string {
	switch {
	case isMessages(path):
		return fmt.Sprintf("event: error\ndata: %s\n\n", e.bodyFor(path))
	case path == pathResponses:
		b, _ := json.Marshal(map[string]any{"type": "error", "code": e.code, "message": e.text, "param": nil})
		return fmt.Sprintf("event: error\ndata: %s\n\n", b)
	}
	return fmt.Sprintf("data: %s\n\n", e.body())
}

func invalid(format string, a ...any) *apiError {
	return &apiError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "invalid_request", text: fmt.Sprintf(format, a...)}
}

func unavailable(code, format string, a ...any) *apiError {
	return &apiError{status: http.StatusServiceUnavailable, typ: "server_error", code: code, text: fmt.Sprintf(format, a...), retryAfter: "10"}
}

func notFoundPath(p string) *apiError {
	return &apiError{status: http.StatusNotFound, typ: "invalid_request_error", code: "unknown_url", text: fmt.Sprintf("网关不提供接口 %s。只开放引擎版本 endpoints 里声明的推理接口，请检查地址", p)}
}

func writeError(w http.ResponseWriter, r *http.Request, e *apiError) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if e.retryAfter != "" {
		w.Header().Set("Retry-After", e.retryAfter)
	}
	if e.final {
		w.Header().Set("X-Should-Retry", "false") // OpenAI 和 Anthropic 的 SDK 都认
	}
	if e.status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.WriteHeader(e.status)
	_, _ = w.Write(e.bodyFor(r.URL.Path)) //nolint:gosec // 内容是 JSON，Content-Type 也是 JSON
}

// config 是当前快照的查询表，不可变。
type config struct {
	version  int64
	keys     map[string]*pb.GwKey // 按哈希
	services map[string]*pb.GwService
	ordered  []*pb.GwService
	fleet    fleet
	projects map[string]*pb.GwProject
	// externals 是外部来源，按名字。
	externals map[string]*pb.GwExternal
	egress    *pb.GwEgress
	outside   *http.Transport        // 连外部来源用的，egress 没变就一直用同一个
	voices    map[string]*pb.GwVoice // 按小写的名字
	keysByID  map[string]*pb.GwKey
	tokenKey  []byte
	// endUserKey 用来算最终用户的哈希。
	endUserKey []byte
	byLoad     map[string]bool // 要读引擎指标的部署
	media      []string        // 允许下载图片、视频、音频的域名

	slowFirstToken, slowRequest time.Duration
	accessLog                   bool
	tracing                     *pb.GwTracing // 为空表示不追踪
}

func newConfig(s *pb.GatewaySnapshot) *config {
	c := &config{version: s.Version, keys: map[string]*pb.GwKey{}, services: map[string]*pb.GwService{}, ordered: s.Services, fleet: fleet{all: int64(max(1, s.GatewayCount))},
		projects: map[string]*pb.GwProject{}, externals: map[string]*pb.GwExternal{}, egress: s.Egress, voices: map[string]*pb.GwVoice{}, keysByID: map[string]*pb.GwKey{}, tokenKey: s.TokenKey, endUserKey: s.EndUserKey, byLoad: map[string]bool{}, media: s.MediaDomains,
		slowFirstToken: defaultSlowFirstToken, slowRequest: defaultSlowRequest, accessLog: s.AccessLog, tracing: s.Tracing}
	c.fleet.away = max(0, min(int64(s.GatewaysAway), c.fleet.all-1))
	if s.SlowFirstTokenMs > 0 {
		c.slowFirstToken = time.Duration(s.SlowFirstTokenMs) * time.Millisecond
	}
	if s.SlowRequestMs > 0 {
		c.slowRequest = time.Duration(s.SlowRequestMs) * time.Millisecond
	}
	for _, k := range s.Keys {
		c.keys[k.Hash], c.keysByID[k.Id] = k, k
	}
	for _, x := range s.Services {
		c.services[x.Name] = x
		for _, t := range slices.Concat(x.Targets, x.Fallback) {
			if x.Routing == routingLeastLoad {
				c.byLoad[t.Deployment] = true
			}
		}
	}
	for _, x := range s.Projects {
		c.projects[x.Name] = x
	}
	for _, x := range s.Externals {
		c.externals[x.Name] = x
	}
	for _, x := range s.Voices {
		c.voices[strings.ToLower(x.Name)] = x
	}
	return c
}

// Proxy 是网关的请求处理器。
type Proxy struct {
	cfg       atomic.Pointer[config]
	bal       *balancer
	transport *http.Transport
	dialer    *net.Dialer
	spoolDir  string
	record    func(*pb.RequestRecord)
	log       func(*pb.RequestLog) // 接收失败的和慢的请求，可以为空
	access    *accessLog           // 可以为空
	tracer    *tracer
	now       func() time.Time
	ready     atomic.Bool // 至少有过一份快照
	meters    *meters

	limits   *limiter
	fallback *fallbackBook
	overload *overloadBook
	quotas   *quotaBook
	sessions *sessionBook
	voices   *voiceBook
}

const routingLeastLoad = "least_load"

// NewProxy 新建处理器。spoolDir 存放上传中的大文件，record 接收用量记录。
func NewProxy(spoolDir string, record func(*pb.RequestRecord)) *Proxy {
	p := &Proxy{bal: newBalancer(), spoolDir: spoolDir, record: record, now: time.Now, limits: newLimiter(), fallback: newFallbackBook(), overload: &overloadBook{last: map[string]time.Time{}}, quotas: newQuotaBook(""), sessions: newSessionBook(), meters: newMeters()}
	// 副本所在的机器突然断网时，对端不会关闭连接。空闲 5 秒后每 3 秒探测一次，3 次没有回应就断开，
	// 调用方在 15 秒左右收到错误，而不是一直等到超时。
	d := &net.Dialer{Timeout: dialTimeout, KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: 3 * time.Second, Count: 3}, Control: limitUnacked}
	p.transport = &http.Transport{
		DialContext:        d.DialContext, // 副本都是直连，不走代理环境变量
		DisableCompression: true,
		MaxIdleConns:       0, MaxIdleConnsPerHost: 4096,
		// 引擎的 HTTP 服务默认 5 秒关闭空闲连接，这里要更短，避免请求正好写进对方刚关掉的连接。
		IdleConnTimeout: 4 * time.Second,
	}
	p.dialer = d
	p.voices = newVoiceBook(p.transport)
	p.bal.limits, p.limits.relaxed = p.limits, p.bal.recheck
	c := newConfig(&pb.GatewaySnapshot{})
	c.outside = newExternalTransport(d, nil)
	p.cfg.Store(c)
	p.tracer = newTracer("", p.cfg.Load)
	return p
}

// Apply 换上新的快照。
func (p *Proxy) Apply(s *pb.GatewaySnapshot) {
	c, deployments := newConfig(s), map[string]bool{}
	all := slices.Concat(s.Deployments, externalDeployments(s.Externals))
	p.bal.update(all, c.fleet)
	p.sessions.update(s.Deployments)
	p.quotas.setUnits(s.TimeZone, s.Currency)
	for _, d := range all {
		deployments[d.Name] = true
	}
	if old := p.cfg.Load(); proto.Equal(old.egress, s.Egress) {
		c.outside = old.outside
	} else {
		c.outside = newExternalTransport(p.dialer, s.Egress)
		defer old.outside.CloseIdleConnections()
	}
	p.cfg.Store(c)
	p.meters.keep(c, deployments)
	p.ready.Store(true)
}

// caller 是通过鉴权的调用方。
type caller struct {
	id      string
	key     *pb.GwKey
	service string       // 短期令牌只能用于这个服务
	person  *wire.Person // 体验页的使用人，这时没有密钥
}

func (c *caller) allows(s *pb.GwService) bool {
	switch {
	case s == nil || c.service != "" && c.service != s.Name:
		return false
	case c.person != nil:
		return c.person.Projects == nil || slices.Contains(c.person.Projects, s.Project)
	}
	return len(c.key.Services) == 0 || slices.Contains(c.key.Services, s.Name)
}

func (p *Proxy) authenticate(c *config, r *http.Request) (*caller, *apiError) {
	unauthorized := func(code, text string) *apiError {
		return &apiError{status: http.StatusUnauthorized, typ: "authentication_error", code: code, text: text}
	}
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	if r.Header.Get("Authorization") == "" {
		if k := r.Header.Get("X-Api-Key"); k != "" { // Anthropic 的客户端用这个请求头
			scheme, token = "bearer", k
		} else if t := browserToken(r); t != "" && isUpgrade(r) {
			return p.authenticateToken(c, t)
		}
	}
	if !strings.EqualFold(scheme, "bearer") || token == "" {
		return nil, unauthorized("missing_api_key", "没有带 API 密钥。请加上请求头 Authorization: Bearer <API 密钥>，密钥在控制台的“API 密钥”页创建")
	}
	if !p.ready.Load() {
		return nil, unavailable("not_ready", "网关还没有拿到配置。请确认控制面已启动，稍后重试")
	}
	if strings.HasPrefix(token, wire.PersonPrefix) {
		who, ok := wire.OpenPerson(c.tokenKey, token, p.now())
		if !ok {
			return nil, unauthorized("invalid_person", "体验页的身份证明无效或已过期。请刷新页面重试；还不行时，核对控制面和网关所在机器的时间")
		}
		return &caller{id: wire.PersonKeyID(who.Name), person: &who}, nil
	}
	k := c.keys[wire.HashKey(token)]
	if k == nil {
		return nil, unauthorized("invalid_api_key", "API 密钥无效或已吊销。请在控制台确认，或新建一个")
	}
	if k.Paused != "" {
		return nil, unauthorized("paused_api_key", "API 密钥已暂停："+k.Paused)
	}
	if k.ExpiresUnix > 0 && p.now().Unix() >= k.ExpiresUnix {
		return nil, unauthorized("expired_api_key", "API 密钥已过期。个人密钥可以自己在控制台的“我的密钥”里续期；应用密钥请让管理员延长，或新建一个")
	}
	return &caller{id: k.Id, key: k}, nil
}

// authenticateToken 校验短期令牌。每次都重新检查签发它的密钥，密钥吊销后令牌随之失效。
func (p *Proxy) authenticateToken(c *config, token string) (*caller, *apiError) {
	unauthorized := func(code, text string) *apiError {
		return &apiError{status: http.StatusUnauthorized, typ: "authentication_error", code: code, text: text}
	}
	if !p.ready.Load() {
		return nil, unavailable("not_ready", "网关还没有拿到配置。请确认控制面已启动，稍后重试")
	}
	t, ok := openToken(c.tokenKey, token)
	k := c.keysByID[t.Key]
	now := p.now().Unix()
	switch {
	case !ok:
		return nil, unauthorized("invalid_token", "短期令牌无效。WebSocket 地址和子协议里只能放短期令牌，不能放 API 密钥；请用 API 密钥向 POST "+pathClientSecrets+" 换取")
	case now >= t.Expires:
		return nil, unauthorized("expired_token", "短期令牌已过期，请重新换取")
	case k == nil:
		return nil, unauthorized("invalid_token", "签发这个短期令牌的 API 密钥已吊销")
	case k.Paused != "":
		return nil, unauthorized("paused_api_key", "签发这个短期令牌的 API 密钥已暂停："+k.Paused)
	case k.ExpiresUnix > 0 && now >= k.ExpiresUnix:
		return nil, unauthorized("expired_token", "签发这个短期令牌的 API 密钥已过期")
	}
	return &caller{id: k.Id, key: k, service: t.Service}, nil
}

// quotas 列出这个请求要遵守的上限：密钥自己的，和它所属项目的。体验页没有密钥，按服务所属的项目算。
func (x *exchange) quotas() []quota {
	var all []quota
	var project string
	switch k := x.who.key; {
	case k == nil:
		project = x.cfg.services[x.service].GetProject()
	case k.Benchmark:
		return nil // 压测不限流
	default:
		all, project = append(all, quota{"key/" + k.Id, "这个 API 密钥", k.Rpm, k.Tpm, int64(k.MaxSessions), int64(k.MaxInflight), k.Ipm}), k.Project
	}
	if p := x.cfg.projects[project]; p != nil {
		all = append(all, quota{"project/" + p.Name, "项目 " + p.Name + " ", p.Rpm, p.Tpm, int64(p.MaxSessions), int64(p.MaxInflight), p.Ipm})
	}
	return slices.DeleteFunc(all, func(q quota) bool { return !q.limited() })
}

// cleanPath 拒绝一切需要“理解”的写法：编码、相对路径、重复或结尾的斜杠。
// 白名单按原文比较，引擎看到的路径必须与这里检查的完全相同。
func cleanPath(u *url.URL) bool {
	return u.RawPath == "" && u.EscapedPath() == u.Path && path.Clean(u.Path) == u.Path && !strings.ContainsAny(u.Path, `\;`)
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		_, _ = io.WriteString(w, "ok\n")
		return
	}
	c := p.cfg.Load()
	x := &exchange{p: p, w: w, r: r, cfg: c, start: p.now(), id: requestID(r.Header)}
	r.Header.Set(headerRequest, x.id) // 转给引擎的也是这个编号
	w.Header().Set(headerRequest, x.id)
	defer x.done()
	x.enter(stageAuth)
	who, e := p.authenticate(c, r)
	if e != nil {
		x.reject(e)
		return
	}
	x.who = who
	x.startTrace()
	x.enter(stageRoute)
	if !cleanPath(r.URL) {
		x.reject(notFoundPath(r.URL.EscapedPath()))
		return
	}
	if r.URL.Path == "/v1/models" || strings.HasPrefix(r.URL.Path, "/v1/models/") {
		x.models()
		return
	}
	if r.URL.Path == pathClientSecrets {
		x.clientSecrets()
		return
	}
	if !p.bal.knownPath(r.URL.Path) {
		x.reject(notFoundPath(r.URL.Path))
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		x.wrongMethod("GET, POST", "这个接口不支持 "+r.Method+"，请用 POST")
		return
	}
	defer func() {
		if x.ticket != nil {
			x.ticket.done(x.used.in + x.used.out)
		}
	}()
	if who.person == nil { // 体验页的上限要等知道是哪个服务
		if e := x.limit(); e != nil {
			x.reject(e)
			return
		}
	}
	x.serve()
}

// limit 先看额度还够不够，再按调用方的上限占用一个请求或会话的名额，请求结束时放掉。
func (x *exchange) limit() *apiError {
	if e := x.checkQuota(amounts{wire.InTokens: 1, wire.InRequests: 1}); e != nil {
		return e
	}
	qs := x.quotas()
	if len(qs) == 0 {
		return nil
	}
	x.enter(stageLimit)
	take := takeRequest
	if isUpgrade(x.r) {
		take = takeSession
	}
	t, b, e := x.p.limits.enter(x.r.Context(), qs, take, x.cfg.fleet)
	b.header(x.w.Header())
	x.ticket = t
	return e
}

// open 找到请求要去的服务。体验页的请求这时才知道该按哪个项目限流。
func (x *exchange) open(service string) *apiError {
	if e := x.route(service); e != nil {
		return e
	}
	if x.price() != nil { // 没填单价的服务不花钱，成本额度用完了也能用
		if e := x.checkQuota(amounts{wire.InCost: 1}); e != nil {
			return e
		}
	}
	if x.who.person == nil {
		return nil
	}
	return x.limit()
}

func (x *exchange) wrongMethod(allow, text string) {
	x.w.Header().Set("Allow", allow)
	x.reject(&apiError{status: http.StatusMethodNotAllowed, typ: "invalid_request_error", code: "method_not_allowed", text: text})
}

// models 直接回答可访问的服务。
func (x *exchange) models() {
	if x.r.Method != http.MethodGet {
		x.wrongMethod("GET", "请用 GET")
		return
	}
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	list := []model{}
	for _, s := range x.cfg.ordered {
		if x.who.allows(s) {
			list = append(list, model{s.Name, "model", s.CreatedUnix, "yaihub"})
		}
	}
	var out any = map[string]any{"object": "list", "data": list}
	if id, ok := strings.CutPrefix(x.r.URL.Path, "/v1/models/"); ok {
		out = nil
		for _, m := range list {
			if m.ID == id {
				out = m
			}
		}
		if out == nil {
			x.model = id
			x.reject(x.unknownService(id))
			return
		}
	}
	x.w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(x.w).Encode(out)
}

func (x *exchange) unknownService(name string) *apiError {
	text := "服务 %s 不存在，或这个 API 密钥无权访问。GET /v1/models 可以列出能用的服务"
	if x.who.person != nil {
		text = "服务 %s 不存在，或你不在它所属的项目里。请换一个服务，或让项目管理员把你加进去"
	}
	return &apiError{status: http.StatusNotFound, typ: "invalid_request_error", code: "model_not_found", text: fmt.Sprintf(text, name)}
}

// exchange 是一次请求的处理过程。
type exchange struct {
	p     *Proxy
	w     http.ResponseWriter
	r     *http.Request
	cfg   *config
	who   *caller
	start time.Time

	ticket *ticket // 占用的限流名额，没有上限时为空
	id     string  // 请求编号

	steps    steps
	attempts int32  // 发给过几个副本
	status   int    // 返回给调用方的状态码
	code     string // 错误代码，成功时为空
	stream   bool

	model    string // 请求里写的服务名
	service  string
	targets  []target
	fallback []target      // 备用目标，按顺序
	barred   []*apiError   // 有的外部来源为什么不能用
	special  bool          // 不能用是因为调用方或这个接口，别的请求还能用
	tier     int           // 现在用的是第几个备用目标，0 是还在用 targets
	tries    int           // 在这一层试过几个副本
	busy     bool          // 用备用目标是因为接不下，不是坏了
	queued   time.Duration // 已经排了多久
	dog      *watchdog
	idle     time.Duration
	total    time.Duration

	wrote     bool // 已开始向调用方返回内容
	firstByte time.Time
	lease     *lease
	used      tokens
	images    int64
	endUsers  endUsers
	sent      bool  // 请求到过副本
	returned  int64 // 已经返回给调用方的，估算成多少 token

	benchmark string // 压测的副本
	byLoad    bool
	prefix    uint64 // 请求开头的哈希，服务选了按前缀才有
	voice     *pb.GwVoice
	previous  string // 引擎自己的响应标识
	sticky    string // 要回到的副本
	endpoint  int
}

func isUpgrade(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

func (x *exchange) serve() {
	if isUpgrade(x.r) {
		x.websocket()
		return
	}
	x.enter(stageRead)
	pl, e := x.readBody()
	if e != nil {
		x.reject(e)
		return
	}
	defer pl.close()
	x.endUsers = pl.endUsers
	x.enter(stageRoute)
	x.stream = pl.stream
	if e := x.open(pl.model); e != nil {
		x.reject(e)
		return
	}
	if e := x.prepare(pl); e != nil {
		x.reject(e)
		return
	}
	images, e := x.takeImages(pl)
	if e != nil {
		x.reject(e)
		return
	}
	status, tk := x.forward(pl)
	tk = x.settle(status, tk, pl)
	if status < 200 || status >= 300 {
		images.undo()
		x.images = 0
	}
	x.finish(status, tk, pl.stream)
}

// takeImages 占用这次要生成的图片张数，在转发之前。没有成功时要退回。
func (x *exchange) takeImages(pl *payload) (*ticket, *apiError) {
	t := &ticket{l: x.p.limits}
	if x.r.Method != http.MethodPost || !slices.Contains(catalog.EndpointPaths["images"], x.r.URL.Path) {
		return t, nil
	}
	x.images = pl.images
	if e := x.checkQuota(amounts{wire.InImages: pl.images}); e != nil {
		return t, e
	}
	qs := slices.DeleteFunc(x.quotas(), func(q quota) bool { return q.ipm <= 0 })
	if len(qs) == 0 {
		return t, nil
	}
	x.enter(stageLimit)
	t, _, e := x.p.limits.enter(x.r.Context(), qs, counts{images: pl.images}, x.cfg.fleet)
	return t, e
}

// prepare 处理请求体里除服务名以外要识别的内容：音色、之前的响应和请求的开头。
func (x *exchange) prepare(pl *payload) *apiError {
	if pl.voice != "" && slices.Contains(catalog.EndpointPaths["speech"], x.r.URL.Path) {
		if v := x.cfg.voices[strings.ToLower(pl.voice)]; v != nil {
			if x.service != "" && len(v.Services) > 0 && !slices.Contains(v.Services, x.service) {
				return &apiError{status: http.StatusForbidden, typ: "invalid_request_error", code: "voice_not_allowed", text: fmt.Sprintf("音色 %s 不能在服务 %s 里使用。请换一个音色，或让管理员调整它的使用范围", v.Name, x.service)}
			}
			x.voice = v
		}
	}
	if s := x.cfg.services[x.service]; s != nil && s.Routing == routingPrefix {
		x.prefix = pl.prefixKey(x.r.URL.Path)
	}
	if pl.background && x.r.URL.Path == pathResponses {
		return &apiError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "background_not_supported", text: "不支持 background: true：结果要另外去取，平台不提供取结果的接口。请去掉它，需要边生成边返回时用 stream: true"}
	}
	if pl.previous != "" && x.r.URL.Path == pathResponses {
		x.previous, x.sticky = splitResponse(pl.previous)
		if id, n, ok := strings.Cut(x.sticky, "."); ok {
			x.sticky = id
			x.endpoint, _ = strconv.Atoi(n)
			x.endpoint = max(0, x.endpoint)
		}
	}
	return nil
}

// readBody 读完请求体。读完之后才能及时发现调用方断开。
func (x *exchange) readBody() (*payload, *apiError) {
	if x.r.Method == http.MethodGet {
		return &payload{model: x.r.URL.Query().Get("model"), close: func() {}, outside: noOutside, open: func(names) (io.Reader, int64) { return http.NoBody, 0 }}, nil
	}
	rc := http.NewResponseController(x.w)
	_ = rc.SetReadDeadline(time.Now().Add(readBodyTimeout))
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
	kind, params, err := mime.ParseMediaType(x.r.Header.Get("Content-Type"))
	if err != nil {
		kind = "application/json"
	}
	fail := func(err error, limit int64) *apiError {
		var known *apiError
		if errors.As(err, &known) {
			return known
		}
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			return &apiError{status: http.StatusRequestEntityTooLarge, typ: "invalid_request_error", code: "request_too_large", text: fmt.Sprintf("请求体超过上限 %d MiB", limit>>20)}
		}
		var pe *net.OpError
		if errors.As(err, &pe) || errors.Is(err, io.ErrUnexpectedEOF) {
			return invalid("没有收到完整的请求体，请重试")
		}
		return invalid("%s", err)
	}
	if kind == "multipart/form-data" {
		if cs := params["charset"]; cs != "" && !strings.EqualFold(cs, "utf-8") {
			return nil, invalid("表单只支持 UTF-8，不支持 charset=%s", cs)
		}
		pl, err := parseForm(http.MaxBytesReader(x.w, x.r.Body, maxUploadBody), params["boundary"], x.p.spoolDir, x.cfg.checkField)
		if err != nil {
			return nil, fail(err, maxUploadBody)
		}
		return pl, nil
	}
	if kind != "application/json" && !strings.HasSuffix(kind, "+json") {
		return nil, &apiError{status: http.StatusUnsupportedMediaType, typ: "invalid_request_error", code: "unsupported_media_type", text: "不支持 Content-Type " + kind + "，请用 application/json；上传文件用 multipart/form-data"}
	}
	b, err := io.ReadAll(http.MaxBytesReader(x.w, x.r.Body, maxJSONBody))
	if err != nil {
		return nil, fail(err, maxJSONBody)
	}
	pl, err := parseJSON(b, x.r.URL.Path == "/v1/chat/completions" || x.r.URL.Path == "/v1/completions")
	if err != nil {
		return nil, invalid("%s", err)
	}
	if e := x.cfg.checkMedia(b); e != nil {
		return nil, e
	}
	return pl, nil
}

// route 由服务名得到可选的部署。
func (x *exchange) route(service string) *apiError {
	x.model = service
	x.idle, x.total = defaultStreamIdle, defaultRequestTimeout
	if k := x.who.key; k != nil && k.Benchmark && k.BenchmarkReplica != "" {
		return x.pin(service, k.BenchmarkReplica)
	}
	if service == "" {
		return invalid("缺少 model，应填写服务名")
	}
	s := x.cfg.services[service]
	if !x.who.allows(s) {
		return x.unknownService(service)
	}
	x.service = service
	x.targets, x.fallback = x.admit(s, s.Targets), x.admit(s, s.Fallback)
	for i := range x.fallback {
		x.fallback[i].weight = 1
	}
	if len(x.targets)+len(x.fallback) == 0 && len(x.barred) > 0 {
		return x.barred[0]
	}
	x.byLoad = s.Routing == routingLeastLoad
	if s.StreamIdleMs > 0 {
		x.idle = time.Duration(s.StreamIdleMs) * time.Millisecond
	}
	if s.RequestTimeoutMs > 0 {
		x.total = time.Duration(s.RequestTimeoutMs) * time.Millisecond
	}
	return nil
}

// pin 把压测请求固定到已摘出转发的副本，相当于直接访问它所在的部署，不要求有同名的服务。
func (x *exchange) pin(model, replica string) *apiError {
	d, on := x.p.bal.find(replica)
	if !on {
		return unavailable("benchmark_replica_unavailable", "压测的副本 %s 已经停止，或还没有从转发里摘出", replica)
	}
	t := target{deployment: d, weight: 1}
	if s := x.cfg.services[model]; s != nil { // 按服务名压测时，沿用服务指定的适配器
		for _, o := range s.Targets {
			if o.Deployment == d {
				t.adapter = o.Adapter
			}
		}
	}
	x.benchmark, x.targets = replica, []target{t}
	return nil
}

// acquire 选一个副本，都满了就排队。备用目标不排队：排不上才去的它。
func (x *exchange) acquire(ctx context.Context, c choice) (*lease, error) {
	if !c.ordinary() {
		return x.p.bal.pick(c)
	}
	w := waiter{choice: c, service: x.service, key: x.who.id, priority: max(-1, min(1, x.who.key.GetPriority()))}
	left := shareWait
	if x.tier == 0 {
		s := x.cfg.services[x.service]
		if w.most = int64(s.GetMaxQueue()); s != nil && s.MaxQueue == nil {
			w.most = x.p.bal.most(x.targets)
		}
		w.front = x.attempts > 0 // 轮到过，只是那个副本不行
		left = cmp.Or(time.Duration(s.GetQueueTimeoutMs())*time.Millisecond, defaultQueueTimeout) - x.queued
	}
	var since time.Time
	l, err := x.p.bal.acquire(ctx, w, time.Now().Add(left), func() {
		since = time.Now()
		x.enter(stageQueue)
		x.dog.hold(left)
	})
	if !since.IsZero() {
		x.dog.hold(0)
		if x.tier == 0 {
			x.queued += time.Since(since)
		}
	}
	return l, err
}

// overloaded 是忙不过来时的回答。
func (x *exchange) overloaded() *apiError {
	x.p.overload.use(x.service, x.p.now())
	why := "副本都在处理上限那么多的请求，排队的也满了"
	if x.queued > 0 {
		why = fmt.Sprintf("排了 %.3g 秒还没有轮到", max(x.queued.Seconds(), 0.1))
	} else if s := x.cfg.services[x.service]; s != nil && s.MaxQueue != nil && *s.MaxQueue == 0 {
		why = "副本都在处理上限那么多的请求，这个服务设成了不排队"
	}
	return &apiError{status: http.StatusServiceUnavailable, typ: "server_error", code: codeOverloaded, retryAfter: "5",
		text: fmt.Sprintf("服务 %s 现在忙不过来：%s。请稍后重试，或让管理员增加副本", x.service, why)}
}

// pick 选一个副本。分流的目标都用不了时，依次换到备用目标；换过去就不再回头。tried 是已经试过的。
func (x *exchange) pick(ctx context.Context, tried map[string]bool, estimate int64) (*lease, *apiError) {
	c := choice{path: x.r.URL.Path, tried: tried, estimate: estimate, byLoad: x.byLoad, prefix: x.prefix}
	switch {
	case x.benchmark != "":
		c.only, c.benchmark, c.prefix = x.benchmark, true, 0
	case x.sticky != "": // 之前的响应可能就是备用目标给的
		c.only, c.sticky, c.endpoint, c.prefix = x.sticky, true, x.endpoint, 0
	}
	if isUpgrade(x.r) {
		c.sessions = x.p.limits.sessions
	}
	var err error
	for {
		c.targets, c.voice = x.targets, x.tier > 0 && x.voice != nil
		if c.sticky {
			c.targets = slices.Concat(x.targets, x.fallback)
		} else if x.tier > 0 {
			c.targets = x.fallback[x.tier-1 : x.tier]
		}
		failed := errNoReplica
		if x.tier > 0 && !c.sticky && c.targets[0].external && x.busy && !c.targets[0].overload {
			failed = errBusy // 自己的部署只是忙不过来，没写明就不去外部
		} else if x.tries <= maxRetries {
			var l *lease
			if l, failed = x.acquire(ctx, c); failed == nil {
				return l, nil
			}
			if ctx.Err() != nil {
				return nil, &apiError{status: statusClientClosed, typ: "server_error", code: codeClientClosed, text: "调用方已断开"}
			}
		}
		if err == nil || errors.Is(failed, errBusy) {
			err = failed
		}
		// 分流的目标还好好的，只是不支持这个接口，那是请求写错了，不转。
		if c.only != "" || x.tier == len(x.fallback) || x.tier == 0 && errors.Is(failed, errNoPath) {
			break
		}
		x.busy = x.busy || errors.Is(failed, errFull) || errors.Is(failed, errBusy)
		x.tier, x.tries = x.tier+1, 0
	}
	what := "服务 " + x.service
	if x.service == "" {
		what = "部署 " + x.targets[0].deployment
	}
	switch {
	case errors.Is(err, errNoPath):
		return nil, &apiError{status: http.StatusNotFound, typ: "invalid_request_error", code: "endpoint_not_supported", text: fmt.Sprintf("%s 不支持接口 %s。请换用支持它的服务，或在引擎版本的 endpoints 里声明这个接口", what, x.r.URL.Path)}
	case errors.Is(err, errFull):
		return nil, sessionsFull(what)
	case errors.Is(err, errBusy):
		return nil, x.overloaded()
	case x.sticky != "" && !x.serves(x.sticky):
		return nil, previousNotFound()
	}
	e := unavailable("no_available_replica", "%s 暂时没有可用的副本。请稍后重试，或在控制台查看部署状态", what)
	if len(x.barred) > 0 {
		e.text += "。另外，" + x.barred[0].text
	}
	return nil, e
}

func sessionsFull(what string) *apiError {
	return &apiError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "sessions_full", retryAfter: "5",
		text: what + " 的实时会话已满。请等其他会话结束后重试，或让管理员增加副本、调大部署的 maxSessions"}
}

// answered 表示副本接住了请求：恢复它，用的是备用目标时记一笔。
func (x *exchange) answered(l *lease) {
	l.ok()
	if x.tier > 0 && !x.special {
		x.p.fallback.use(x.service, l.deployment, x.busy, x.p.now())
	}
}

// serves 判断副本还在，并且属于当前服务。
func (x *exchange) serves(replica string) bool {
	d, _ := x.p.bal.find(replica)
	return slices.ContainsFunc(slices.Concat(x.targets, x.fallback), func(t target) bool { return t.deployment == d })
}

var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// outHeader 生成转发给引擎的请求头：去掉调用方的身份，换上引擎密钥。
func outHeader(in http.Header, l *lease) http.Header {
	h := in.Clone()
	for _, f := range in.Values("Connection") {
		for n := range strings.SplitSeq(f, ",") {
			h.Del(strings.TrimSpace(n))
		}
	}
	for _, n := range hopHeaders {
		h.Del(n)
	}
	for _, n := range []string{"Authorization", "Cookie", "X-Api-Key", headerEndUser, "Accept-Encoding", "Content-Length", "Expect"} {
		h.Del(n)
	}
	if h.Get("User-Agent") == "" {
		h.Set("User-Agent", "")
	}
	h.Set("Authorization", "Bearer "+l.engineKey)
	return h
}

var (
	errIdle   = errors.New("流式响应中断：太久没有新内容")
	errTotal  = errors.New("请求超过总时长上限")
	errClosed = errors.New("调用方已断开")
)

// watchdog 到期后取消请求。流式按两块数据的间隔计时，非流式按总时长计时。
type watchdog struct {
	timer *time.Timer
	idle  atomic.Bool
	gap   time.Duration
}

func (x *exchange) watch(cancel context.CancelCauseFunc, stream bool) *watchdog {
	d := &watchdog{gap: x.idle}
	d.idle.Store(stream)
	first := x.total
	if stream {
		first = x.idle
	}
	d.timer = time.AfterFunc(first, func() {
		if d.idle.Load() {
			cancel(errIdle)
		} else {
			cancel(errTotal)
		}
	})
	return d
}

func (d *watchdog) toStream() {
	d.idle.Store(true)
	d.timer.Reset(d.gap)
}

func (d *watchdog) tick() { d.hold(0) }

// hold 重新开始计时，并多给一段时间。排队不算“没有新内容”，但要算进总时长。
func (d *watchdog) hold(more time.Duration) {
	if d != nil && d.idle.Load() {
		d.timer.Reset(d.gap + more)
	}
}

// request 生成转发的请求，并选好用哪个连接池。
func (x *exchange) request(ctx context.Context, l *lease, pl *payload) (*http.Transport, *http.Request, error) {
	if e := x.outside(); e != nil {
		req, err := x.externalRequest(ctx, e, l, pl)
		return x.cfg.outside, req, err
	}
	to := names{model: l.model, previous: x.previous}
	if x.voice != nil {
		to.voice = engineVoice(x.voice.Id)
	}
	body, size := pl.open(to)
	u := url.URL{Scheme: "http", Host: l.addr, Path: x.r.URL.Path, RawQuery: x.query(l.model)}
	req, err := http.NewRequestWithContext(ctx, x.r.Method, u.String(), body)
	if err != nil {
		return nil, nil, err
	}
	req.ContentLength = size
	req.Header = outHeader(x.r.Header, l)
	return x.p.transport, req, nil
}

// send 向副本或外部来源发一次请求。sent 为假表示连接没有建立，请求确定没有被处理。
func (x *exchange) send(ctx context.Context, l *lease, pl *payload) (resp *http.Response, sent bool, err error) {
	var connected atomic.Pointer[time.Time]
	var settle *time.Timer
	x.enter(stageConnect)
	if l.probe {
		settle = time.AfterFunc(time.Hour, l.ok)
		settle.Stop()
		defer settle.Stop()
	}
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
		now := time.Now()
		connected.Store(&now)
		if settle != nil {
			settle.Reset(probeSettle)
		}
	}})
	transport, req, err := x.request(ctx, l, pl)
	if err != nil {
		return nil, false, err
	}
	x.traceSend(req.Header, l)
	resp, err = transport.RoundTrip(req)
	at := connected.Load()
	if at != nil {
		x.sent = true
		x.steps.enter(stageWait, *at)
	}
	return resp, at != nil, err
}

// query 改写查询参数里的服务名。
func (x *exchange) query(model string) string {
	q := x.r.URL.Query()
	if !q.Has("model") {
		return x.r.URL.RawQuery
	}
	q.Set("model", model)
	return q.Encode()
}

// forward 选副本、转发、必要时重试，返回状态码和 token 数。
func (x *exchange) forward(pl *payload) (int, tokens) {
	ctx, cancel := context.WithCancelCause(x.r.Context())
	defer cancel(nil)
	dog := x.watch(cancel, pl.stream)
	x.dog = dog
	defer dog.timer.Stop()

	x.enter(stagePick)
	tried := map[string]bool{}
	l, e := x.pick(ctx, tried, pl.estimate)
	switch {
	case ctx.Err() != nil:
		if l != nil {
			l.release()
		}
		return x.aborted(context.Cause(ctx)), tokens{}
	case e != nil:
		return x.reject(e), tokens{}
	}
	defer func() { l.release() }()
	for {
		x.lease = l
		x.attempts++
		x.tries++
		tried[l.replicaID] = true
		var resp *http.Response
		var sent bool
		var err error
		if x.voice != nil {
			x.enter(stageConnect)
			var e *apiError
			if e, err = x.p.voices.ensure(ctx, l, x.voice.Id); e != nil {
				if ctx.Err() != nil {
					return x.aborted(context.Cause(ctx)), tokens{}
				}
				return x.reject(e), tokens{}
			}
		}
		if err == nil {
			resp, sent, err = x.send(ctx, l, pl)
		}
		if err == nil && x.voice != nil && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound) && x.p.voices.restore(ctx, l, x.voice.Id) {
			_ = resp.Body.Close() // 副本重启过，音色没了；补上之后再发一次
			resp, sent, err = x.send(ctx, l, pl)
		}
		switch {
		case err != nil && ctx.Err() != nil:
			return x.aborted(context.Cause(ctx)), tokens{}
		case err != nil:
			l.fail()
			slog.Warn("转发失败，已暂时摘除副本", "request", x.id, "deployment", l.deployment, "replica", l.index, "address", l.addr, "sent", sent, "error", err)
			if !sent {
				if n := x.again(ctx, tried, pl.estimate); n != nil {
					l.release()
					l = n
					continue
				}
			}
			if sent {
				// 可能已经开始生成，重试会重复，把错误交给调用方决定。
				return x.reject(&apiError{status: http.StatusBadGateway, typ: "server_error", code: codeDisconnected, text: x.handler() + "在返回结果前断开了连接，请求可能已部分执行，网关没有自动重试。可以重新发送；" + x.advice()}), tokens{}
			}
			text := "连接不上副本。请稍后重试，或在控制台查看副本状态和节点的连通性检查"
			if x.outside() != nil {
				text = "连接不上" + x.handler() + "。请稍后重试，或让管理员检查网关所在的机器能不能访问它"
			}
			return x.reject(&apiError{status: http.StatusBadGateway, typ: "server_error", code: "replica_unreachable", retryAfter: "10", text: text}), tokens{}
		}
		do := x.judge(resp)
		if do.eject {
			l.fail()
			slog.Warn("副本返回错误，已暂时摘除", "request", x.id, "deployment", l.deployment, "replica", l.index, "status", resp.StatusCode)
		}
		if do.next {
			if n := x.again(ctx, tried, pl.estimate); n != nil {
				_ = resp.Body.Close()
				l.release()
				l = n
				continue
			}
		}
		switch {
		case do.own != nil:
			_ = resp.Body.Close()
			return x.reject(do.own), tokens{}
		case do.next && !do.eject:
			l.ok() // 它是好的，只是不接这个请求
		case !do.eject:
			x.answered(l)
		}
		tk, err := x.relay(resp, pl, dog)
		_ = resp.Body.Close()
		if err != nil {
			if ctx.Err() != nil {
				err = context.Cause(ctx)
			}
			return x.broken(err, resp), tk
		}
		return resp.StatusCode, tk
	}
}

// again 在一个副本不行之后再选一个，没有时返回空。
func (x *exchange) again(ctx context.Context, tried map[string]bool, estimate int64) *lease {
	at := x.steps.at
	l, _ := x.pick(ctx, tried, estimate)
	x.enter(at)
	return l
}

// reject 返回一个错误，并记下错误代码。
func (x *exchange) reject(e *apiError) int {
	x.status, x.code = e.status, e.code
	if !x.wrote {
		writeError(x.w, x.r, e.withID(x.id))
	}
	return e.status
}

func timeoutError(cause error, x *exchange) *apiError {
	if errors.Is(cause, errIdle) {
		return &apiError{status: http.StatusGatewayTimeout, typ: "server_error", code: "stream_idle_timeout", text: fmt.Sprintf("%s %s 没有新内容，已断开。请重试；确实需要更久时，在服务里调大 streamIdleTimeout", x.handler(), x.idle)}
	}
	return &apiError{status: http.StatusGatewayTimeout, typ: "server_error", code: "request_timeout", text: fmt.Sprintf("请求超过 %s 仍未完成，已断开。请改用流式请求，或在服务里调大 requestTimeout", x.total)}
}

// aborted 处理还没有响应时的取消：超时，或调用方断开。
func (x *exchange) aborted(cause error) int {
	if errors.Is(cause, errIdle) || errors.Is(cause, errTotal) {
		return x.reject(timeoutError(cause, x))
	}
	x.code = codeClientClosed
	return statusClientClosed
}

// broken 处理返回到一半的错误。状态码已经发出，只能补一个错误事件，再异常断开，让调用方知道内容不完整。
func (x *exchange) broken(err error, resp *http.Response) int {
	if x.r.Context().Err() != nil || errors.Is(err, errClosed) {
		x.code = codeClientClosed
		return statusClientClosed
	}
	e := &apiError{status: http.StatusBadGateway, typ: "server_error", code: codeDisconnected, text: x.handler() + "在返回过程中断开，内容不完整。请重试；" + x.advice()}
	if errors.Is(err, errIdle) || errors.Is(err, errTotal) {
		e = timeoutError(err, x)
	}
	x.code = e.code
	slog.Warn("响应中断", "request", x.id, "deployment", x.lease.deployment, "replica", x.lease.index, "error", err)
	if isEventStream(resp) {
		_, _ = io.WriteString(x.w, e.withID(x.id).eventFor(x.r.URL.Path))
		_ = http.NewResponseController(x.w).Flush()
	}
	return -e.status // 负数表示写完用量后要异常断开
}

func isEventStream(resp *http.Response) bool {
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return kind == "text/event-stream"
}

var buffers = sync.Pool{New: func() any { b := make([]byte, 16<<10); return &b }}

// relay 把响应逐块转给调用方，不缓冲。
func (x *exchange) relay(resp *http.Response, pl *payload, dog *watchdog) (tokens, error) {
	h := x.w.Header()
	for k, vs := range resp.Header {
		if x.outside() == nil || slices.Contains(externalHeaders, k) {
			h[k] = vs
		}
	}
	for _, f := range resp.Header.Values("Connection") {
		for n := range strings.SplitSeq(f, ",") {
			h.Del(strings.TrimSpace(n))
		}
	}
	for _, n := range hopHeaders {
		h.Del(n)
	}
	h.Del(headerReplica)
	h.Set(headerRequest, x.id) // 有的引擎也会返回编号，以网关的为准
	h.Set(headerTarget, x.lease.deployment)
	if x.who.person != nil {
		h.Set(headerReplica, x.lease.title())
	}
	events := isEventStream(resp)
	filter := sseFilter{strip: pl.addedUsage}
	var whole edges
	isJSON := strings.Contains(resp.Header.Get("Content-Type"), "json")
	var tag *tagger
	var held []byte // 要改写标识的非流式响应
	if x.r.URL.Path == pathResponses && resp.StatusCode < 300 {
		tag = &tagger{tag: responseTag + x.lease.replicaID, sent: x.previous, original: pl.previous}
		if x.lease.endpoint > 0 {
			tag.tag += "." + strconv.Itoa(x.lease.endpoint)
		}
		if events {
			filter.edit = tag.event
		} else if !isJSON {
			tag = nil
		} else {
			h.Del("Content-Length")
		}
	}
	if events {
		dog.toStream()
		if filter.strip || filter.edit != nil {
			h.Del("Content-Length")
		}
	}
	rc := http.NewResponseController(x.w)
	x.w.WriteHeader(resp.StatusCode)
	x.wrote = true
	deadline := time.Time{}
	write := func(b []byte) error {
		if len(b) == 0 {
			return nil
		}
		now := time.Now()
		if x.firstByte.IsZero() {
			x.firstByte = now
			x.steps.enter(stageGenerate, now)
			x.lease.started()
		}
		if deadline.Sub(now) < writeStall/2 { // 不必每块都改
			deadline = now.Add(writeStall)
			_ = rc.SetWriteDeadline(deadline)
		}
		if _, err := x.w.Write(b); err != nil {
			return errClosed
		}
		if err := rc.Flush(); err != nil {
			return errClosed
		}
		return nil
	}
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	bp := buffers.Get().(*[]byte)
	defer buffers.Put(bp)
	for {
		n, err := resp.Body.Read(*bp)
		if n > 0 {
			dog.tick()
			chunk := (*bp)[:n]
			if events {
				chunk = filter.feed(chunk)
				x.returned = filter.chunks
			} else {
				if whole.write(chunk); isJSON { // 音频和图片的字节数和 token 没有关系
					x.returned = whole.size / bytesPerToken
				}
				if tag != nil {
					held = append(held, chunk...)
					if chunk = nil; len(held) > maxResponseBody {
						chunk, held, tag = held, nil, nil // 太长就不改写了
					}
				}
			}
			if werr := write(chunk); werr != nil {
				return filter.tokens, werr
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return filter.tokens, err
		}
	}
	if len(held) > 0 {
		if err := write(tag.object(held)); err != nil {
			return whole.tokens(), err
		}
	}
	if err := write(filter.rest()); err != nil {
		return filter.tokens, err
	}
	if !events && resp.StatusCode < 300 && isJSON {
		return whole.tokens(), nil
	}
	return filter.tokens, nil
}

// finish 记录用量。只有长度和时间，没有内容。
func (x *exchange) finish(status int, tk tokens, stream bool) {
	abort := status < 0
	if abort {
		status = -status
	}
	end := x.p.now()
	x.used, x.status, x.stream = tk, status, stream
	if status >= 400 && x.code == "" {
		x.code = codeReplica
	}
	project, person := x.owner()
	rejected := x.code == codeOverloaded
	if wire.Failed(int32(status)) { //nolint:gosec // HTTP 状态码
		tk = tokens{} // 没有成功的不算用量
	}
	rec := &pb.RequestRecord{
		Project: project, Person: person,
		UnixMs: x.start.UnixMilli(), KeyId: x.who.id, Service: x.service, InputTokens: tk.in, OutputTokens: tk.out, CachedTokens: tk.cached, ReasoningTokens: tk.reasoning, Images: x.images,
		Rejected: rejected, Status: int32(status), LatencyMs: ms(end.Sub(x.start)), Stream: stream, Endpoint: x.r.URL.Path, //nolint:gosec // HTTP 状态码
	}
	rec.EndUser, rec.ByEndUser = x.endUser()
	rec.Cost = wire.Cost(x.price(), rec)
	if stream && !x.firstByte.IsZero() { // 非流式请求生成完才有第一个字节，那是总时间，不是首 token
		rec.TtftMs = ms(x.firstByte.Sub(x.start))
	}
	if x.lease != nil {
		rec.Deployment, rec.ReplicaId = x.lease.deployment, x.lease.recorded()
	}
	if x.voice != nil {
		rec.Voice = x.voice.Id
	}
	if !x.benchmarking() { // 压测不计入用量和流量形状
		x.p.record(rec)
	}
	if abort {
		panic(http.ErrAbortHandler)
	}
}

// price 是请求开始时的单价，没有填时为空。由外部来源处理、那边又单独填了单价的，用那边的。
func (x *exchange) price() *pb.GwPrice {
	if p := x.outside().GetPrices(); p != nil && p[x.lease.model] != nil {
		return p[x.lease.model]
	}
	return x.cfg.services[x.service].GetPrice()
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

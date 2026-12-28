// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yaibest/yaihub/internal/pki"
)

// 选主见设计 02“控制面重启或切换”。主实例持有一个会话级的 PostgreSQL 建议锁：
// 进程退出或连接断开，锁自动释放，备实例在下一次尝试时拿到。
const (
	leaderLock  = 7462
	leaderRetry = 2 * time.Second
	// 主实例连不上数据库超过这个时间就主动退下，让节点和网关去连新的主实例。
	leaderGrace = 8 * time.Second
)

// leadership 是一次任期。
type leadership struct {
	ctx     context.Context
	cancel  context.CancelFunc
	fencing uint64
	since   time.Time
}

var errNotLeader = status.Error(codes.Unavailable, "本实例不是主控制面，请连接其他实例")

// term 返回当前任期；不是主实例时返回空。
func (s *Server) term() *leadership {
	t := s.lead.Load()
	if t == nil || t.ctx.Err() != nil {
		return nil
	}
	return t
}

// startedAt 是本实例开始担任主实例的时间。
func (s *Server) startedAt() time.Time {
	if t := s.lead.Load(); t != nil {
		return t.since
	}
	return s.started
}

// leaderLoop 反复竞选。拿到锁就运行 jobs，失去锁就停掉它们，再重新竞选。
func (s *Server) leaderLoop(ctx context.Context, jobs []func(context.Context)) {
	var last string
	for ctx.Err() == nil {
		err := s.leadOnce(ctx, jobs)
		if ctx.Err() != nil {
			return
		}
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if msg != last && msg != "" { // 数据库长时间不可用时不刷屏
			slog.Warn("暂时不是主实例", "err", err)
		}
		last = msg
		select {
		case <-ctx.Done():
		case <-time.After(leaderRetry):
		}
	}
}

func (s *Server) leadOnce(ctx context.Context, jobs []func(context.Context)) error {
	cfg := s.db.Config().ConnConfig.Copy()
	// 主实例所在的机器断电时，靠保活探测让数据库尽快释放锁。
	for k, v := range map[string]string{"tcp_keepalives_idle": "5", "tcp_keepalives_interval": "3", "tcp_keepalives_count": "3", "tcp_user_timeout": "14000"} {
		cfg.RuntimeParams[k] = v
	}
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	conn, err := pgx.ConnectConfig(c, cfg)
	cancel()
	if err != nil {
		return err
	}
	defer func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = conn.Close(c)
	}()
	for {
		ok := false
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := conn.QueryRow(c, `SELECT pg_try_advisory_lock($1)`, leaderLock).Scan(&ok)
		cancel()
		if err != nil {
			return err
		}
		if ok {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(leaderRetry):
		}
	}
	t, err := s.takeOver(ctx)
	if err != nil {
		return err
	}
	slog.Info("本实例成为主控制面", "fencing_token", t.fencing, "url", s.cfg.AdvertiseURL)
	var wg sync.WaitGroup
	for _, job := range jobs {
		wg.Go(func() { job(t.ctx) })
	}
	err = watchLock(t.ctx, conn)
	t.cancel()
	s.nodes.closeAll()
	s.gateways.closeAll()
	wg.Wait()
	if ctx.Err() == nil {
		slog.Warn("本实例不再是主控制面", "err", err)
	}
	return err
}

// watchLock 守着锁所在的连接。连接断了，锁就没了；短暂的查询超时先容忍一会儿。
func watchLock(ctx context.Context, conn *pgx.Conn) error {
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(leaderRetry):
		}
		c, cancel := context.WithTimeout(ctx, leaderGrace-leaderRetry)
		err := conn.Ping(c)
		cancel()
		if err == nil {
			last = time.Now()
			continue
		}
		if conn.IsClosed() || time.Since(last) > leaderGrace {
			return errors.Join(errors.New("与数据库的连接断开"), err)
		}
	}
}

// takeOver 开始新的任期：防脑裂令牌加大，重新读取可能被前任改过的内容。
func (s *Server) takeOver(ctx context.Context) (*leadership, error) {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var fencing, epoch int64
	settings := s.globalSettings()
	// 用时间做下限：从旧备份恢复之后，令牌仍然比以前发出过的大。
	if err := s.db.QueryRow(c, `UPDATE cluster SET fencing=greatest(fencing+1, extract(epoch FROM now())::bigint), leader_url=$1 RETURNING fencing, epoch, settings`, s.cfg.AdvertiseURL).Scan(&fencing, &epoch, &settings); err != nil {
		return nil, err
	}
	// 前任退出时没做完的节点操作不会再有结果。
	if _, err := s.db.Exec(c, `UPDATE nodes SET busy='' WHERE busy<>''`); err != nil {
		return nil, err
	}
	// 前任可能更新过目录。
	if err := s.loadCatalog(c); err != nil {
		return nil, err
	}
	away, err := s.loadAway(c)
	if err != nil {
		return nil, err
	}
	s.gateways.ledger.reset(away)
	s.epoch.Store(uint64(epoch)) //nolint:gosec // 纪元号由 NewEpoch 生成，不会是负数
	s.settingsMu.Lock()
	s.settings = settings
	s.settingsMu.Unlock()
	t := &leadership{fencing: uint64(fencing), since: time.Now()} //nolint:gosec // 由时间和自增得到，不会是负数
	s.watch.begin(t.since)
	t.ctx, t.cancel = context.WithCancel(ctx)
	s.lead.Store(t)
	return t, nil
}

// fenced 确认数据库里的令牌还是本实例的。在每个写集群状态的事务里检查，旧主晚到的写入会失败。
func (s *Server) fenced(ctx context.Context, tx pgx.Tx) error {
	t := s.lead.Load()
	if t == nil {
		return nil // 没有参与选主的用法，例如单元测试直接调用
	}
	var now int64
	if err := tx.QueryRow(ctx, `SELECT fencing FROM cluster`).Scan(&now); err != nil {
		return err
	}
	if uint64(now) != t.fencing { //nolint:gosec // 同上
		return &apiError{http.StatusServiceUnavailable, "internal", "主控制面刚刚切换，请重试"}
	}
	return nil
}

// presenceLoop 登记本实例的地址，节点和网关据此知道还可以连谁。
func (s *Server) presenceLoop(ctx context.Context) {
	for {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := s.db.Exec(c, `INSERT INTO controllers (url, metrics_port) VALUES ($1,$2) ON CONFLICT (url) DO UPDATE SET metrics_port=excluded.metrics_port, last_seen=now()`, s.cfg.AdvertiseURL, s.metricsPort())
		if err == nil {
			_, err = s.db.Exec(c, `DELETE FROM controllers WHERE last_seen < now()-interval '7 days'`)
		}
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Debug("登记实例地址失败", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

// servers 列出一周内出现过的全部实例。
func (s *Server) servers(ctx context.Context) (out []string, err error) {
	err = s.db.QueryRow(ctx, `SELECT coalesce(array_agg(url ORDER BY url), '{}') FROM controllers`).Scan(&out)
	return out, err
}

const (
	headerPeer     = "X-Yaihub-Peer"
	headerClientIP = "X-Yaihub-Client-Ip"
)

// peerSecret 只有共用同一份数据目录的实例才算得出来。
func (s *Server) peerSecret() string {
	h := sha256.Sum256([]byte("peer\x00" + s.gatewayToken + "\x00" + s.metricsToken))
	return hex.EncodeToString(h[:])
}

// fromPeer 判断请求是不是另一个实例转来的；是的话采信它写的来源地址。
func (s *Server) fromPeer(r *http.Request) bool {
	return subtle.ConstantTimeCompare([]byte(r.Header.Get(headerPeer)), []byte(s.peerSecret())) == 1
}

// forward 让备实例也能提供管理接口：把请求原样转给主实例。
// 控制台的静态文件和健康检查由每个实例自己回答。
func (s *Server) forward(next http.Handler) http.Handler {
	secret := s.peerSecret()
	proxy := &httputil.ReverseProxy{
		FlushInterval: -1, // 日志和事件是流式的
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: s.ca.Pool(), ServerName: pki.ServerName, MinVersion: tls.VersionTLS12},
			DialContext:     (&net.Dialer{Timeout: 3 * time.Second}).DialContext, TLSHandshakeTimeout: 5 * time.Second,
			ResponseHeaderTimeout: 30 * time.Minute, IdleConnTimeout: time.Minute, MaxIdleConnsPerHost: 16,
		},
		Rewrite: func(p *httputil.ProxyRequest) {
			u, _ := p.In.Context().Value(leaderKey).(*url.URL)
			p.SetURL(u)
			p.Out.Host = p.In.Host
			p.Out.Header.Set(headerPeer, secret)
			p.Out.Header.Set(headerClientIP, clientIP(p.In))
		},
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("转发给主实例失败", "err", err)
			writeError(w, r, unavailable("连不上主控制面，可能正在切换；请稍后重试"))
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.term() != nil {
			next.ServeHTTP(w, r)
			return
		}
		if s.fromPeer(r) { // 对方以为本实例是主，说明正在切换；不再转，避免来回转圈
			writeError(w, r, unavailable("主控制面正在切换，请稍后重试"))
			return
		}
		var leader string
		if err := s.db.QueryRow(r.Context(), `SELECT leader_url FROM cluster`).Scan(&leader); err != nil {
			writeError(w, r, unavailable("数据库不可用，管理操作暂时做不了；推理不受影响"))
			return
		}
		u, err := url.Parse(leader)
		if err != nil || u.Host == "" || leader == s.cfg.AdvertiseURL {
			writeError(w, r, unavailable("还没有选出主控制面，请稍后重试"))
			return
		}
		proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), leaderKey, u)))
	})
}

func unavailable(msg string) error {
	return &apiError{http.StatusServiceUnavailable, "internal", msg}
}

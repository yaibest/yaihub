// SPDX-License-Identifier: Apache-2.0

// Package controlplane 是控制面：管理接口、调度、调和、故障处理、事件、鉴权。
package controlplane

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/objstore"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/sealed"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// Config 是控制面的启动参数。
type Config struct {
	Listen      string
	DataDir     string
	DatabaseURL string
	// PublicURL 是节点和浏览器访问控制面的地址，写进节点加入命令和证书。
	PublicURL string
	NodeImage string
	// GatewayURL 是控制面访问网关的地址，用于体验页。
	GatewayURL string
	// GatewayPublicURL 是调用方访问网关的地址，全局设置里没填时用它。
	GatewayPublicURL string
	// AdvertiseURL 是其他实例、节点和网关直接访问本实例的地址；只有一个实例时和 PublicURL 相同。
	AdvertiseURL    string
	TLSCert, TLSKey string
	Console         fs.FS

	// 下面几项用于测试，零值表示默认。
	Tick      time.Duration
	LostAfter time.Duration
	// ScaleMinute 是自动扩缩规则里的一分钟。
	ScaleMinute time.Duration
	// ReconnectGrace 是控制面刚启动或刚恢复时，给还没重连上的节点多久。
	ReconnectGrace time.Duration
	Hub            *http.Client // 访问模型源
	// Recheck 是事件、日志这类长连接开着的时候，多久重查一次账号。
	Recheck time.Duration

	// VoiceStore 是音色的存放位置，空表示数据目录；格式见 objstore.Open。
	VoiceStore string
	S3Keys     objstore.Keys

	// MetricsListen 是 Prometheus 指标端点的监听地址，空表示不提供。
	MetricsListen string
}

// Server 是控制面实例。
type Server struct {
	cfg      Config
	db       *store.DB
	ca       *pki.CA
	cert     *pki.Reloader // 企业证书，没有时为空
	box      *sealed.Box
	catalog  atomic.Pointer[catalogSet]
	presets  []api.Preset
	hubPages hubCache
	// 立即更新官方配方的信号，和是不是正在更新。
	recipesKick chan struct{}
	recipesBusy atomic.Bool
	recipesFast float64
	bench       benchManager
	tune        tuneManager
	scaler      *scaler
	backup      backupJob
	started     time.Time
	reconciled  prometheus.Histogram
	metricsPort func() int32

	nodes    *nodeHub
	gateways *gatewayHub
	accounts sync.RWMutex // 记用量时读锁，换时区重算时写锁
	metrics  *metricStore
	feed     *feed
	logins   *loginGuard
	kick     chan struct{}
	lead     atomic.Pointer[leadership]
	watch    watch
	epoch    atomic.Uint64

	gatewayToken  string
	metricsToken  string
	gatewayClient *http.Client
	hub           *http.Client
	voices        objstore.Store

	settingsMu  sync.RWMutex
	directoryMu sync.Mutex // 同时只核对一遍 LDAP
	settings    api.GlobalSettings

	// blocked 是最近一次调和得到的“滚动更新为什么停着”。
	blockedMu sync.RWMutex
	blocked   map[string]string
}

// New 连接数据库、迁移、准备密钥。返回的 Server 还没有开始监听和调和。
func New(ctx context.Context, cfg Config) (*Server, error) {
	if cfg.Tick == 0 {
		cfg.Tick = 2 * time.Second
	}
	if cfg.LostAfter == 0 {
		cfg.LostAfter = defaultLostAfter
	}
	if cfg.ReconnectGrace == 0 {
		cfg.ReconnectGrace = defaultReconnectGrace
	}
	if cfg.Recheck == 0 {
		cfg.Recheck = defaultRecheck
	}
	if cfg.AdvertiseURL == "" {
		cfg.AdvertiseURL = cfg.PublicURL
	}
	db, err := store.Open(ctx, cfg.DatabaseURL, time.Minute)
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, db: db, started: time.Now(), scaler: newScaler(cfg.ScaleMinute), kick: make(chan struct{}, 1), backup: backupJob{kick: make(chan struct{}, 1)}, recipesKick: make(chan struct{}, 1), recipesFast: recipesFast, blocked: map[string]string{}, hub: cfg.Hub, reconciled: prometheus.NewHistogram(reconcileDuration), metricsPort: func() int32 { return 0 }}
	if err := s.init(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Server) init(ctx context.Context) (err error) {
	if err = s.db.Migrate(ctx); err != nil {
		return err
	}
	if s.ca, err = pki.LoadOrCreate(filepath.Join(s.cfg.DataDir, "ca")); err != nil {
		return err
	}
	var used bool
	if err = s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM secrets) OR EXISTS (SELECT 1 FROM members WHERE engine_key IS NOT NULL) OR EXISTS (SELECT 1 FROM voices)`).Scan(&used); err != nil {
		return err
	}
	if s.box, err = sealed.LoadOrCreate(s.cfg.DataDir, !used); err != nil {
		return err
	}
	if s.voices, err = objstore.Open(s.cfg.VoiceStore, filepath.Join(s.cfg.DataDir, "voices"), s.cfg.S3Keys, nil); err != nil {
		return fmt.Errorf("打开音色存储失败：%w", err)
	}
	if err = s.loadCatalog(ctx); err != nil {
		return err
	}
	if s.presets, err = catalog.Presets(); err != nil {
		return err
	}
	if err = s.seedEngines(ctx); err != nil {
		return err
	}
	// 网关只能读到这个子目录，读不到主密钥和 CA 私钥。
	gwDir := filepath.Join(s.cfg.DataDir, "gateway")
	if err = os.MkdirAll(gwDir, 0o755); err != nil {
		return err
	}
	if s.gatewayToken, err = secretFile(filepath.Join(gwDir, "token"), "gw-"); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(gwDir, "ca.crt"), s.ca.PEM, 0o644); err != nil {
		return err
	}
	if s.metricsToken, err = secretFile(filepath.Join(s.cfg.DataDir, "metrics.token"), "ym-"); err != nil {
		return err
	}
	var epoch int64
	if err = s.db.QueryRow(ctx, `SELECT epoch, settings FROM cluster`).Scan(&epoch, &s.settings); err != nil {
		return err
	}
	s.epoch.Store(uint64(epoch)) //nolint:gosec // 纪元号由 NewEpoch 生成，不会是负数
	if s.hub == nil {
		s.hub = &http.Client{Timeout: 20 * time.Second}
	}
	s.nodes, s.gateways, s.metrics, s.feed, s.logins = newNodeHub(s), newGatewayHub(s), newMetricStore(), newFeed(), newLoginGuard()
	// 网关的证书可能是企业自己的，也可能是内部签发的；连接只走内网，只用来转发体验请求。
	s.gatewayClient = &http.Client{Transport: &http.Transport{
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // 见上
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		ResponseHeaderTimeout: 30 * time.Minute, MaxIdleConnsPerHost: 16, IdleConnTimeout: time.Minute,
	}}
	return s.seedAdmin(ctx)
}

// secretFile 读取随机密钥文件，不存在时生成。
func secretFile(path, prefix string) (string, error) {
	b, err := os.ReadFile(path)
	if err == nil && len(b) > 0 {
		return strings.TrimSpace(string(b)), nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	v := wire.NewSecret(prefix)
	return v, os.WriteFile(path, []byte(v), 0o600)
}

// Close 释放数据库连接。
func (s *Server) Close() { s.db.Close() }

// locked 在事务里独占集群状态。修改部署、副本、节点归属的操作都经过它，与调和互斥。
func (s *Server) locked(ctx context.Context, fn func(pgx.Tx) error) error {
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7461)`); err != nil {
			return err
		}
		if err := s.fenced(ctx, tx); err != nil {
			return err
		}
		return fn(tx)
	})
}

// wake 让调和尽快再跑一次。
func (s *Server) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Server) globalSettings() api.GlobalSettings {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	return s.settings
}

// Handler 是 REST 和 gRPC 共用一个端口的入口。
func (s *Server) Handler() http.Handler {
	g := grpc.NewServer(grpc.MaxRecvMsgSize(64 << 20))
	pb.RegisterNodeServiceServer(g, s.nodes)
	pb.RegisterGatewayServiceServer(g, s.gateways)
	rest := s.rest()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			g.ServeHTTP(w, r)
			return
		}
		rest.ServeHTTP(w, r)
	})
}

// tlsConfig 按 SNI 选证书：节点代理和网关固定使用内部名字，拿到内部证书；其他访问使用企业证书（如果配置了）。
func (s *Server) tlsConfig() (*tls.Config, error) {
	hosts := []string{}
	for _, x := range []string{s.cfg.PublicURL, s.cfg.AdvertiseURL} {
		if u, err := url.Parse(x); err == nil && u.Hostname() != "" {
			hosts = append(hosts, u.Hostname())
		}
	}
	if h, err := os.Hostname(); err == nil {
		hosts = append(hosts, h)
	}
	var internal atomic.Pointer[tls.Certificate]
	var issued atomic.Int64
	issue := func() error {
		c, err := s.ca.ServerCert(hosts)
		if err != nil {
			return err
		}
		internal.Store(c)
		issued.Store(time.Now().Unix())
		return nil
	}
	if err := issue(); err != nil {
		return nil, err
	}
	if s.cfg.TLSCert != "" {
		var err error
		if s.cert, err = pki.NewReloader(s.cfg.TLSCert, s.cfg.TLSKey); err != nil {
			return nil, err
		}
	}
	custom := s.cert
	return &tls.Config{
		MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"},
		ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: s.ca.Pool(),
		GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if h.ServerName != pki.ServerName && custom != nil {
				return custom.Get()
			}
			// 证书有效期一年，长期不重启时每 30 天换一张。
			if time.Since(time.Unix(issued.Load(), 0)) > 30*24*time.Hour {
				if err := issue(); err != nil {
					slog.Error("更换内部证书失败", "err", err)
				}
			}
			return internal.Load(), nil
		},
	}, nil
}

// Run 监听端口并开始调和，直到 ctx 结束。
func (s *Server) Run(ctx context.Context) error {
	tc, err := s.tlsConfig()
	if err != nil {
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.cfg.Listen)
	if err != nil {
		return fmt.Errorf("监听 %s 失败：%w", s.cfg.Listen, err)
	}
	return s.Serve(ctx, ln, tc)
}

// Serve 在给定的监听器上运行。
func (s *Server) Serve(ctx context.Context, ln net.Listener, tc *tls.Config) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	srv := &http.Server{Handler: s.Handler(), TLSConfig: tc, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return ctx }, ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug)}
	var wg sync.WaitGroup
	// 调和、清理、告警、指标都由主实例做。
	jobs := []func(context.Context){s.watch.loop, s.reconcileLoop, s.upgradeLoop, s.housekeeping, s.notifyLoop, s.shipLoop, s.metricsLoop, s.benchLoop, s.recipesLoop, s.directoryLoop, s.catalogLoop, s.watchSnapshots, s.quotaLoop, s.backupLoop}
	wg.Go(func() { s.leaderLoop(ctx, jobs) })
	if m := s.listenMetrics(ctx); m != nil {
		wg.Go(func() {
			m.Run(ctx, func(err error) {
				slog.Warn("指标端口无法监听，Prometheus 暂时抓取不到", "address", s.cfg.MetricsListen, "err", err)
			})
		})
		s.metricsPort = m.Port
	}
	wg.Go(func() { s.presenceLoop(ctx) })
	go func() {
		<-ctx.Done()
		c, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		_ = srv.Shutdown(c)
		_ = srv.Close()
	}()
	slog.Info("控制面已启动", "listen", ln.Addr().String(), "ca_sha256", s.ca.Fingerprint())
	err := srv.ServeTLS(ln, "", "")
	cancel()
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

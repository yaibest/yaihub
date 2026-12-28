// SPDX-License-Identifier: Apache-2.0

// Package gateway 是推理网关：鉴权、选副本、转发、统计用量。
// 它始终是独立进程，只依赖本地快照工作；控制面和数据库都不可用时照常服务。
package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/yaibest/yaihub/internal/scrape"
)

const (
	shutdownGrace  = 30 * time.Second
	certCheckEvery = 10 * time.Second
	farewellWait   = 5 * time.Second // 退出前交上用量的最长时间
)

// Config 是网关的启动参数。
type Config struct {
	ID        string // 实例名，默认主机名
	Listen    string // 默认 :8000
	Server    string // 控制面地址，https://主机:端口；多个实例用逗号分隔
	CAFile    string // 控制面 CA 证书
	TokenFile string // 网关令牌
	DataDir   string // 快照和未上传的用量
	Pool      string // 只服务这个资源池，空表示全部
	TLSCert   string // 对外证书，和 TLSKey 都为空时提供 HTTP
	TLSKey    string

	MetricsListen string // Prometheus 指标端点，空表示不提供

	AccessLog io.Writer // 访问日志写到哪里，默认标准输出

	// OnListen 在开始监听后调用，供测试得到实际地址。
	OnListen func(net.Addr)
	// CertCheck 是检查证书文件变化的间隔，默认 10 秒。
	CertCheck time.Duration
	// VoiceSweep 是清理已删除音色的间隔，默认 1 分钟。
	VoiceSweep time.Duration
	// QuietFor 是多久没听到控制面的消息就重新连接，默认 30 秒。
	QuietFor time.Duration
}

// Run 启动网关，直到 ctx 结束。退出时先停止接收新请求，等进行中的请求最多 30 秒。
func Run(ctx context.Context, cfg Config) error {
	if cfg.ID == "" {
		cfg.ID, _ = os.Hostname()
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8000"
	}
	if cfg.CertCheck <= 0 {
		cfg.CertCheck = certCheckEvery
	}
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		return errors.New("TLS 证书和私钥要同时提供")
	}
	spoolDir := filepath.Join(cfg.DataDir, "uploads")
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		return fmt.Errorf("创建网关数据目录失败：%w", err)
	}
	usage, err := newRecorder(filepath.Join(cfg.DataDir, "usage"))
	if err != nil {
		return fmt.Errorf("创建网关数据目录失败：%w", err)
	}
	proxy := NewProxy(spoolDir, usage.add)
	proxy.quotas = newQuotaBook(filepath.Join(cfg.DataDir, quotaFile))
	proxy.quotas.load()
	usage.quotas = proxy.quotas
	proxy.log = usage.log
	if cfg.AccessLog == nil {
		cfg.AccessLog = os.Stdout
	}
	proxy.access, proxy.tracer.gateway = newAccessLog(cfg.ID, cfg.AccessLog), cfg.ID
	defer proxy.transport.CloseIdleConnections()
	if cfg.QuietFor <= 0 {
		cfg.QuietFor = quietFor
	}
	l := &link{cfg: cfg, proxy: proxy, usage: usage}
	if cfg.TLSCert != "" {
		if l.cert, err = loadCertificate(cfg.TLSCert, cfg.TLSKey); err != nil {
			return err
		}
	}
	var metrics *scrape.Endpoint
	if cfg.MetricsListen != "" { // 先监听，连上控制面时要报端口
		g := scrape.NewRegistry()
		g.MustRegister(l, proxy.meters.requests, proxy.meters.tokens, proxy.meters.first, proxy.meters.total, proxy.access.dropped, proxy.tracer.count)
		metrics = scrape.Listen(ctx, cfg.MetricsListen, l.metricsToken, g)
	}
	l.port = metrics.Port
	proxy.voices.fetch = l.voice
	if cfg.VoiceSweep <= 0 {
		cfg.VoiceSweep = voiceSweep
	}
	l.load()
	usage.recount()

	srv := &http.Server{
		Handler: proxy, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10,
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("监听 %s 失败：%w", cfg.Listen, err)
	}
	background, stop := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()
	scheme := "http"
	if l.cert != nil {
		wg.Go(func() { l.cert.watch(background, cfg.CertCheck) })
		srv.TLSConfig, scheme = l.cert.config(), "https"
	}
	wg.Go(func() { l.run(background) })
	if metrics != nil {
		wg.Go(func() {
			metrics.Run(background, func(err error) {
				slog.Warn("指标端口无法监听，Prometheus 暂时抓取不到", "address", cfg.MetricsListen, "error", err)
			})
		})
	}
	wg.Go(func() { proxy.watchLoad(background) })
	wg.Go(func() { proxy.access.run(background) })
	wg.Go(func() { proxy.tracer.run(background) })
	wg.Go(func() { proxy.watchVoices(background, cfg.VoiceSweep, l.connected) })
	wg.Go(func() {
		t := time.NewTicker(flushEvery)
		defer t.Stop()
		for {
			select {
			case <-background.Done():
				usage.flush(true)
				return
			case <-t.C:
				usage.flush(false)
			}
		}
	})
	slog.Info("网关已启动", "id", cfg.ID, "address", scheme+"://"+ln.Addr().String())
	if cfg.OnListen != nil {
		cfg.OnListen(ln.Addr())
	}
	done := make(chan error, 1)
	go func() {
		if srv.TLSConfig != nil {
			done <- srv.ServeTLS(ln, "", "")
		} else {
			done <- srv.Serve(ln)
		}
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	slog.Info("网关正在退出，等待进行中的请求")
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(c); err != nil {
		_ = srv.Close()
	}
	proxy.sessions.closeAll("网关正在停止，请重新连接")
	l.leave(farewellWait)
	return nil
}

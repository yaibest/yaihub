// SPDX-License-Identifier: Apache-2.0

// Package scrape 提供要令牌才能读的 Prometheus 指标端点，控制面、网关、节点代理共用。
package scrape

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const retryEvery = 30 * time.Second

// NewRegistry 返回的登记表里已经有本进程的内存、协程数、文件句柄数。
func NewRegistry() *prometheus.Registry {
	r := prometheus.NewRegistry()
	r.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return r
}

// Endpoint 是一个指标端点。
type Endpoint struct {
	addr string
	srv  *http.Server
	ln   net.Listener
	err  error
	port atomic.Int32
}

// Listen 开始监听。token 返回空时拒绝抓取。端口被占用不算启动失败，由 Run 一直重试。
func Listen(ctx context.Context, addr string, token func() string, g prometheus.Gatherer) *Endpoint {
	mux := http.NewServeMux()
	page := promhttp.HandlerFor(g, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError, MaxRequestsInFlight: 4, Timeout: 20 * time.Second})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		if t := token(); t == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+t)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "需要指标令牌", http.StatusUnauthorized)
			return
		}
		page.ServeHTTP(w, r)
	})
	e := &Endpoint{addr: addr, srv: &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second,
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug)}}
	e.listen(ctx)
	return e
}

func (e *Endpoint) listen(ctx context.Context) {
	if e.ln, e.err = (&net.ListenConfig{}).Listen(ctx, "tcp", e.addr); e.err == nil {
		e.port.Store(int32(e.ln.Addr().(*net.TCPAddr).Port)) //nolint:gosec // 端口号
	}
}

// Port 是正在监听的端口，没有监听时为 0。
func (e *Endpoint) Port() int32 {
	if e == nil {
		return 0
	}
	return e.port.Load()
}

// Run 提供服务，直到 ctx 结束。监听不了时告诉 busy，过一会儿再试。
func (e *Endpoint) Run(ctx context.Context, busy func(error)) {
	defer context.AfterFunc(ctx, func() { _ = e.srv.Close() })()
	for ctx.Err() == nil {
		if e.err == nil {
			err := e.srv.Serve(e.ln)
			e.port.Store(0)
			if errors.Is(err, http.ErrServerClosed) {
				return
			}
			e.err = err
		}
		busy(e.err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryEvery):
		}
		e.listen(ctx)
	}
}

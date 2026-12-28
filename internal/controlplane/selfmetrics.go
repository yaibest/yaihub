// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/scrape"
	"github.com/yaibest/yaihub/internal/store"
)

const (
	// statusEvery 是把快照的状态告诉网关的间隔。
	statusEvery = 10 * time.Second
	// snapshotStale：这么久没有成功生成过快照，就算旧了。
	snapshotStale = 2 * time.Minute
	scrapeTimeout = 3 * time.Second
)

// ---------- 快照的状态 ----------

// status 是一个资源池的网关现在应该有的快照版本，和最近一次成功生成快照的时间。
func (h *gatewayHub) status(pool string) *pb.SnapshotStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := &pb.SnapshotStatus{BuiltUnixMs: h.built.Load()}
	if v := h.views[pool]; v != nil {
		out.Version = v.snapshot.Version
	}
	return out
}

// watchSnapshots 发现一直生成不出快照，记事件。这时网关按旧的配置继续服务，不容易看出来。
func (s *Server) watchSnapshots(ctx context.Context) {
	stale := false
	for t := time.NewTicker(10 * time.Second); ; {
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
			stale = s.checkSnapshot(ctx, stale, time.Now())
		}
	}
}

func (s *Server) checkSnapshot(ctx context.Context, was bool, now time.Time) bool {
	last := time.UnixMilli(s.gateways.built.Load())
	if t := s.startedAt(); last.Before(t) {
		last = t // 刚接任，还没来得及生成
	}
	stale := now.Sub(last) > snapshotStale
	switch {
	case stale && !was:
		s.emit(ctx, api.LevelSerious, "platform", "SnapshotStale", fmt.Sprintf("已经 %d 秒没能生成新的配置。推理照常，但部署、服务、密钥的改动不会生效。原因见控制面的日志", int(now.Sub(last).Seconds())))
	case !stale && was:
		s.emit(ctx, api.LevelGood, "platform", "SnapshotRecovered", "能生成新的配置了，之前的改动会马上生效")
	}
	return stale
}

// ---------- 指标 ----------

var (
	descLeader        = prometheus.NewDesc("yaihub_server_leader", "是不是主控制面", nil, nil)
	descDatabaseUp    = prometheus.NewDesc("yaihub_server_database_up", "能不能访问数据库", nil, nil)
	descDatabase      = prometheus.NewDesc("yaihub_server_database_seconds", "抓取时执行一条最简单的查询用了多久", nil, nil)
	descSnapshot      = prometheus.NewDesc("yaihub_server_snapshot_timestamp_seconds", "最近一次成功生成网关配置的时间，只有主控制面有", nil, nil)
	descNodeOnline    = prometheus.NewDesc("yaihub_server_node_online", "节点是不是连着，只有主控制面有", []string{"node"}, nil)
	descGateways      = prometheus.NewDesc("yaihub_server_gateways_online", "连着的网关数，只有主控制面有", nil, nil)
	descBackup        = prometheus.NewDesc("yaihub_server_backup_timestamp_seconds", "上次备份成功的时间，从来没有备份过时没有这一项。只有主控制面有", nil, nil)
	descCert          = prometheus.NewDesc("yaihub_server_certificate_expiry_timestamp_seconds", "证书什么时候到期：console 是控制台用的企业证书，ca 是平台内部的 CA", []string{"certificate"}, nil)
	descPushBacklog   = prometheus.NewDesc("yaihub_server_push_backlog", "推送渠道还没送出去的事件数，只有主控制面有", []string{"channel"}, nil)
	descShipBacklog   = prometheus.NewDesc("yaihub_server_ship_backlog", "日志外送目标还没送出去的条数，只有主控制面有", []string{"sink", "stream"}, nil)
	reconcileBuckets  = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30}
	reconcileDuration = prometheus.HistogramOpts{Name: "yaihub_server_reconcile_seconds", Help: "调和一次用了多久", Buckets: reconcileBuckets}
)

// serverMeters 在抓取时读控制面当前的状态。
type serverMeters struct{ s *Server }

// Describe 实现 prometheus.Collector。
func (serverMeters) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descLeader, descDatabaseUp, descDatabase, descSnapshot, descNodeOnline, descGateways, descBackup, descCert, descPushBacklog, descShipBacklog} {
		ch <- d
	}
}

// Collect 实现 prometheus.Collector。
func (m serverMeters) Collect(ch chan<- prometheus.Metric) {
	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}
	flag := func(d *prometheus.Desc, on bool, labels ...string) {
		v := 0.0
		if on {
			v = 1
		}
		gauge(d, v, labels...)
	}
	s := m.s
	leader := s.term() != nil
	flag(descLeader, leader)
	if leader {
		if at := s.gateways.built.Load(); at > 0 {
			gauge(descSnapshot, float64(at)/1000)
		}
		_, n := s.gateways.inflight()
		gauge(descGateways, float64(n))
	}
	gauge(descCert, float64(s.ca.Cert.NotAfter.Unix()), "ca")
	if s.cert != nil {
		if c, err := s.cert.Get(); err == nil {
			gauge(descCert, float64(c.Leaf.NotAfter.Unix()), "console")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), scrapeTimeout)
	defer cancel()
	start := time.Now()
	_, err := s.db.Exec(ctx, `SELECT 1`)
	flag(descDatabaseUp, err == nil)
	if err != nil {
		return
	}
	gauge(descDatabase, time.Since(start).Seconds())
	if !leader {
		return
	}
	online := s.nodes.online()
	s.count(ctx, `SELECT name, '', 0 FROM nodes`, func(node, _ string, _ int64) { flag(descNodeOnline, slices.Contains(online, node), node) })
	s.count(ctx, `SELECT '', '', extract(epoch FROM backed_up_at)::bigint FROM cluster WHERE backed_up_at IS NOT NULL`, func(_, _ string, at int64) { gauge(descBackup, float64(at)) })
	for _, c := range s.globalSettings().Channels { // 没有积压的也要有，才看得出是 0 还是没配置
		s.count(ctx, `SELECT $1::text, '', count(*) FROM deliveries WHERE channel=$1 AND NOT done`, func(channel, _ string, n int64) { gauge(descPushBacklog, float64(n), channel) }, c.Name)
	}
	s.count(ctx, `SELECT sink, stream, greatest(0, CASE stream WHEN 'events' THEN `+streamEnd("events")+` WHEN 'audit' THEN `+streamEnd("audit")+` ELSE `+streamEnd("requests")+` END - last_id) FROM ship_cursors`,
		func(sink, stream string, n int64) { gauge(descShipBacklog, float64(n), sink, stream) })
}

// count 逐行读“名字、名字、数量”。读不出来的这一次就没有这一项。
func (s *Server) count(ctx context.Context, sql string, each func(a, b string, n int64), args ...any) {
	rows, err := s.db.Query(ctx, sql, args...)
	if err == nil {
		var a, b string
		var n int64
		_, err = pgx.ForEachRow(rows, []any{&a, &b, &n}, func() error { each(a, b, n); return nil })
	}
	if err != nil {
		slog.Warn("统计指标失败", "err", err)
	}
}

// listenMetrics 开始监听指标端点；没有配置时返回空。
func (s *Server) listenMetrics(ctx context.Context) *scrape.Endpoint {
	if s.cfg.MetricsListen == "" {
		return nil
	}
	g := scrape.NewRegistry()
	g.MustRegister(serverMeters{s}, s.reconciled)
	return scrape.Listen(ctx, s.cfg.MetricsListen, func() string { return s.metricsToken }, g)
}

// ---------- 服务发现 ----------

// metricsAddress 是 Prometheus 该去哪里抓这个网关。
// 从本机连过来的网关和控制面在同一台机器上，别的机器要用本实例对外的地址才访问得到。
func (s *Server) metricsAddress(peer string, port int32) string {
	if port <= 0 || peer == "" {
		return ""
	}
	if ip := net.ParseIP(peer); ip != nil && ip.IsLoopback() {
		peer = hostOf(s.cfg.AdvertiseURL)
	}
	return joinHostPort(peer, int(port))
}

func hostOf(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// metricsTargets 列出全部节点、控制面，和一天之内出现过的网关。刚断开的也要列出，Prometheus 才会报它抓不到。
func (s *Server) metricsTargets(ctx context.Context) ([]api.PrometheusTarget, error) {
	out := []api.PrometheusTarget{}
	add := func(address, label, name string) {
		out = append(out, api.PrometheusTarget{Targets: []string{address}, Labels: map[string]string{label: name}})
	}
	ns, err := store.Many[Node](ctx, s.db, `SELECT * FROM nodes ORDER BY name`)
	if err != nil {
		return nil, err
	}
	for i := range ns {
		if a := ns[i].address(); a != "" {
			add(joinHostPort(a, 19091), "node", ns[i].Name)
		}
	}
	rows, err := s.db.Query(ctx, `SELECT 'gateway', id, metrics_address, 0 FROM gateways WHERE metrics_address<>'' AND last_seen>now()-interval '1 day'
		UNION ALL SELECT 'server', url, '', metrics_port FROM controllers WHERE metrics_port>0 AND last_seen>now()-interval '1 day' ORDER BY 1, 2`)
	if err != nil {
		return nil, err
	}
	var label, name, address string
	var port int
	_, err = pgx.ForEachRow(rows, []any{&label, &name, &address, &port}, func() error {
		if port > 0 {
			name = hostOf(name)
			address = joinHostPort(name, port)
		}
		add(address, label, name)
		return nil
	})
	return out, err
}

// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// marshalStable 给出稳定的编码，用于判断内容有没有变化。
func marshalStable(m proto.Message) ([]byte, error) {
	return proto.MarshalOptions{Deterministic: true}.Marshal(m)
}

// gatewayHub 管理网关连接，推送快照，接收用量。
type gatewayHub struct {
	pb.UnimplementedGatewayServiceServer
	s           *Server
	version     atomic.Int64
	limits      *limitBook
	ledger      *ledger
	statusEvery time.Duration
	built       atomic.Int64 // 最近一次成功生成快照的时间，Unix 毫秒

	mu    sync.Mutex
	conns map[string]*gatewayConn
	views map[string]*gatewayView // 资源池 → 发给它的网关的快照；空名字是共用网关
}

type gatewayView struct {
	snapshot *pb.GatewaySnapshot
	content  []byte
}

type gatewayConn struct {
	id     string
	pool   string
	quotas bool // 认得额度，退出前会告别
	out    chan *pb.GatewayUpdate
	stop   context.CancelFunc
	last   atomic.Int64         // 最近一次收到消息，Unix 纳秒
	told   map[string]sentQuota // 最近一次告诉它的额度，空表示还没有告诉过；由账本的锁保护

	mu       sync.Mutex
	inflight map[string]int32
	sessions map[string]int32 // 按副本
	services map[string]int32 // 按服务
	// fallbacks 是它正在用备用目标的服务；为空指针表示连上以后还没有报过。
	fallbacks map[string]*pb.FallbackUse
	// overloaded 是它最近拒绝过请求的服务；为空指针表示连上以后还没有报过。
	overloaded []string
	ejected    []string // 因为出错暂时不用的副本和外部来源
	probes     map[string]chan *pb.ProbeResult
}

func newGatewayHub(s *Server) *gatewayHub {
	h := &gatewayHub{s: s, limits: newLimitBook(), ledger: newLedger(), statusEvery: statusEvery, conns: map[string]*gatewayConn{}, views: map[string]*gatewayView{}}
	h.version.Store(time.Now().UnixMilli()) // 重启后仍然比之前的大
	return h
}

// inflight 汇总全部网关上报的在途请求数。
func (h *gatewayHub) inflight() (map[string]int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]int{}
	for _, c := range h.conns {
		c.mu.Lock()
		for k, v := range c.inflight {
			out[k] += int(v)
		}
		c.mu.Unlock()
	}
	return out, len(h.conns)
}

// sessions 汇总全部网关的实时会话数，按副本和按服务。
func (h *gatewayHub) sessions() (replicas, services map[string]int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	replicas, services = map[string]int{}, map[string]int{}
	for _, c := range h.conns {
		c.mu.Lock()
		for k, v := range c.sessions {
			replicas[k] += int(v)
		}
		for k, v := range c.services {
			services[k] += int(v)
		}
		c.mu.Unlock()
	}
	return replicas, services
}

// tokenKey 是短期令牌的签名密钥。由网关令牌推出，所有控制面实例和网关得到的都一样。
func (h *gatewayHub) tokenKey() []byte {
	m := hmac.New(sha256.New, []byte(h.s.gatewayToken))
	m.Write([]byte("realtime client secrets"))
	return m.Sum(nil)
}

// closeAll 在退下主实例时断开全部网关。
func (h *gatewayHub) closeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.conns {
		c.stop()
	}
	h.views = map[string]*gatewayView{} // 可能已经过时，等下一个任期重新生成
}

// Sync 处理网关的双向流。
func (h *gatewayHub) Sync(stream grpc.BidiStreamingServer[pb.GatewayMessage, pb.GatewayUpdate]) error {
	term := h.s.term()
	if term == nil {
		return errNotLeader
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	defer context.AfterFunc(term.ctx, cancel)()
	md, _ := metadata.FromIncomingContext(ctx)
	auth := strings.Join(md.Get("authorization"), "")
	if subtle.ConstantTimeCompare([]byte(auth), []byte("Bearer "+h.s.gatewayToken)) != 1 {
		return status.Error(codes.Unauthenticated, "网关令牌不正确；请检查网关能否读到控制面数据目录里的 gateway/token")
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	hello := first.GetHello()
	if hello == nil || hello.Id == "" {
		return status.Error(codes.InvalidArgument, "第一条消息应为 GatewayHello")
	}
	if hello.Protocol < wire.MinProtocol || hello.Protocol > wire.Protocol {
		return status.Errorf(codes.FailedPrecondition, "网关的协议版本是 %d，控制面支持 %d–%d；请让两边的版本一致", hello.Protocol, wire.MinProtocol, wire.Protocol)
	}
	addrs := slices.Clone(hello.Addresses)
	if p := peerHost(ctx); p != "" && !slices.Contains(addrs, p) {
		addrs = append(addrs, p)
	}
	if hello.Pool != "" {
		if err := checkNames(ctx, h.s.db, "资源池", "pools", []string{hello.Pool}); err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
	}
	if _, err := h.s.db.Exec(ctx, `INSERT INTO gateways (id, addresses, version, pool, metrics_address, farewell) VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (id) DO UPDATE SET addresses=excluded.addresses, version=excluded.version, pool=excluded.pool, metrics_address=excluded.metrics_address, farewell=excluded.farewell, away_since=NULL, last_seen=now()`,
		hello.Id, addrs, hello.Version, hello.Pool, h.s.metricsAddress(peerHost(ctx), hello.MetricsPort), hello.Quotas); err != nil {
		return status.Error(codes.Unavailable, "数据库不可用")
	}
	c := &gatewayConn{id: hello.Id, pool: hello.Pool, quotas: hello.Quotas, out: make(chan *pb.GatewayUpdate, 64), stop: cancel, inflight: map[string]int32{}, probes: map[string]chan *pb.ProbeResult{}}
	c.last.Store(time.Now().UnixNano())
	h.mu.Lock()
	old := h.conns[c.id]
	h.conns[c.id] = c
	if v := h.views[c.pool]; v != nil {
		c.out <- &pb.GatewayUpdate{Kind: &pb.GatewayUpdate_Snapshot{Snapshot: v.snapshot}}
	}
	h.mu.Unlock()
	if old != nil {
		h.ledger.mu.Lock()
		shares := old.shares()
		h.ledger.mu.Unlock()
		if old.stop(); old.quotas { // 没等发现断开就连回来了，中间可能已经按自己的那一份用了一阵
			h.ledger.leave(c.id, shares)
		}
	}
	if c.quotas {
		h.ledger.back(c.id)
	} else {
		h.ledger.settled(c.id)
	}
	h.ledger.hurry()
	bye := false
	defer func() { h.depart(c, bye, term.ctx.Err() == nil) }()
	slog.Info("网关已连接", "gateway", c.id, "version", hello.Version, "addresses", addrs)
	h.s.wake() // 网关数量和放行地址变了
	limits := h.limits.join(c.id)
	defer func() { h.limits.leave(limits, c.quotas) }()
	go func() {
		status := time.NewTimer(0)
		defer status.Stop()
		for {
			var m *pb.GatewayUpdate
			select {
			case <-ctx.Done():
				return
			case <-status.C:
				status.Reset(h.statusEvery)
				m = &pb.GatewayUpdate{Kind: &pb.GatewayUpdate_Status{Status: h.status(c.pool)}}
			case <-limits.kick:
				m = &pb.GatewayUpdate{Kind: &pb.GatewayUpdate_Limits{Limits: h.limits.take(limits)}}
			case m = <-c.out:
			}
			// 同一条消息会发给多个网关，不能直接改它。
			if stream.Send(&pb.GatewayUpdate{Kind: m.Kind, FencingToken: term.fencing, Epoch: h.s.epoch.Load()}) != nil {
				cancel()
				return
			}
		}
	}()
	go func() { // 网关至少每 5 秒上报一次；太久没有消息就断开，让它重连
		for t := time.NewTicker(5 * time.Second); ; {
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
				h.limits.expire(time.Now())
				if time.Since(time.Unix(0, c.last.Load())) > 20*time.Second {
					cancel()
				}
			}
		}
	}()
	in := receive(ctx, stream.Recv)
	for {
		var x received[*pb.GatewayMessage]
		select {
		case <-ctx.Done(): // 退下主实例、被同名的新连接取代，或者太久没有消息
			slog.Info("网关连接断开", "gateway", c.id, "err", ctx.Err())
			return status.Error(codes.Unavailable, "控制面断开了连接，请重新连接")
		case x = <-in:
		}
		if x.err != nil {
			slog.Info("网关连接断开", "gateway", c.id, "err", x.err)
			return nil
		}
		c.last.Store(time.Now().UnixNano())
		switch k := x.m.Kind.(type) {
		case *pb.GatewayMessage_Stats:
			c.mu.Lock()
			c.inflight, c.sessions, c.services, c.ejected = k.Stats.Inflight, k.Stats.Sessions, k.Stats.ServiceSessions, k.Stats.Ejected
			c.mu.Unlock()
			if a, b := c.reportFallbacks(k.Stats.Fallbacks), c.reportOverloads(k.Stats.Overloaded); a || b {
				h.s.wake()
			}
			h.limits.report(limits, k.Stats)
			if c.quotas && !k.Stats.Backlog && h.ledger.settled(c.id) { // 断开期间的用量都进了账，不用再替它留着
				if _, err := h.s.db.Exec(ctx, `UPDATE gateways SET shares=NULL WHERE id=$1`, c.id); err != nil {
					slog.Warn("更新网关的记录失败", "gateway", c.id, "err", err)
				}
				h.ledger.hurry()
			}
		case *pb.GatewayMessage_Usage:
			ack := &pb.UsageAck{BatchId: k.Usage.BatchId, Retry: c.quotas && !h.told(c)}
			if !ack.Retry {
				rows, err := h.s.saveUsage(ctx, hello.Id, k.Usage)
				if err != nil {
					slog.Error("保存用量失败，网关会重发", "err", err)
					if !c.quotas {
						continue
					}
					ack.Retry = true
				} else if c.quotas {
					ack.Used = h.settle(c, rows)
				}
			}
			c.send(&pb.GatewayUpdate{Kind: &pb.GatewayUpdate_Ack{Ack: ack}})
		case *pb.GatewayMessage_Bye:
			slog.Info("网关正常退出", "gateway", c.id)
			bye = true
			return nil
		case *pb.GatewayMessage_Probe:
			c.mu.Lock()
			ch := c.probes[k.Probe.Id]
			c.mu.Unlock()
			if ch != nil {
				select {
				case ch <- k.Probe:
				default:
				}
			}
		}
	}
}

// depart 处理一条断开的连接。没有告别的网关可能还在服务，限流和额度都要替它留着一份，直到它回来或被移除。
func (h *gatewayHub) depart(c *gatewayConn, bye, leading bool) {
	h.mu.Lock()
	current := h.conns[c.id] == c
	h.mu.Unlock()
	if current && leading && c.quotas { // 不再是主实例时，由下一任重新认
		h.ledger.mu.Lock()
		shares := c.shares()
		h.ledger.mu.Unlock()
		q, args := `UPDATE gateways SET farewell=false, shares=NULL WHERE id=$1`, []any{c.id}
		if bye {
			h.ledger.settled(c.id)
		} else {
			h.ledger.leave(c.id, shares)
			q, args = `UPDATE gateways SET away_since=now(), shares=$2 WHERE id=$1`, []any{c.id, store.JSON(shares)}
		}
		ctx, cancel := context.WithTimeout(context.Background(), store.Timeout)
		if _, err := h.s.db.Exec(ctx, q, args...); err != nil {
			slog.Warn("更新网关的记录失败", "gateway", c.id, "err", err)
		}
		cancel()
	}
	h.mu.Lock()
	if h.conns[c.id] == c {
		delete(h.conns, c.id)
	}
	h.mu.Unlock()
	h.s.wake()
	h.ledger.hurry()
}

func (c *gatewayConn) send(m *pb.GatewayUpdate) {
	select {
	case c.out <- m:
	case <-time.After(5 * time.Second):
		c.stop()
	}
}

// push 在内容变化时把快照推给网关。资源池自己的网关只拿到这个池的部分。
func (h *gatewayHub) push(w *World, full *pb.GatewaySnapshot) error {
	if h.ledger.limit(full) {
		h.retell()
	}
	now := time.Now().UnixMilli()
	h.mu.Lock()
	pools := map[string]bool{"": true}
	for _, c := range h.conns {
		pools[c.pool] = true
	}
	h.mu.Unlock()
	for pool := range pools {
		snap := poolSnapshot(full, w, pool)
		content, err := marshalStable(snap)
		if err != nil {
			return err
		}
		h.mu.Lock()
		if v := h.views[pool]; v != nil && bytes.Equal(content, v.content) {
			h.mu.Unlock()
			continue
		}
		snap = proto.CloneOf(snap)
		snap.Version, snap.BuiltUnixMs = h.version.Add(1), now
		h.views[pool] = &gatewayView{snap, content}
		var conns []*gatewayConn
		for _, c := range h.conns {
			if c.pool == pool {
				conns = append(conns, c)
			}
		}
		h.mu.Unlock()
		for _, c := range conns {
			c.send(&pb.GatewayUpdate{Kind: &pb.GatewayUpdate_Snapshot{Snapshot: snap}})
		}
	}
	h.built.Store(now)
	return nil
}

// probe 请每个网关反向测试一个地址。
func (h *gatewayHub) probe(ctx context.Context, addr string) []api.CheckResult {
	h.mu.Lock()
	conns := make([]*gatewayConn, 0, len(h.conns))
	for _, c := range h.conns {
		conns = append(conns, c)
	}
	h.mu.Unlock()
	const what = "网关 → 本节点"
	if len(conns) == 0 {
		return []api.CheckResult{{Name: what, Target: addr, Message: "没有网关连接到控制面，无法测试", Fix: "请确认网关进程正在运行"}}
	}
	out := make([]api.CheckResult, len(conns))
	var wg sync.WaitGroup
	for i, c := range conns {
		wg.Go(func() {
			id, ch := wire.ReplicaID(), make(chan *pb.ProbeResult, 1)
			c.mu.Lock()
			c.probes[id] = ch
			c.mu.Unlock()
			defer func() {
				c.mu.Lock()
				delete(c.probes, id)
				c.mu.Unlock()
			}()
			c.send(&pb.GatewayUpdate{Kind: &pb.GatewayUpdate_Probe{Probe: &pb.ProbeRequest{Id: id, Address: addr}}})
			r := api.CheckResult{Name: what, Target: c.id + " → " + addr}
			select {
			case p := <-ch:
				r.Ok, r.Message = p.Ok, p.Message
				if p.Ok {
					r.Value, r.Unit = p.LatencyMs, "ms"
				}
			case <-time.After(10 * time.Second):
				r.Message = "网关 10 秒内没有返回结果"
			case <-ctx.Done():
				r.Message = "已取消"
			}
			if !r.Ok {
				r.Fix = "请检查节点的数据面地址是否填对，以及网关到节点的副本端口区间是否被防火墙或安全组拦住"
			}
			out[i] = r
		})
	}
	wg.Wait()
	return out
}

func duration(s string) int64 {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0
	}
	return d.Milliseconds()
}

// gatewayFeatures 填写副本里来自引擎版本和部署的能力：会话上限、适配器、指标名、音色接口。
func gatewayFeatures(x *pb.GwReplica, served string, rev *Revision, r *Replica) error {
	x.Generation, x.MaxSessions = int32(r.Generation), int32(rev.Spec.MaxSessions) //nolint:gosec // 已校验上限
	for _, a := range rev.Spec.Adapters {
		m, err := catalog.AdapterModel(&rev.Engine, served, a.Name)
		if err != nil {
			return err
		}
		if x.AdapterModels == nil {
			x.AdapterModels = map[string]string{}
		}
		x.AdapterModels[a.Name] = m
	}
	if m := rev.Engine.Metrics; m != nil && (m.Map[catalog.MetricWaiting] != "" || m.Map[catalog.MetricRunning] != "") {
		x.Metrics = &pb.GwMetrics{Path: m.Path, Waiting: m.Map[catalog.MetricWaiting], Running: m.Map[catalog.MetricRunning]}
	}
	if v := rev.Engine.Voices; v != nil {
		x.VoiceApi = &pb.GwVoiceApi{Path: v.Path, List: v.List, NameField: v.Form[catalog.VoiceName], AudioField: v.Form[catalog.VoiceAudio], ConsentField: v.Form[catalog.VoiceConsent], TextField: v.Form[catalog.VoiceText]}
	}
	return nil
}

// buildSnapshot 从集群状态生成网关快照。
func (s *Server) buildSnapshot(ctx context.Context, w *World) (*pb.GatewaySnapshot, error) {
	set := s.globalSettings()
	all, away := s.gateways.fleet()
	snap := &pb.GatewaySnapshot{GatewayCount: int32(max(all, 1)), GatewaysAway: int32(away), TimeZone: wire.Zone(set.TimeZone).String(), Currency: wire.Currency(set.Currency), MetricsToken: s.metricsToken, TokenKey: s.gateways.tokenKey(), EndUserKey: s.endUserKey(), MediaDomains: set.MediaDomains, //nolint:gosec // 数量很小
		SlowFirstTokenMs: int64(set.SlowFirstTokenSeconds * 1000), SlowRequestMs: int64(set.SlowRequestSeconds * 1000), AccessLog: set.AccessLog}
	svcs, err := store.Many[service](ctx, s.db, `SELECT * FROM services ORDER BY name`)
	if err != nil {
		return nil, err
	}
	for _, v := range svcs {
		g := &pb.GwService{Name: v.Name, Project: v.Project, StreamIdleMs: duration(v.Spec.StreamIdleTimeout), RequestTimeoutMs: duration(v.Spec.RequestTimeout), CreatedUnix: v.CreatedAt.Unix(), Routing: v.Spec.Routing, Price: pricePB(v.Spec.Price), QueueTimeoutMs: duration(v.Spec.QueueTimeout)}
		if n := v.Spec.MaxQueue; n != nil {
			g.MaxQueue = new(int32)
			*g.MaxQueue = int32(*n) //nolint:gosec // 已校验上限
		}
		for _, t := range v.Spec.Targets {
			g.Targets = append(g.Targets, targetPB(t))
		}
		for _, t := range targetsOf(&api.ServiceSpec{Fallback: v.Spec.Fallback}) {
			g.Fallback = append(g.Fallback, targetPB(t))
		}
		snap.Services = append(snap.Services, g)
	}
	byDep := w.byDeployment()
	for _, d := range w.Deployments {
		g := &pb.GwDeployment{Name: d.Name, MaxInflight: int32(d.MaxInflight)} //nolint:gosec // 已校验上限
		for _, r := range byDep[d.Name] {
			if r.gone || r.Standby || (r.State != api.ReplicaRunning && r.State != api.ReplicaDraining) {
				continue
			}
			rev := d.Revisions[r.Revision]
			if rev == nil {
				continue
			}
			x := &pb.GwReplica{Id: r.ID, Index: int32(r.Index), State: "ready", Paths: catalog.Paths(&rev.Engine)} //nolint:gosec // 编号很小
			if r.State == api.ReplicaDraining {
				x.State = "draining"
			} else if s.bench.held(r.ID) {
				x.State = "benchmark"
			}
			if r.State == api.ReplicaDraining && r.DrainDeadline != nil {
				x.DrainDeadlineUnixMs = r.DrainDeadline.UnixMilli()
			}
			if err := gatewayFeatures(x, d.Name, rev, r); err != nil {
				return nil, err
			}
			for _, m := range r.Members {
				if m.Address == "" || m.Port == 0 || !catalog.Serves(&rev.Engine, rev.Spec.Resources, len(r.Members), m.Rank) {
					continue
				}
				key := ""
				if len(m.EngineKey) > 0 {
					if key, err = s.box.Open("engine/"+memberKey(r.ID, int32(m.Rank)), m.EngineKey); err != nil { //nolint:gosec // 编号很小
						return nil, err
					}
				}
				x.Endpoints, x.EngineKeys = append(x.Endpoints, joinHostPort(m.Address, m.Port)), append(x.EngineKeys, key)
			}
			if len(x.Endpoints) > 0 {
				x.EngineKey = x.EngineKeys[0]
				g.Replicas = append(g.Replicas, x)
			}
		}
		snap.Deployments = append(snap.Deployments, g)
	}
	if snap.Servers, err = s.servers(ctx); err != nil {
		return nil, err
	}
	if snap.Voices, err = s.snapshotVoices(ctx, svcs); err != nil {
		return nil, err
	}
	if snap.Externals, err = s.snapshotExternals(ctx, svcs); err != nil {
		return nil, err
	}
	snap.Tracing = s.tracing(ctx, &set.Tracing)
	if len(snap.Externals) > 0 || snap.Tracing != nil {
		snap.Egress = s.egress(ctx)
	}
	keys, err := store.Many[apiKey](ctx, s.db, fmt.Sprintf(`SELECT k.*, `+pausedWhen+` AS paused FROM api_keys k LEFT JOIN users u ON u.name=k.person WHERE NOT k.revoked ORDER BY k.id`, s.idle()))
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		g := &pb.GwKey{Id: k.ID, Hash: k.Hash, Services: k.Services, MaxInflight: int32(k.MaxInflight), Rpm: k.RPM, Tpm: k.TPM, Ipm: k.IPM, MaxSessions: int32(k.MaxSessions), Quota: quotaPB(k.Quota), Person: k.Person, EndUsers: endUsersPB[k.EndUsers], Priority: priorityPB[k.Priority], Name: k.Name} //nolint:gosec // 已校验上限
		if k.ExpiresAt != nil {
			g.ExpiresUnix = k.ExpiresAt.Unix()
		}
		if g.Paused = k.pausedText(s.idle()); g.Paused != "" {
			g.ExpiresUnix = 1 // 还没升级的网关不认得 paused，让它当成过期的
		}
		snap.Keys = append(snap.Keys, g)
	}
	people, err := store.Many[memberQuota](ctx, s.db, `SELECT project, user_name, quota FROM member_settings WHERE quota IS NOT NULL ORDER BY project, user_name`)
	if err != nil {
		return nil, err
	}
	scopeKeys(w, snap, svcs, keys, people)
	snap.Keys = append(snap.Keys, s.bench.keys()...)
	return snap, nil
}

// buildManifests 为每台在线节点生成清单。
func (s *Server) buildManifests(ctx context.Context, w *World, models *modelPlan) error {
	var sources []string
	if err := s.db.QueryRow(ctx, `SELECT coalesce(array_agg(DISTINCT a ORDER BY a), '{}') FROM gateways, unnest(addresses) a WHERE last_seen > now()-interval '7 days'`).Scan(&sources); err != nil {
		return err
	}
	for _, a := range w.Settings.GatewaySources {
		if !slices.Contains(sources, a) {
			sources = append(sources, a)
		}
	}
	slices.Sort(sources)
	servers, err := s.servers(ctx)
	if err != nil {
		return err
	}
	rows, err := s.db.Query(ctx, `SELECT r.image FROM revisions r JOIN deployments d ON d.name=r.deployment WHERE NOT d.deleting GROUP BY r.image ORDER BY r.image`)
	if err != nil {
		return err
	}
	var keep []string
	for rows.Next() {
		var i string
		if err := rows.Scan(&i); err != nil {
			return err
		}
		keep = append(keep, i)
	}
	if rows.Err() != nil {
		return rows.Err()
	}
	perNode := map[string][]*Replica{}
	for _, r := range w.Replicas {
		if r.gone {
			continue
		}
		switch r.State {
		case api.ReplicaStarting, api.ReplicaRunning, api.ReplicaStalled, api.ReplicaDraining, api.ReplicaLost:
			for _, m := range r.Members {
				perNode[m.Node] = append(perNode[m.Node], r)
			}
		}
	}
	secrets := map[string]*pb.SecretValue{}
	released, rules := s.catalog.Load().diagnosis()
	var errs []error
	for _, node := range s.nodes.online() {
		n := w.Nodes[node]
		if n == nil {
			continue
		}
		env, _ := s.effective(n, nil)
		m := &pb.Manifest{Epoch: s.epoch.Load(), SettingsJson: store.JSON(env), Maintenance: n.Maintenance, Servers: servers, AllowedSources: sources, KeepImages: keep, Secrets: map[string]*pb.SecretValue{}, MetricsToken: s.metricsToken, DataAddress: n.DataOverride, DiagnosisReleased: released, Diagnosis: rules}
		refs := secretRefs(env)
		var tokens []string
		m.FastMetrics, tokens = s.bench.onNode(node)
		refs = append(refs, tokens...)
		for _, r := range perNode[node] {
			d := w.deployment(r.Deployment)
			if d == nil || d.Revisions[r.Revision] == nil {
				continue
			}
			rev := d.Revisions[r.Revision]
			denv, _ := s.effective(n, &rev.Spec)
			for _, x := range r.Members {
				if x.Node != node {
					continue
				}
				var master string
				var peers []string
				if len(r.Members) > 1 {
					for _, o := range r.Members {
						if on := w.Nodes[o.Node]; on != nil {
							if o.Rank == 0 {
								master = on.address()
							}
							if o != x {
								peers = append(peers, on.address())
							}
						}
					}
				}
				m.Members = append(m.Members, &pb.DesiredMember{
					Deployment: r.Deployment, Revision: int32(r.Revision), ReplicaId: r.ID, ReplicaIndex: int32(r.Index), Rank: int32(x.Rank), Size: int32(len(r.Members)), //nolint:gosec // 都是很小的编号
					Generation: int32(r.Generation), Devices: x.Devices, SpecJson: store.JSON(rev.Spec), EngineJson: store.JSON(rev.Engine), //nolint:gosec // 同上
					Image: rev.Image, SettingsJson: store.JSON(denv), Start: mayStart(r, x), MasterAddress: master, DistPort: int32(r.DistPort), Peers: peers, Project: d.Project}) //nolint:gosec // 端口号
			}
			refs = append(append(refs, specSecrets(&rev.Spec)...), secretRefs(denv)...)
		}
		models.fill(node, m)
		for _, t := range m.Models {
			var ref api.ModelRef
			if json.Unmarshal(t.ModelJson, &ref) == nil && ref.TokenSecret != "" {
				refs = append(refs, ref.TokenSecret)
			}
			var tenv api.EnvSettings
			if json.Unmarshal(t.SettingsJson, &tenv) == nil {
				refs = append(refs, secretRefs(tenv)...)
			}
		}
		for _, d := range n.Devices {
			if d.Broken() {
				m.FaultyDevices = append(m.FaultyDevices, d.UUID)
			}
		}
		for _, name := range refs {
			if _, ok := secrets[name]; !ok {
				x, v, err := s.openSecret(ctx, s.db, name)
				if err != nil {
					// 引用的凭据没了也要继续下发清单；节点会在启动该副本时报出缺哪个凭据。
					slog.Error("读取凭据失败", "secret", name, "err", err)
					secrets[name] = nil
				} else {
					secrets[name] = &pb.SecretValue{Type: string(x.Type), Value: v, Registry: x.Registry, Username: x.Username}
				}
			}
			if secrets[name] != nil {
				m.Secrets[name] = secrets[name]
			}
		}
		if err := s.nodes.pushManifest(ctx, node, m); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

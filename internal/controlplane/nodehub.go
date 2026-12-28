// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/version"
	"github.com/yaibest/yaihub/internal/wire"
)

// nodeHub 管理节点代理的连接。
type nodeHub struct {
	pb.UnimplementedNodeServiceServer
	s *Server

	mu    sync.Mutex
	conns map[string]*nodeConn
	seen  map[string]time.Time
	dirty map[string]bool      // 需要把 last_seen 写库的节点
	fresh map[string]time.Time // 会上报平台外占用的节点是什么时候连上的
}

// nodeConn 是一台节点的双向流。
type nodeConn struct {
	name string
	hub  *nodeHub
	out  chan *pb.ControlMessage
	done chan struct{}
	stop context.CancelFunc

	mu      sync.Mutex
	pending map[string]chan *pb.CommandResult
	logs    map[string]chan *pb.LogChunk
	// lastManifest 是上次发出的清单内容（不含版本号）；sent 记录最近各版本包含哪些成员，用来判断“没有上报”是不是已经停掉。
	lastManifest []byte
	sent         map[int64]map[string]bool
	lastStatus   map[string]string
}

func newNodeHub(s *Server) *nodeHub {
	return &nodeHub{s: s, conns: map[string]*nodeConn{}, seen: map[string]time.Time{}, dirty: map[string]bool{}, fresh: map[string]time.Time{}}
}

// measureGrace：节点连上后最多等这么久的平台外占用。读不到指标的节点不能一直不可用。
const measureGrace = 30 * time.Second

// measuring 判断节点是不是刚连上、还在等第一次上报平台外占用。
func (h *nodeHub) measuring(node string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.fresh[node]
	return ok && time.Since(t) < measureGrace
}

func (h *nodeHub) touch(node string) {
	h.mu.Lock()
	h.seen[node], h.dirty[node] = time.Now(), true
	h.mu.Unlock()
}

// lastSeen 返回内存和数据库里较新的心跳时间。
func (h *nodeHub) lastSeen(node string, db *time.Time) *time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.seen[node]; ok && (db == nil || t.After(*db)) {
		return &t
	}
	return db
}

// nextExpiry 返回离最近一个节点的心跳到期还有多久。since 是上一轮调和开始的时间：在它之前到期的已经处理过，不算；
// 之后才到期的可能没赶上那一轮，要马上再跑。
func (h *nodeHub) nextExpiry(after time.Duration, since time.Time) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	next := time.Hour
	for _, t := range h.seen {
		if at := t.Add(after); at.After(since) {
			next = min(next, max(0, time.Until(at))+10*time.Millisecond)
		}
	}
	return next
}

// flush 把心跳时间成批写库。
func (h *nodeHub) flush(ctx context.Context) error {
	h.mu.Lock()
	var names []string
	var at []time.Time
	for n := range h.dirty {
		names, at = append(names, n), append(at, h.seen[n])
	}
	clear(h.dirty)
	h.mu.Unlock()
	if len(names) == 0 {
		return nil
	}
	_, err := h.s.db.Exec(ctx, `UPDATE nodes n SET last_seen=x.at FROM unnest($1::text[], $2::timestamptz[]) AS x(name, at) WHERE n.name=x.name`, names, at)
	return err
}

func (h *nodeHub) conn(node string) *nodeConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conns[node]
}

func (h *nodeHub) online() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for n := range h.conns {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// closeAll 在退下主实例时断开全部节点。
func (h *nodeHub) closeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.conns {
		c.stop()
	}
	clear(h.seen)
	clear(h.dirty)
}

// disconnect 断开节点，例如节点被移除。
func (h *nodeHub) disconnect(node string) {
	if c := h.conn(node); c != nil {
		c.stop()
	}
	h.mu.Lock()
	delete(h.seen, node)
	delete(h.dirty, node)
	delete(h.fresh, node)
	h.mu.Unlock()
}

// Join 用一次性令牌换取节点证书。
func (h *nodeHub) Join(ctx context.Context, in *pb.JoinRequest) (*pb.JoinResponse, error) {
	if h.s.term() == nil {
		return nil, errNotLeader
	}
	if !objectRe.MatchString(in.NodeName) {
		return nil, status.Error(codes.InvalidArgument, "节点"+objectRule+"；可以用 --name 指定")
	}
	ports := api.EnvSettings{ReplicaPorts: in.ReplicaPorts, DistPorts: in.DistPorts}
	if err := checkEnv(ctx, h.s.db, ports); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	cert, serial, err := h.s.ca.SignNode(in.CsrPem, in.NodeName)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	err = h.s.locked(ctx, func(tx pgx.Tx) error {
		var expires time.Time
		var used *time.Time
		err := tx.QueryRow(ctx, `SELECT expires_at, used_at FROM node_tokens WHERE token_hash=$1 FOR UPDATE`, wire.HashKey(in.Token)).Scan(&expires, &used)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return status.Error(codes.Unauthenticated, "加入令牌不正确；请在控制台重新生成加入命令")
		case err != nil:
			return err
		case used != nil:
			return status.Error(codes.Unauthenticated, "加入令牌已经用过；每个令牌只能加入一台节点，请重新生成加入命令")
		case time.Now().After(expires):
			return status.Error(codes.Unauthenticated, "加入令牌已过期；请重新生成加入命令")
		}
		n, err := store.One[Node](ctx, tx, `SELECT * FROM nodes WHERE name=$1`, in.NodeName)
		if err == nil && n.State != api.NodeLost {
			return status.Errorf(codes.AlreadyExists, "已有名为 %s 的在线节点；请用 --name 换一个名字，或先在控制台移除它", in.NodeName)
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE node_tokens SET used_at=now(), used_by=$2 WHERE token_hash=$1`, wire.HashKey(in.Token), in.NodeName); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO nodes (name, cert_serial, agent_version, settings) VALUES ($1,$2,$3,$4)
			ON CONFLICT (name) DO UPDATE SET cert_serial=excluded.cert_serial, cert_serial_prev='', agent_version=excluded.agent_version, settings=nodes.settings || excluded.settings, version=nodes.version+1`, in.NodeName, serial, in.AgentVersion, ports)
		return err
	})
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		slog.Error("节点加入失败", "node", in.NodeName, "err", err)
		return nil, status.Error(codes.Internal, "控制面内部错误，请稍后重试")
	}
	h.s.emit(ctx, api.LevelInfo, nodeObj(in.NodeName), "NodeJoined", "节点已加入")
	return &pb.JoinResponse{CertPem: cert, CaPem: h.s.ca.PEM}, nil
}

// identify 从双向 TLS 证书得到节点名，并确认证书没有被作废。
func (h *nodeHub) identify(ctx context.Context) (string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return "", status.Error(codes.Unauthenticated, "没有客户端证书")
	}
	t, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(t.State.VerifiedChains) == 0 {
		return "", status.Error(codes.Unauthenticated, "没有有效的节点证书")
	}
	c := t.State.VerifiedChains[0][0]
	if !slices.Contains(c.Subject.OrganizationalUnit, "node") {
		return "", status.Error(codes.Unauthenticated, "这张证书不是节点证书")
	}
	name, serial := c.Subject.CommonName, c.SerialNumber.Text(16)
	var ok2 bool
	if err := h.s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM nodes WHERE name=$1 AND $2 IN (cert_serial, cert_serial_prev))`, name, serial).Scan(&ok2); err != nil {
		return "", status.Error(codes.Unavailable, "数据库不可用")
	}
	if !ok2 {
		return "", status.Error(codes.PermissionDenied, "节点已被移除，或已用新的令牌重新加入；这张证书不再有效")
	}
	return name, nil
}

// Renew 续期节点证书。旧证书在新证书第一次使用之前仍然有效，避免节点没存下新证书就失联。
func (h *nodeHub) Renew(ctx context.Context, in *pb.RenewRequest) (*pb.JoinResponse, error) {
	if h.s.term() == nil {
		return nil, errNotLeader
	}
	name, err := h.identify(ctx)
	if err != nil {
		return nil, err
	}
	cert, serial, err := h.s.ca.SignNode(in.CsrPem, name)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if _, err := h.s.db.Exec(ctx, `UPDATE nodes SET cert_serial_prev=cert_serial, cert_serial=$2 WHERE name=$1`, name, serial); err != nil {
		return nil, status.Error(codes.Internal, "保存证书失败")
	}
	return &pb.JoinResponse{CertPem: cert, CaPem: h.s.ca.PEM}, nil
}

// received 是从流里读到的一条消息。
type received[M any] struct {
	m   M
	err error
}

// receive 另起一个协程读流。Recv 只在对方断开或处理函数返回时才结束，取消 ctx 叫不醒它；
// 处理函数要能主动断开连接，就不能自己等在 Recv 上。
func receive[M any](ctx context.Context, recv func() (M, error)) <-chan received[M] {
	in := make(chan received[M])
	go func() {
		for {
			m, err := recv()
			select {
			case in <- received[M]{m, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return in
}

// Connect 处理节点代理的双向流。
func (h *nodeHub) Connect(stream grpc.BidiStreamingServer[pb.NodeMessage, pb.ControlMessage]) error {
	term := h.s.term()
	if term == nil {
		return errNotLeader
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	defer context.AfterFunc(term.ctx, cancel)() // 退下主实例时断开，让节点去连新的
	name, err := h.identify(ctx)
	if err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	hello := first.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "第一条消息应为 Hello")
	}
	if hello.Protocol < wire.MinProtocol || hello.Protocol > wire.Protocol {
		return status.Errorf(codes.FailedPrecondition, "节点代理 %s 的协议版本是 %d，控制面 %s 支持 %d–%d；请让两边的版本一致", hello.AgentVersion, hello.Protocol, version.Version, wire.MinProtocol, wire.Protocol)
	}
	c := &nodeConn{name: name, hub: h, out: make(chan *pb.ControlMessage, 64), done: make(chan struct{}), stop: cancel,
		pending: map[string]chan *pb.CommandResult{}, logs: map[string]chan *pb.LogChunk{}, sent: map[int64]map[string]bool{}, lastStatus: map[string]string{}}
	h.mu.Lock()
	old := h.conns[name]
	h.conns[name] = c
	if hello.ReportsOtherMemory {
		h.fresh[name] = time.Now()
	} else {
		delete(h.fresh, name)
	}
	h.mu.Unlock()
	if old != nil {
		old.stop() // 同一节点的新连接取代旧连接
	}
	defer func() {
		h.mu.Lock()
		if h.conns[name] == c {
			delete(h.conns, name)
		}
		h.mu.Unlock()
		close(c.done)
	}()
	h.touch(name)
	if _, err := h.s.db.Exec(ctx, `UPDATE nodes SET agent_version=$2, data_address=CASE WHEN $3='' THEN data_address ELSE $3 END WHERE name=$1`, name, hello.AgentVersion, hello.DataAddress); err != nil {
		return status.Error(codes.Unavailable, "数据库不可用")
	}
	slog.Info("节点已连接", "node", name, "agent", hello.AgentVersion)
	h.s.wake()
	sendErr := make(chan error, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				sendErr <- ctx.Err()
				return
			case m := <-c.out:
				m.FencingToken, m.Epoch = term.fencing, h.s.epoch.Load()
				if err := stream.Send(m); err != nil {
					cancel()
					sendErr <- err
					return
				}
			}
		}
	}()
	in := receive(ctx, stream.Recv)
	for {
		select {
		case <-ctx.Done():
			return status.Error(codes.Canceled, "连接已被取代或节点已移除")
		case <-time.After(30 * time.Second):
			return status.Error(codes.DeadlineExceeded, "30 秒没有收到心跳")
		case x := <-in:
			if x.err != nil {
				slog.Info("节点连接断开", "node", name, "err", x.err)
				return nil
			}
			h.touch(name)
			if err := c.handle(ctx, x.m); err != nil {
				slog.Error("处理节点上报失败", "node", name, "err", err)
			}
		}
	}
}

// send 把消息放进发送队列；队列满说明连接已经堵死，断开让节点重连。
func (c *nodeConn) send(m *pb.ControlMessage) bool {
	select {
	case c.out <- m:
		return true
	case <-c.done:
		return false
	case <-time.After(5 * time.Second):
		c.stop()
		return false
	}
}

func (c *nodeConn) handle(ctx context.Context, m *pb.NodeMessage) error {
	ctx, cancel := context.WithTimeout(ctx, store.Timeout)
	defer cancel()
	switch k := m.Kind.(type) {
	case *pb.NodeMessage_Heartbeat:
		return nil
	case *pb.NodeMessage_Inventory:
		return c.inventory(ctx, k.Inventory)
	case *pb.NodeMessage_Status:
		return c.status(ctx, k.Status)
	case *pb.NodeMessage_Caches:
		return c.caches(ctx, k.Caches)
	case *pb.NodeMessage_Event:
		e := k.Event
		obj := e.Object
		if obj == "" {
			obj = nodeObj(c.name)
		}
		lvl := api.Level(e.Level)
		if !lvl.Valid() {
			lvl = api.LevelInfo
		}
		c.hub.s.emitAt(ctx, time.UnixMilli(e.UnixMs), lvl, obj, e.Reason, e.Message, nodeObj(c.name))
		return nil
	case *pb.NodeMessage_Metrics:
		c.hub.s.metrics.ingest(c.name, k.Metrics)
		return nil
	case *pb.NodeMessage_Log:
		c.mu.Lock()
		ch := c.logs[k.Log.StreamId]
		c.mu.Unlock()
		if ch == nil {
			c.send(&pb.ControlMessage{Kind: &pb.ControlMessage_Log{Log: &pb.LogRequest{StreamId: k.Log.StreamId, Cancel: true}}})
			return nil
		}
		select {
		case ch <- k.Log:
		case <-time.After(2 * time.Second): // 浏览器跟不上时丢掉，不能拖住心跳
		}
		return nil
	case *pb.NodeMessage_Result:
		c.mu.Lock()
		ch := c.pending[k.Result.Id]
		c.mu.Unlock()
		if ch != nil {
			select {
			case ch <- k.Result:
			default:
			}
		}
		return nil
	}
	return nil // 新版本节点代理的未知消息，忽略
}

func (c *nodeConn) inventory(ctx context.Context, in *pb.InventoryReport) error {
	var inv api.Inventory
	var devs []api.Device
	images := []api.ImageEntry{}
	if err := errors.Join(json.Unmarshal(in.InventoryJson, &inv), json.Unmarshal(in.DevicesJson, &devs)); err != nil {
		return fmt.Errorf("盘点数据格式不对：%w", err)
	}
	if len(in.ImagesJson) > 0 {
		if err := json.Unmarshal(in.ImagesJson, &images); err != nil {
			return err
		}
	}
	s := c.hub.s
	type change struct {
		level  api.Level
		reason string
		msg    string
	}
	var events []change
	wake := false
	err := s.locked(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE nodes SET inventory=$2, images=$3, data_address=CASE WHEN $4='' THEN data_address ELSE $4 END WHERE name=$1`, c.name, inv, store.JSON(images), in.DataAddress); err != nil {
			return err
		}
		old, err := store.Many[Device](ctx, tx, `SELECT * FROM devices WHERE node=$1`, c.name)
		if err != nil {
			return err
		}
		have := map[string]*Device{}
		for i := range old {
			have[old[i].UUID] = &old[i]
		}
		for _, d := range devs {
			o := have[d.Uuid]
			delete(have, d.Uuid)
			if !d.Health.Valid() {
				d.Health = api.DeviceDegraded
			}
			title := fmt.Sprintf("加速卡 %d（%s）", d.Index, d.Model)
			// 故障之后打上标记，不再分配，直到管理员手动恢复。
			fault := d.Health == api.DeviceFaulty || d.Missing
			switch {
			case o == nil:
				wake = true
			case fault && !o.Broken():
				events = append(events, change{api.LevelCritical, "DeviceFaulty", title + "故障：" + faultReason(d) + "。已停止分配，处理后请手动恢复"})
			case !fault && d.Health != o.Health && d.Health == api.DeviceDegraded:
				events = append(events, change{api.LevelWarn, "DeviceDegraded", title + "降级：" + d.HealthReason + "。不再往这张卡上放新副本"})
			case !fault && d.Health != o.Health && d.Health == api.DeviceHealthy && !o.ManualFault:
				events = append(events, change{api.LevelGood, "DeviceRecovered", title + "已恢复正常"})
			}
			if o != nil && (o.Health != d.Health || o.Missing != d.Missing) {
				wake = true
			}
			reason := d.HealthReason
			if fault {
				reason = faultReason(d)
			}
			// 节点代理报告恢复正常后，故障标记和当时的原因都保留。
			if _, err := tx.Exec(ctx, `INSERT INTO devices (node, uuid, idx, info, health, health_reason, manual_fault, missing) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
				ON CONFLICT (node, uuid) DO UPDATE SET idx=excluded.idx, info=excluded.info, health=excluded.health, missing=excluded.missing,
				health_reason=CASE WHEN devices.manual_fault AND NOT excluded.manual_fault THEN devices.health_reason ELSE excluded.health_reason END,
				manual_fault=devices.manual_fault OR excluded.manual_fault`,
				c.name, d.Uuid, d.Index, d, d.Health, reason, fault, d.Missing); err != nil {
				return err
			}
		}
		for u, d := range have {
			if d.Missing {
				continue
			}
			wake = true
			events = append(events, change{api.LevelCritical, "DeviceFaulty", fmt.Sprintf("加速卡 %d（%s）故障：已检测不到。已停止分配，处理后请手动恢复", d.Index, d.Info.Model)})
			if _, err := tx.Exec(ctx, `UPDATE devices SET missing=true, manual_fault=true, health_reason='已检测不到' WHERE node=$1 AND uuid=$2`, c.name, u); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, e := range events {
		s.emit(ctx, e.level, nodeObj(c.name), e.reason, e.msg)
	}
	if wake {
		s.wake()
	}
	return nil
}

func faultReason(d api.Device) string {
	switch {
	case d.HealthReason != "":
		return d.HealthReason
	case d.Missing:
		return "已检测不到"
	}
	return "设备插件报告故障"
}

func memberKey(id string, rank int32) string { return fmt.Sprintf("%s/%d", id, rank) }

// status 保存成员状态。只写有变化的成员。
func (c *nodeConn) status(ctx context.Context, in *pb.StatusReport) error {
	s := c.hub.s
	b := &pgx.Batch{}
	reported := map[string]bool{}
	next := map[string]string{}
	c.mu.Lock()
	last := c.lastStatus
	inManifest := c.sent[in.AppliedVersion]
	c.mu.Unlock()
	wake := false
	for _, m := range in.Members {
		k := memberKey(m.ReplicaId, m.Rank)
		reported[k] = true
		sum := m.String()
		next[k] = sum
		if last[k] == sum {
			continue
		}
		wake = true
		var key []byte
		if m.EngineKey != "" {
			key = s.box.Seal("engine/"+k, m.EngineKey)
		}
		diag := []byte(nil)
		if len(m.DiagnosisJson) > 0 && json.Valid(m.DiagnosisJson) {
			diag = m.DiagnosisJson
		}
		b.Queue(`UPDATE members SET node_state=$3, phase=$4, progress=$5, message=$6, attempt=$7, port=$8, dist_port=$9, address=$10, engine_key=$11, container_id=$12, command=$13, diagnosis=$14, generation=$15, no_retry=$17 WHERE replica_id=$1 AND rank=$2 AND node=$16`,
			m.ReplicaId, m.Rank, m.State, m.Phase, m.Progress, m.Message, m.Attempt, m.Port, m.DistPort, m.Address, key, m.ContainerId, m.Command, diag, m.Generation, c.name, m.NoRetry)
		if m.State == wire.MemberRunning && m.ColdStartSeconds > 0 {
			b.Queue(`UPDATE deployments d SET cold_start=$2 FROM replicas r WHERE r.id=$1 AND d.name=r.deployment AND d.cold_start<>$2`, m.ReplicaId, m.ColdStartSeconds)
		}
	}
	// 节点已经应用了不含某个成员的清单，并且不再上报它：容器确认已经没了。
	if inManifest != nil {
		rows, err := s.db.Query(ctx, `SELECT replica_id, rank FROM members WHERE node=$1 AND node_state<>'gone'`, c.name)
		if err != nil {
			return err
		}
		var id string
		var rank int32
		if _, err := pgx.ForEachRow(rows, []any{&id, &rank}, func() error {
			if k := memberKey(id, rank); !reported[k] && !inManifest[k] {
				wake = true
				b.Queue(`UPDATE members SET node_state='gone' WHERE replica_id=$1 AND rank=$2`, id, rank)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if b.Len() > 0 {
		if err := s.db.SendBatch(ctx, b).Close(); err != nil {
			return err
		}
	}
	c.mu.Lock()
	c.lastStatus = next
	c.mu.Unlock()
	if wake {
		s.wake()
	}
	return nil
}

func (c *nodeConn) caches(ctx context.Context, in *pb.CacheReport) error {
	var es []api.CacheEntry
	if err := json.Unmarshal(in.CachesJson, &es); err != nil {
		return err
	}
	b := &pgx.Batch{}
	ids := []string{}
	for _, e := range es {
		ids = append(ids, e.ModelId)
		b.Queue(`INSERT INTO cache_entries (node, model_id, state, size_bytes, done_bytes, speed, message, last_used_at, verified_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			ON CONFLICT (node, model_id) DO UPDATE SET state=excluded.state, size_bytes=excluded.size_bytes, done_bytes=excluded.done_bytes, speed=excluded.speed, message=excluded.message, last_used_at=excluded.last_used_at, verified_at=excluded.verified_at`,
			c.name, e.ModelId, e.State, e.SizeBytes, e.DoneBytes, e.BytesPerSecond, e.Message, timePtr(e.LastUsedAt), timePtr(e.VerifiedAt))
	}
	b.Queue(`DELETE FROM cache_entries WHERE node=$1 AND NOT model_id=ANY($2)`, c.name, ids)
	for _, m := range in.Manifests {
		var fs []api.ModelFile
		if json.Unmarshal(m.FilesJson, &fs) != nil {
			continue
		}
		var size int64
		for _, f := range fs {
			size += f.Size
		}
		b.Queue(`INSERT INTO models (id, source, name, revision, ref, size_bytes, files, mirror) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (id) DO UPDATE SET size_bytes=excluded.size_bytes, files=excluded.files, mirror=excluded.mirror`,
			m.ModelId, m.Source, m.Name, m.Revision, api.ModelRef{Source: api.ModelSource(m.Source), Id: m.Name, Revision: m.Revision}, size, store.JSON(fs), m.Mirror)
	}
	c.hub.s.wake()
	return c.hub.s.db.SendBatch(ctx, b).Close()
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// pushManifest 在内容有变化时下发清单。版本号落库，重启后继续递增。
func (h *nodeHub) pushManifest(ctx context.Context, node string, m *pb.Manifest) error {
	c := h.conn(node)
	if c == nil {
		return nil
	}
	m.Version = 0
	content, err := marshalStable(m)
	if err != nil {
		return err
	}
	c.mu.Lock()
	same := bytes.Equal(content, c.lastManifest)
	c.mu.Unlock()
	if same {
		return nil
	}
	if err := h.s.db.QueryRow(ctx, `UPDATE nodes SET manifest_version=manifest_version+1 WHERE name=$1 RETURNING manifest_version`, node).Scan(&m.Version); err != nil {
		return err
	}
	members := map[string]bool{}
	for _, x := range m.Members {
		members[memberKey(x.ReplicaId, x.Rank)] = true
	}
	c.mu.Lock()
	c.lastManifest = content
	c.sent[m.Version] = members
	for v := range c.sent {
		if v < m.Version-50 {
			delete(c.sent, v)
		}
	}
	c.mu.Unlock()
	c.send(&pb.ControlMessage{Kind: &pb.ControlMessage_Manifest{Manifest: m}})
	return nil
}

var errOffline = errors.New("节点现在没有连接到控制面")

// call 在节点上执行一条指令并等待最终结果；progress 收到中间结果。
func (h *nodeHub) call(ctx context.Context, node, typ string, args any, timeout time.Duration, progress func(*pb.CommandResult)) (*pb.CommandResult, error) {
	c := h.conn(node)
	if c == nil {
		return nil, errOffline
	}
	id, ch := wire.ReplicaID(), make(chan *pb.CommandResult, 64)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if !c.send(&pb.ControlMessage{Kind: &pb.ControlMessage_Command{Command: &pb.Command{Id: id, Type: typ, ArgsJson: store.JSON(args), TimeoutSeconds: int32(timeout / time.Second)}}}) { //nolint:gosec // 超时最多几小时
		return nil, errOffline
	}
	t := time.NewTimer(timeout + 5*time.Second)
	defer t.Stop()
	for {
		select {
		case r := <-ch:
			if r.Partial {
				if progress != nil {
					progress(r)
				}
				continue
			}
			if !r.Ok {
				return r, errors.New(r.Message)
			}
			return r, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.done:
			return nil, errors.New("执行过程中节点断开了连接")
		case <-t.C:
			return nil, fmt.Errorf("节点在 %s 内没有返回结果", human(timeout))
		}
	}
}

// resolveImage 请任意一台在线节点查询镜像摘要。
func (h *nodeHub) resolveImage(ctx context.Context, image string) (string, error) {
	on := h.online()
	if len(on) == 0 {
		return "", errOffline
	}
	r, err := h.call(ctx, on[0], wire.CmdResolveImage, wire.ImageArgs{Image: image}, 20*time.Second, nil)
	if err != nil {
		return "", err
	}
	var out wire.ImageResult
	if err := json.Unmarshal(r.DataJson, &out); err != nil {
		return "", err
	}
	_, d, ok := strings.Cut(out.Image, "@")
	if !ok {
		return "", errors.New("节点没有返回摘要")
	}
	return d, nil
}

// readModelMeta 从节点读取本地模型或已导入模型的 config.json。
func (h *nodeHub) readModelMeta(ctx context.Context, ref api.ModelRef, node string) ([]byte, error) {
	nodes := h.online()
	if node != "" {
		nodes = []string{node}
	}
	p := ref.Id
	if ref.Source == api.SourceImported {
		rows, err := h.s.db.Query(ctx, `SELECT node FROM cache_entries WHERE model_id=$1 AND state='complete' ORDER BY node`, wire.ModelID(ref))
		if err != nil {
			return nil, err
		}
		if nodes, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return nil, err
		}
		p = "cache:" + wire.ModelID(ref)
	}
	err := errOffline
	for _, n := range nodes[:min(len(nodes), 5)] {
		var r *pb.CommandResult
		if r, err = h.call(ctx, n, wire.CmdReadModelMeta, wire.PathArgs{Path: p}, 10*time.Second, nil); err == nil {
			return r.DataJson, nil
		}
	}
	return nil, fmt.Errorf("没有节点能读到 %s 的 config.json：%w", ref.Id, err)
}

// openLog 请求节点上某个成员的日志。
func (h *nodeHub) openLog(node string, req *pb.LogRequest) (<-chan *pb.LogChunk, func(), error) {
	c := h.conn(node)
	if c == nil {
		return nil, nil, errOffline
	}
	req.StreamId = wire.ReplicaID()
	ch := make(chan *pb.LogChunk, 256)
	c.mu.Lock()
	c.logs[req.StreamId] = ch
	c.mu.Unlock()
	if !c.send(&pb.ControlMessage{Kind: &pb.ControlMessage_Log{Log: req}}) {
		return nil, nil, errOffline
	}
	return ch, func() {
		c.mu.Lock()
		delete(c.logs, req.StreamId)
		c.mu.Unlock()
		c.send(&pb.ControlMessage{Kind: &pb.ControlMessage_Log{Log: &pb.LogRequest{StreamId: req.StreamId, Cancel: true}}})
	}, nil
}

// peerHost 返回对端地址。
func peerHost(ctx context.Context) string {
	if p, ok := peer.FromContext(ctx); ok {
		if h, _, err := net.SplitHostPort(p.Addr.String()); err == nil {
			return h
		}
	}
	return ""
}

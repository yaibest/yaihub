// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	heartbeatEvery = 5 * time.Second
	statusEvery    = 15 * time.Second
	inventoryEvery = time.Minute
	reconnectMin   = 500 * time.Millisecond
	reconnectMax   = 5 * time.Second // 加上抖动最长 7.5 秒，控制面恢复后很快就能连上
	// silentLimit：发送堵住这么久就放弃连接。控制面 30 秒收不到消息会断开。
	silentLimit   = 20 * time.Second
	stableConn    = 5 * time.Second // 连上过这么久再断开，立即去试其他实例
	switchTimeout = 3 * time.Second // 有多个控制面实例时，一个实例最多等这么久
	acceptWait    = 3 * time.Second // 控制面没有立即回应时，过这么久没被拒绝就当作已接受
	replayBatch   = 60              // 补报历史指标时每秒发送的样本数
)

// jitter 在 d 的 50%–150% 之间取随机值，避免大量节点同时重连。
func jitter(d time.Duration) time.Duration {
	return d/2 + rand.N(d) //nolint:gosec // 不用于安全目的
}

// session 是与控制面的一次连接。
type session struct {
	a      *Agent
	ctx    context.Context
	cancel context.CancelCauseFunc
	out    chan *pb.NodeMessage
	logs   map[string]context.CancelFunc // 只在接收协程里访问
	// accepted 表示控制面已接受连接。被拒绝的连接上发出的内容会丢掉，
	// 心跳和状态会重发所以无妨，事件和指标要等接受之后再发。
	accepted atomic.Bool
}

// send 把消息放进发送队列；连接断开时返回假。
func (s *session) send(m *pb.NodeMessage) bool {
	select {
	case s.out <- m:
		return true
	case <-s.ctx.Done():
		return false
	}
}

// errStale 表示对方是已经被接替的旧主控制面。
var errStale = errors.New("收到旧主控制面的消息，已拒绝")

// servers 列出全部控制面实例，最近连上的在最前，加入时用的地址始终在内。
func (a *Agent) servers() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	all := []string{a.current}
	if a.id != nil {
		all = append(all, a.id.Server)
	}
	all = append(all, a.manifest.GetServers()...)
	return splitServers(all...)
}

func (a *Agent) connectLoop(ctx context.Context) {
	wait := reconnectMin
	for ctx.Err() == nil {
		// 一轮试完全部实例再等待；连接断开后先试其他实例，原来的放到最后。
		for queue := a.servers(); len(queue) > 0; {
			server := queue[0]
			queue = queue[1:]
			start := time.Now()
			up, err := a.connect(ctx, server)
			if ctx.Err() != nil {
				return
			}
			lasted := time.Since(start)
			slog.Warn("与控制面的连接断开，引擎继续运行，稍后重连", "server", server, "err", err)
			if up && lasted > 30*time.Second {
				wait = reconnectMin
			}
			if up && lasted > stableConn {
				if all := a.servers(); len(all) > 1 {
					queue = append(slices.DeleteFunc(all, func(s string) bool { return s == server }), server)
				}
			}
			if status.Code(err) == codes.PermissionDenied && a.opt.Token != "" && wire.HashKey(a.opt.Token) != a.identity().TokenHash {
				// 节点被移除后，用新的加入命令重新启动。
				if err := a.join(ctx); err != nil {
					slog.Error("用新令牌重新加入失败", "err", err)
				}
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(jitter(wait)):
		}
		wait = min(wait*2, reconnectMax)
	}
}

// connect 连接一个实例，直到断开。up 表示收到过它的有效消息。
func (a *Agent) connect(parent context.Context, server string) (up bool, err error) {
	id := a.identity()
	tc, err := id.tls()
	if err != nil {
		return false, err
	}
	conn, err := dial(server, tc)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	limit := rpcTimeout
	if len(a.servers()) > 1 {
		limit = switchTimeout
	}
	dialing := time.AfterFunc(limit, func() { cancel(errors.New("连接控制面超时")) })
	st, err := pb.NewNodeServiceClient(conn).Connect(ctx)
	if err != nil {
		if c := context.Cause(ctx); c != nil && parent.Err() == nil {
			err = c
		}
		return false, err
	}
	if err := st.Send(&pb.NodeMessage{Kind: &pb.NodeMessage_Hello{Hello: a.hello()}}); err != nil {
		if _, rerr := st.Recv(); rerr != nil {
			err = rerr // 真正的拒绝原因在接收方向
		}
		return false, err
	}
	if !dialing.Stop() {
		return false, context.Cause(ctx)
	}
	s := &session{a: a, ctx: ctx, cancel: cancel, out: make(chan *pb.NodeMessage, 256), logs: map[string]context.CancelFunc{}}
	go s.write(st)
	go s.report()
	for {
		m, err := st.Recv()
		if err != nil {
			if c := context.Cause(ctx); c != nil && parent.Err() == nil {
				return up, c
			}
			return up, err
		}
		if !a.st.observeTerm(m.Epoch, m.FencingToken) {
			return up, errStale
		}
		if !up {
			up = true
			s.accepted.Store(true)
			a.mu.Lock()
			a.current = server
			a.mu.Unlock()
			slog.Info("已连接控制面", "server", server)
		}
		s.handle(m)
	}
}

func (s *session) write(st grpc.BidiStreamingClient[pb.NodeMessage, pb.ControlMessage]) {
	stuck := time.AfterFunc(silentLimit, func() { s.cancel(errors.New("向控制面发送数据被堵住")) })
	stuck.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case m := <-s.out:
			stuck.Reset(silentLimit)
			err := st.Send(m)
			stuck.Stop()
			if err != nil {
				s.cancelLater(err)
				return
			}
		}
	}
}

// cancelLater 给接收方向一点时间拿到真正的断开原因。
func (s *session) cancelLater(err error) {
	select {
	case <-s.ctx.Done():
	case <-time.After(time.Second):
		s.cancel(err)
	}
}

// report 定期上报心跳、状态、盘点、缓存和指标。
func (s *session) report() {
	a := s.a
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	var beatAt, statusAt, invAt, cacheAt, metricAt time.Time
	var lastStatus *pb.StatusReport
	var lastInv *pb.InventoryReport
	var lastCache []byte
	freshCache := true
	a.mx.rewind()
	start := time.Now()
	for {
		now := time.Now()
		safe := s.accepted.Load() || now.Sub(start) > acceptWait
		if safe {
			for _, e := range a.takeEvents() {
				if !s.send(&pb.NodeMessage{Kind: &pb.NodeMessage_Event{Event: e}}) {
					a.returnEvent(e)
				}
			}
		}
		if now.Sub(beatAt) >= heartbeatEvery {
			beatAt = now
			s.send(&pb.NodeMessage{Kind: &pb.NodeMessage_Heartbeat{Heartbeat: &pb.Heartbeat{UnixMs: now.UnixMilli()}}})
		}
		// 成员状态要等调和循环至少跑过一轮，否则会把还没接管的容器报告成“不存在”。
		if a.reconciled() {
			if r := a.status(); now.Sub(statusAt) >= statusEvery || !proto.Equal(r, lastStatus) {
				statusAt, lastStatus = now, r
				s.send(&pb.NodeMessage{Kind: &pb.NodeMessage_Status{Status: r}})
			}
		}
		if r, ready := a.inventoryReport(); ready && (now.Sub(invAt) >= inventoryEvery || !sameInventory(r, lastInv)) {
			invAt, lastInv = now, r
			s.send(&pb.NodeMessage{Kind: &pb.NodeMessage_Inventory{Inventory: r}})
		}
		if now.Sub(cacheAt) >= time.Second {
			r := a.models.report(a.identity().Name, freshCache)
			if freshCache || len(r.Manifests) > 0 || string(r.CachesJson) != string(lastCache) {
				s.send(&pb.NodeMessage{Kind: &pb.NodeMessage_Caches{Caches: r}})
			}
			cacheAt, lastCache, freshCache = now, r.CachesJson, false
		}
		if safe && now.Sub(metricAt) >= time.Second {
			metricAt = now
			if xs := a.mx.take(replayBatch); len(xs) > 0 {
				s.send(&pb.NodeMessage{Kind: &pb.NodeMessage_Metrics{Metrics: &pb.MetricsReport{Samples: xs}}})
			}
		}
		select {
		case <-s.ctx.Done():
			return
		case <-a.statusCh:
		case <-t.C:
		}
	}
}

func (a *Agent) takeEvents() []*pb.NodeEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.events
	a.events = nil
	return e
}

func (a *Agent) returnEvent(e *pb.NodeEvent) {
	a.mu.Lock()
	a.events = append(a.events, e)
	a.mu.Unlock()
}

func (a *Agent) reconciled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.applied > 0 || a.manifest == nil
}

func (s *session) handle(m *pb.ControlMessage) {
	switch k := m.Kind.(type) {
	case *pb.ControlMessage_Manifest:
		s.a.acceptManifest(k.Manifest)
	case *pb.ControlMessage_Command:
		go s.command(k.Command)
	case *pb.ControlMessage_Log:
		if cancel := s.logs[k.Log.StreamId]; cancel != nil {
			cancel()
			delete(s.logs, k.Log.StreamId)
		}
		if !k.Log.Cancel {
			ctx, cancel := context.WithCancel(s.ctx)
			s.logs[k.Log.StreamId] = cancel
			go s.streamLog(ctx, k.Log)
		}
	}
}

func (s *session) command(c *pb.Command) {
	d := time.Duration(c.TimeoutSeconds) * time.Second
	if d <= 0 {
		d = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(s.ctx, d)
	defer cancel()
	slog.Info("执行指令", "type", c.Type)
	partial := func(msg string, data any) {
		s.send(&pb.NodeMessage{Kind: &pb.NodeMessage_Result{Result: &pb.CommandResult{Id: c.Id, Ok: true, Partial: true, Message: msg, DataJson: toJSON(data)}}})
	}
	data, err := s.a.execute(ctx, c.Type, c.ArgsJson, partial)
	r := &pb.CommandResult{Id: c.Id, Ok: err == nil}
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			err = fmt.Errorf("没有在 %s 内完成：%w", d, err)
		}
		r.Message = s.a.redact(err.Error())
		slog.Warn("指令失败", "type", c.Type, "err", r.Message)
	} else if raw, ok := data.([]byte); ok {
		r.DataJson = raw
	} else {
		r.DataJson = toJSON(data)
	}
	s.send(&pb.NodeMessage{Kind: &pb.NodeMessage_Result{Result: r}})
	if c.Type == wire.CmdLeave && err == nil {
		time.Sleep(time.Second) // 让结果发出去
		s.a.leaveNow()
	}
}

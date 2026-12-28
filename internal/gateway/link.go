// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/sealed"
	"github.com/yaibest/yaihub/internal/version"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	// SnapshotFile 是数据目录里的快照文件，内容是加密的 pb.GatewaySnapshot：里面有引擎密钥和外部来源的凭据。
	SnapshotFile = "snapshot.pb"
	// sealedMark 是加密的快照的开头，也用来认出升级前的明文。
	sealedMark     = "yaihub sealed snapshot 1\n"
	termFile       = "control.json"
	connectTimeout = 3 * time.Second
	firstMessage   = 10 * time.Second // 有其他地址可试时，等第一份快照的最长时间
	nextServer     = 200 * time.Millisecond
	maxServerPause = 700 * time.Millisecond // 加上抖动，不超过 1 秒就试下一个地址
	statsEvery     = time.Second
	statsAtLeast   = 2 * time.Second // 控制面 5 秒没听到就替这个网关留出限流和额度
	reconnectMin   = 500 * time.Millisecond
	reconnectMax   = 10 * time.Second
	stableAfter    = 30 * time.Second
	probeTimeout   = 5 * time.Second
	maxSnapshotLen = 256 << 20
	probeGreeting  = "yaihub\n"
	// quietFor：控制面每 10 秒报一次快照的状态，这么久没听到就重新连接。
	quietFor = 30 * time.Second
)

// link 维持与控制面的连接：收快照，报状态，传用量。断开不影响转发。
type link struct {
	cfg   Config
	proxy *Proxy
	usage *recorder
	cert  *certificate // 对外证书，没有时为空
	term  term
	built atomic.Int64 // 现在的配置对应控制面什么时候的状态，Unix 毫秒
	port  func() int32 // 指标端点的端口
	token atomic.Value // 抓取指标用的令牌，控制面下发

	leaving atomic.Bool // 正在退出，断开后不再重连

	mu      sync.Mutex
	conn    *grpc.ClientConn          // 当前连着的主控制面
	out     chan<- *pb.GatewayMessage // 发往它的消息
	servers []string                  // 快照里给出的全部控制面实例
}

var (
	errNotConnected = errors.New("网关没有连上控制面")
	errOldMaster    = errors.New("这个控制面实例已不是主实例，它的指令没有执行")
	errQuiet        = errors.New("连着控制面，但很久没有收到它的消息")
	errBehind       = errors.New("连着控制面，但没有收到最新的配置")
)

// term 是见过的最新一任主控制面。落盘保存，网关重启后仍能拒绝旧主。
type term struct {
	Epoch uint64 `json:"epoch"`
	Token uint64 `json:"fencingToken"`
}

// admit 判断一条消息能不能执行。令牌为 0 是还没有选主的旧版控制面，不检查。
// 纪元变了说明集群从备份恢复过，重新记。
func (t *term) admit(epoch, token uint64) (ok, changed bool) {
	if token == 0 {
		return true, false
	}
	if epoch == t.Epoch && token < t.Token {
		return false, false
	}
	next := term{epoch, token}
	changed = next != *t
	*t = next
	return true, changed
}

func (l *link) termPath() string { return filepath.Join(l.cfg.DataDir, termFile) }

// addresses 列出可以尝试的控制面地址，启动参数给的在前。
func (l *link) addresses() []string {
	var out []string
	add := func(s string) {
		s = strings.TrimRight(strings.TrimSpace(s), "/")
		if s != "" && !strings.Contains(s, "://") {
			s = "https://" + s
		}
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	for s := range strings.SplitSeq(l.cfg.Server, ",") {
		add(s)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.servers {
		add(s)
	}
	return out
}

// voice 向当前的主控制面取音色的参考音频。
func (l *link) voice(ctx context.Context, id string) (*pb.VoiceContent, error) {
	l.mu.Lock()
	conn := l.conn
	l.mu.Unlock()
	if conn == nil {
		return nil, errNotConnected
	}
	token, err := os.ReadFile(l.cfg.TokenFile)
	if err != nil {
		return nil, err
	}
	return pb.NewGatewayServiceClient(conn).GetVoice(authorized(ctx, token), &pb.VoiceRequest{Id: id})
}

func authorized(ctx context.Context, token []byte) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+strings.TrimSpace(string(token)))
}

func (l *link) connected() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.conn != nil
}

func (l *link) attach(c *grpc.ClientConn, out chan<- *pb.GatewayMessage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.conn, l.out = c, out
}

// leave 在退出前交上全部用量，再和控制面告别，它就不再替这个网关留着限流和额度的那一份。
// 交不上时不告别：用量还在磁盘上，这个网关下次启动时再交。
func (l *link) leave(wait time.Duration) {
	l.leaving.Store(true)
	for end := time.Now().Add(wait); l.connected() && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if l.usage.flush(true); !l.usage.empty() {
			continue
		}
		l.mu.Lock()
		out := l.out
		l.mu.Unlock()
		select {
		case out <- &pb.GatewayMessage{Kind: &pb.GatewayMessage_Bye{Bye: &pb.Goodbye{}}}:
		default:
			continue
		}
		for end = time.Now().Add(time.Second); l.connected() && time.Now().Before(end); time.Sleep(5 * time.Millisecond) { // 控制面记下之后会断开
		}
		return
	}
}

func (l *link) snapshotPath() string { return filepath.Join(l.cfg.DataDir, SnapshotFile) }

// load 读取上次保存的快照。
func (l *link) load() {
	if b, err := os.ReadFile(l.termPath()); err == nil {
		if err := json.Unmarshal(b, &l.term); err != nil {
			slog.Error("本地的主控制面记录读不出来，重新开始记", "error", err)
		}
	}
	s, plain, err := l.readSnapshot()
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		slog.Error("本地快照读不出来，等待控制面重新下发", "error", err)
		return
	}
	if plain { // 升级前留下的，马上换成加密的
		l.save(s)
	}
	l.servers = s.Servers
	l.built.Store(s.BuiltUnixMs)
	l.apply(s)
	slog.Info("已加载本地快照", "version", s.Version, "services", len(s.Services), "keys", len(s.Keys))
}

// box 用网关令牌推出的密钥加解密。令牌文件不在数据目录里，只拿到数据目录的人解不开。
func (l *link) box() (*sealed.Box, error) {
	token, err := os.ReadFile(l.cfg.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("读取网关令牌失败：%w", err)
	}
	if token = bytes.TrimSpace(token); len(token) == 0 {
		return nil, fmt.Errorf("网关令牌 %s 是空的", l.cfg.TokenFile)
	}
	return sealed.From(token, SnapshotFile)
}

// readSnapshot 读出磁盘上的快照。plain 表示它没有加密，是升级前的网关存的。
func (l *link) readSnapshot() (s *pb.GatewaySnapshot, plain bool, err error) {
	b, err := os.ReadFile(l.snapshotPath())
	if err != nil {
		return nil, false, err
	}
	s = &pb.GatewaySnapshot{}
	data, ok := bytes.CutPrefix(b, []byte(sealedMark))
	if !ok {
		return s, true, proto.Unmarshal(b, s)
	}
	box, err := l.box()
	if err != nil {
		return nil, false, err
	}
	text, err := box.Open(SnapshotFile, data)
	if err != nil {
		return nil, false, errors.New("解不开，网关令牌可能换过")
	}
	return s, false, proto.Unmarshal([]byte(text), s)
}

func (l *link) apply(s *pb.GatewaySnapshot) {
	l.token.Store(s.MetricsToken)
	l.proxy.Apply(s)
}

func (l *link) metricsToken() string {
	t, _ := l.token.Load().(string)
	return t
}

// run 反复连接控制面，直到 ctx 结束。
func (l *link) run(ctx context.Context) {
	delay, last, failed := reconnectMin, "", 0
	for ctx.Err() == nil {
		began := time.Now()
		all := l.addresses()
		server := following(all, last, failed > 0)
		err := l.session(ctx, server, len(all) > 1)
		l.attach(nil, nil)
		l.usage.connected(false)
		l.proxy.limits.disconnected()
		l.proxy.quotas.disconnected()
		last = server
		if ctx.Err() != nil || l.leaving.Load() {
			return
		}
		if time.Since(began) > stableAfter {
			delay, failed = reconnectMin, 0
		}
		failed++
		pause := delay/2 + rand.N(delay) //nolint:gosec // 抖动
		if len(all) > 1 {
			if pause = min(pause, maxServerPause); failed%len(all) != 0 {
				pause = nextServer // 这一轮还有没试过的地址
			}
		}
		slog.Warn("与控制面断开，按本地快照继续服务", "server", server, "error", err, "retry", pause)
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
		delay = min(delay*2, reconnectMax)
	}
}

// following 返回接下来要试的地址：失败过就换下一个。
func following(all []string, last string, next bool) string {
	i := slices.Index(all, last)
	switch {
	case len(all) == 0:
		return ""
	case i < 0:
		return all[0]
	case next:
		return all[(i+1)%len(all)]
	}
	return last
}

func (l *link) dial(server string) (*grpc.ClientConn, error) {
	u, err := url.Parse(server)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("控制面地址不合法：%q，应为 https://主机:端口", server)
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	ca, err := os.ReadFile(l.cfg.CAFile)
	if err != nil {
		return nil, fmt.Errorf("读取控制面 CA 证书失败：%w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("%s 里没有证书", l.cfg.CAFile)
	}
	return grpc.NewClient("dns:///"+host, grpc.WithNoProxy(),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoff.DefaultConfig, MinConnectTimeout: connectTimeout}),
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: pki.ServerName})),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 10 * time.Second, Timeout: 5 * time.Second}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxSnapshotLen)))
}

func (l *link) session(ctx context.Context, server string, others bool) error {
	token, err := os.ReadFile(l.cfg.TokenFile)
	if err != nil {
		return fmt.Errorf("读取网关令牌失败：%w", err)
	}
	conn, err := l.dial(server)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithCancelCause(authorized(ctx, token))
	defer cancel(nil)
	stream, err := pb.NewGatewayServiceClient(conn).Sync(ctx)
	if err != nil {
		return err
	}
	out := make(chan *pb.GatewayMessage, 16)
	go func() { // 流不允许并发发送，统一从这里发
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-out:
				if err := stream.Send(m); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	out <- &pb.GatewayMessage{Kind: &pb.GatewayMessage_Hello{Hello: &pb.GatewayHello{Id: l.cfg.ID, Version: version.Version, Protocol: wire.Protocol, Addresses: localAddresses(), Pool: l.cfg.Pool, MetricsPort: l.port(), Quotas: true}}}
	started := false
	var applied, announced int64 // 这次连接里收到的快照版本，和控制面上一次说的版本
	heard := false               // 旧版控制面不报状态，听到第一次之后才计时
	quiet := time.AfterFunc(l.cfg.QuietFor, func() { cancel(errQuiet) })
	defer quiet.Stop()
	var first *time.Timer
	if others {
		first = time.AfterFunc(firstMessage, func() { cancel(errors.New("控制面没有及时下发快照")) })
		defer first.Stop()
	}
	for {
		m, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("控制面关闭了连接")
			}
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return err
		}
		ok, changed := l.term.admit(m.Epoch, m.FencingToken)
		if !ok {
			return errOldMaster
		}
		if changed { // 先记下再执行
			b, _ := json.Marshal(l.term)
			if err := writeAtomic(l.termPath(), b); err != nil {
				slog.Error("保存主控制面记录失败，网关重启后可能认不出旧主；请检查数据目录", "error", err)
			}
		}
		switch k := m.Kind.(type) {
		case *pb.GatewayUpdate_Snapshot:
			// 版本号只用于上报；控制面重启后可能变小，以当前连接收到的为准。
			l.apply(k.Snapshot)
			l.save(k.Snapshot)
			applied = k.Snapshot.Version
			l.built.Store(max(l.built.Load(), k.Snapshot.BuiltUnixMs))
			if !heard {
				quiet.Stop()
			}
			l.mu.Lock()
			l.servers = k.Snapshot.Servers
			l.mu.Unlock()
			if !started {
				started = true
				if first != nil {
					first.Stop()
				}
				l.attach(conn, out)
				slog.Info("已连接控制面", "server", server)
				l.usage.connected(true)
				go l.report(ctx, out)
			}
		case *pb.GatewayUpdate_Status:
			// 快照可能正在路上，所以看上一次说的版本现在到了没有。
			if applied < announced {
				return errBehind
			}
			heard, announced = true, k.Status.Version
			if applied >= announced && k.Status.BuiltUnixMs > 0 {
				l.built.Store(k.Status.BuiltUnixMs)
			}
			quiet.Reset(l.cfg.QuietFor)
		case *pb.GatewayUpdate_Limits:
			l.proxy.limits.receive(k.Limits)
		case *pb.GatewayUpdate_Ack:
			l.usage.ack(k.Ack)
		case *pb.GatewayUpdate_Quotas:
			l.proxy.quotas.receive(k.Quotas)
		case *pb.GatewayUpdate_Probe:
			go func() {
				r := probe(ctx, k.Probe)
				select {
				case out <- &pb.GatewayMessage{Kind: &pb.GatewayMessage_Probe{Probe: r}}:
				case <-ctx.Done():
				}
			}()
		}
	}
}

func (l *link) save(s *pb.GatewaySnapshot) {
	box, err := l.box()
	var b []byte
	if err == nil {
		b, err = proto.Marshal(s)
	}
	if err == nil {
		err = writeAtomic(l.snapshotPath(), append([]byte(sealedMark), box.Seal(SnapshotFile, string(b))...))
	}
	if err != nil {
		slog.Error("保存快照失败，网关重启后会用旧的配置；请检查数据目录", "error", err)
	}
}

// report 上报状态和用量。
func (l *link) report(ctx context.Context, out chan<- *pb.GatewayMessage) {
	put := func(m *pb.GatewayMessage) bool {
		select {
		case out <- m:
			return true
		case <-ctx.Done():
			return false
		}
	}
	t := time.NewTicker(statsEvery)
	defer t.Stop()
	var last *pb.GatewayStats
	var lastAt time.Time
	for {
		inflight, ejected := l.proxy.bal.stats()
		s := &pb.GatewayStats{SnapshotVersion: l.proxy.cfg.Load().version, Inflight: inflight, Ejected: ejected, Backlog: l.usage.backlog(), Fallbacks: l.proxy.fallbacks(), Overloaded: l.proxy.overload.services(l.proxy.now())}
		s.Sessions, s.ServiceSessions = l.proxy.sessions.counts()
		if l.proxy.limits.report(s) || last == nil || !maps.Equal(s.Sessions, last.Sessions) || !maps.Equal(s.ServiceSessions, last.ServiceSessions) || time.Since(lastAt) >= statsAtLeast || s.SnapshotVersion != last.SnapshotVersion || s.Backlog != last.Backlog || !maps.Equal(s.Inflight, last.Inflight) || !slices.EqualFunc(s.Fallbacks, last.Fallbacks, func(a, b *pb.FallbackUse) bool { return proto.Equal(a, b) }) || !slices.Equal(s.Ejected, last.Ejected) || !slices.Equal(s.Overloaded, last.Overloaded) {
			if !put(&pb.GatewayMessage{Kind: &pb.GatewayMessage_Stats{Stats: s}}) {
				return
			}
			last, lastAt = s, time.Now()
		}
		for b := l.usage.next(); b != nil; b = l.usage.next() {
			if !put(&pb.GatewayMessage{Kind: &pb.GatewayMessage_Usage{Usage: b}}) {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-l.usage.wake:
		case <-l.proxy.limits.kick:
		}
	}
}

// probe 从网关一侧测试能否连上节点。
func probe(ctx context.Context, p *pb.ProbeRequest) *pb.ProbeResult {
	r := &pb.ProbeResult{Id: p.Id}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	start := time.Now()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", p.Address)
	if err != nil {
		r.Message = fmt.Sprintf("网关连接不上 %s：%v", p.Address, err)
		return r
	}
	defer func() { _ = c.Close() }()
	r.LatencyMs = ms(time.Since(start))
	_ = c.SetDeadline(time.Now().Add(probeTimeout))
	b := make([]byte, len(probeGreeting))
	if _, err := io.ReadFull(c, b); err != nil || string(b) != probeGreeting {
		r.Message = p.Address + " 能连上，但应答的不是节点代理；请检查地址是否被其他程序占用或被转发"
		return r
	}
	r.Ok = true
	return r
}

// localAddresses 列出本机地址，控制面据此告诉节点放行哪些来源。
func localAddresses() []string {
	as, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range as {
		if n, ok := a.(*net.IPNet); ok && n.IP.IsGlobalUnicast() {
			out = append(out, n.IP.String())
		}
	}
	return out
}

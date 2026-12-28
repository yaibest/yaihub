// SPDX-License-Identifier: Apache-2.0

// Package simnode 是模拟的节点代理：用真实协议连接控制面，但不启动容器。
// 用于控制面的集成测试和规模测试。副本的“引擎”是进程内的假引擎。
package simnode

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/proto"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

// Config 是模拟节点的参数。
type Config struct {
	Server                  string // host:port
	Fingerprint             string
	Token                   string
	Name                    string
	Devices                 int
	Address                 string // 数据面地址，默认 127.0.0.1
	Engines                 bool   // 为副本启动进程内的假引擎
	Download                time.Duration
	Start                   time.Duration
	Status                  time.Duration // 状态上报间隔，默认 100 毫秒
	Heartbeat               time.Duration // 心跳间隔，默认 3 秒
	Metrics                 bool
	Card                    *api.Device   // 装的是哪种卡：厂商、型号、显存、架构；默认是假卡
	OtherMemory             map[int]int64 // 卡的编号 → 平台外占用；随指标上报
	ReplicaPorts, DistPorts string        // 加入时指定的端口区间
	Disk                    int64
	DiskFree                int64                                               // 默认是 Disk 的四分之三
	Images                  []api.ImageEntry                                    // 本地已有的镜像
	Engine                  func(*engine.Config)                                // 调整进程内假引擎的参数
	EngineArgs              func(args []string, e *engine.Config)               // 同上，按部署的启动参数调整
	Command                 func(typ string, args []byte) (data any, err error) // 处理模拟节点不认识的指令，例如压测
}

// Member 是一个成员的运行情况。
type Member struct {
	Desired *pb.DesiredMember
	Status  *pb.MemberStatus
	Engine  *engine.Engine
	srv     *http.Server
	since   time.Time
	begun   bool // 多成员副本：已收到启动命令
}

// Node 是模拟节点。
type Node struct {
	cfg  Config
	cert tls.Certificate
	ca   *x509.CertPool

	mu       sync.Mutex
	manifest *pb.Manifest
	members  map[string]*Member
	models   map[string]*api.CacheEntry
	started  map[string]time.Time
	refs     map[string]api.ModelRef
	devices  []api.Device
	fail     map[string]*api.Diagnosis // 部署名 → 启动时失败
	stall    map[string]bool
	hold     bool
	commands []string
	waiting  float64
	stop     context.CancelFunc
	done     chan struct{}
}

func key(id string, rank int32) string { return fmt.Sprintf("%s/%d", id, rank) }

// Join 用令牌加入集群。
func Join(ctx context.Context, cfg Config) (*Node, error) {
	if cfg.Address == "" {
		cfg.Address = "127.0.0.1"
	}
	if cfg.Status == 0 {
		cfg.Status = 100 * time.Millisecond
	}
	if cfg.Heartbeat == 0 {
		cfg.Heartbeat = 3 * time.Second
	}
	if cfg.Disk == 0 {
		cfg.Disk = 4 << 40
	}
	if cfg.DiskFree == 0 {
		cfg.DiskFree = cfg.Disk / 4 * 3
	}
	csr, keyPEM, err := pki.NewCSR(cfg.Name)
	if err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient("passthrough:///"+cfg.Server, grpc.WithTransportCredentials(credentials.NewTLS(pki.PinnedConfig(cfg.Fingerprint))))
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	r, err := pb.NewNodeServiceClient(conn).Join(ctx, &pb.JoinRequest{Token: cfg.Token, NodeName: cfg.Name, CsrPem: csr, AgentVersion: "sim", ReplicaPorts: cfg.ReplicaPorts, DistPorts: cfg.DistPorts})
	if err != nil {
		return nil, err
	}
	n := &Node{cfg: cfg, members: map[string]*Member{}, models: map[string]*api.CacheEntry{}, started: map[string]time.Time{}, refs: map[string]api.ModelRef{}, fail: map[string]*api.Diagnosis{}, stall: map[string]bool{}}
	if n.cert, err = tls.X509KeyPair(r.CertPem, keyPEM); err != nil {
		return nil, err
	}
	n.ca = x509.NewCertPool()
	n.ca.AppendCertsFromPEM(r.CaPem)
	for i := range cfg.Devices {
		n.devices = append(n.devices, api.Device{Uuid: fmt.Sprintf("GPU-%s-%d", cfg.Name, i), Index: i, Vendor: "fake", Model: "Fake 80GB", MemoryBytes: 80 << 30, NumaNode: i * 2 / max(cfg.Devices, 1), Health: api.DeviceHealthy, ComputeCapability: "9.0"})
		if c := cfg.Card; c != nil {
			d := &n.devices[i]
			d.Vendor, d.Model, d.MemoryBytes, d.ComputeCapability = c.Vendor, c.Model, c.MemoryBytes, c.ComputeCapability
		}
	}
	return n, nil
}

// Start 开始连接；Stop 断开。断开后引擎继续运行，和真实节点一样。
func (n *Node) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	n.stop, n.done = cancel, make(chan struct{})
	go func() {
		defer close(n.done)
		for i := 0; ctx.Err() == nil; i++ {
			servers := []string{n.cfg.Server}
			for _, s := range n.Manifest().GetServers() {
				if s = strings.TrimPrefix(s, "https://"); s != n.cfg.Server {
					servers = append(servers, s)
				}
			}
			_ = n.session(ctx, servers[i%len(servers)])
			select {
			case <-ctx.Done():
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
}

// Stop 断开与控制面的连接。
func (n *Node) Stop() {
	if n.stop != nil {
		n.stop()
		<-n.done
		n.stop = nil
	}
}

// Kill 断开连接并停掉所有引擎，相当于整机断电。
func (n *Node) Kill() {
	n.Stop()
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, m := range n.members {
		m.close()
	}
}

func (m *Member) close() {
	if m.srv != nil {
		_ = m.srv.Close()
	}
}

// Fail 让某个部署之后启动的副本以给定诊断失败；nil 表示恢复正常。
func (n *Node) Fail(deployment string, d *api.Diagnosis) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if d == nil {
		delete(n.fail, deployment)
	} else {
		n.fail[deployment] = d
	}
}

// Crash 让一个正在运行的副本失败。
func (n *Node) Crash(replica string, d api.Diagnosis) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, m := range n.members {
		if m.Desired.ReplicaId == replica {
			m.close()
			m.failed(d)
		}
	}
}

// CrashMember 只让副本在本节点上的一个成员失败；noRetry 表示重试也没有用。
// 多成员副本的其他成员不受影响，等控制面提高 generation 后整组重来。
func (n *Node) CrashMember(replica string, rank int32, d api.Diagnosis, noRetry bool) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.members[key(replica, rank)]
	if m == nil {
		return false
	}
	m.close()
	m.failed(d)
	m.Status.NoRetry = noRetry
	return true
}

// SetMIG 把一张卡切成 MIG 切片，例如 "1g.10gb"；整卡随之不能分配。切片排在设备列表最后，不影响原来的编号。
func (n *Node) SetMIG(i int, profiles ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	d := n.devices[i]
	n.devices[i].MigEnabled = true
	for j, p := range profiles {
		s := d
		var g, gb int64
		_, _ = fmt.Sscanf(p, "%dg.%dgb", &g, &gb)
		s.Uuid, s.Model, s.MemoryBytes, s.MigParent = fmt.Sprintf("MIG-%s-%d-%d", n.cfg.Name, i, j), d.Model+" MIG "+p, gb<<30, d.Uuid
		n.devices = append(n.devices, s)
	}
}

func (m *Member) failed(d api.Diagnosis) {
	m.Status.State, m.Status.Message = wire.MemberFailed, d.Title
	m.Status.DiagnosisJson, _ = json.Marshal(d)
}

// Stall 把一个副本标记为卡死。
func (n *Node) Stall(replica string, on bool) { n.mu.Lock(); n.stall[replica] = on; n.mu.Unlock() }

// Hold 为真时，启动中的副本停在“加载”阶段。
func (n *Node) Hold(on bool) { n.mu.Lock(); n.hold = on; n.mu.Unlock() }

// SetWaiting 设置上报的排队数。
func (n *Node) SetWaiting(v float64) { n.mu.Lock(); n.waiting = v; n.mu.Unlock() }

// SetDevice 修改一张卡的健康状态。
func (n *Node) SetDevice(i int, h api.DeviceHealth, reason string) {
	n.mu.Lock()
	n.devices[i].Health, n.devices[i].HealthReason = h, reason
	n.mu.Unlock()
}

// Manifest 返回最近收到的清单。
func (n *Node) Manifest() *pb.Manifest { n.mu.Lock(); defer n.mu.Unlock(); return n.manifest }

// Commands 返回收到过的指令类型。
func (n *Node) Commands() []string { n.mu.Lock(); defer n.mu.Unlock(); return slices.Clone(n.commands) }

// Members 返回当前存在的成员。
func (n *Node) Members() []*Member {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []*Member
	for _, m := range n.members {
		out = append(out, m)
	}
	return out
}

func (n *Node) session(ctx context.Context, server string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tc := &tls.Config{ServerName: pki.ServerName, RootCAs: n.ca, Certificates: []tls.Certificate{n.cert}, MinVersion: tls.VersionTLS12}
	conn, err := grpc.NewClient("passthrough:///"+server, grpc.WithTransportCredentials(credentials.NewTLS(tc)))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	st, err := pb.NewNodeServiceClient(conn).Connect(ctx)
	if err != nil {
		return err
	}
	var sendMu sync.Mutex
	send := func(m *pb.NodeMessage) error { sendMu.Lock(); defer sendMu.Unlock(); return st.Send(m) }
	if err := send(&pb.NodeMessage{Kind: &pb.NodeMessage_Hello{Hello: &pb.Hello{AgentVersion: "sim", Protocol: wire.Protocol, DataAddress: n.cfg.Address, ReportsOtherMemory: n.cfg.OtherMemory != nil}}}); err != nil {
		return err
	}
	errs := make(chan error, 1)
	go func() {
		for {
			m, err := st.Recv()
			if err != nil {
				errs <- err
				return
			}
			switch k := m.Kind.(type) {
			case *pb.ControlMessage_Manifest:
				n.mu.Lock()
				n.manifest = k.Manifest
				n.mu.Unlock()
			case *pb.ControlMessage_Command:
				n.mu.Lock()
				n.commands = append(n.commands, k.Command.Type)
				n.mu.Unlock()
				go func() { _ = send(&pb.NodeMessage{Kind: &pb.NodeMessage_Result{Result: n.command(k.Command)}}) }()
			case *pb.ControlMessage_Log:
				if k.Log.Cancel {
					continue
				}
				b, _ := json.Marshal(api.LogLine{Replica: k.Log.ReplicaId, Member: int(k.Log.Rank), Time: time.Now().Format(time.RFC3339), Text: "模拟日志：引擎正在运行"})
				_ = send(&pb.NodeMessage{Kind: &pb.NodeMessage_Log{Log: &pb.LogChunk{StreamId: k.Log.StreamId, LinesJson: [][]byte{b}, Eof: !k.Log.Follow}}})
			}
		}
	}()
	t := time.NewTicker(n.cfg.Status)
	defer t.Stop()
	var lastInv, lastCache, lastStatus string
	beat, sample := time.Time{}, time.Time{}
	for {
		n.step()
		inv, caches, status := n.reports()
		if s := inv.String(); s != lastInv {
			lastInv = s
			if err := send(&pb.NodeMessage{Kind: &pb.NodeMessage_Inventory{Inventory: inv}}); err != nil {
				return err
			}
		}
		if s := caches.String(); s != lastCache {
			lastCache = s
			if err := send(&pb.NodeMessage{Kind: &pb.NodeMessage_Caches{Caches: caches}}); err != nil {
				return err
			}
		}
		if s := status.String(); s != lastStatus && n.Manifest() != nil {
			lastStatus = s
			if err := send(&pb.NodeMessage{Kind: &pb.NodeMessage_Status{Status: status}}); err != nil {
				return err
			}
		}
		if time.Since(beat) > n.cfg.Heartbeat {
			beat = time.Now()
			if err := send(&pb.NodeMessage{Kind: &pb.NodeMessage_Heartbeat{Heartbeat: &pb.Heartbeat{UnixMs: beat.UnixMilli()}}}); err != nil {
				return err
			}
		}
		every := 5 * time.Second
		if n.Manifest().GetFastMetrics() {
			every = time.Second
		}
		if n.cfg.Metrics && time.Since(sample) >= every {
			sample = time.Now()
			if err := send(&pb.NodeMessage{Kind: &pb.NodeMessage_Metrics{Metrics: n.metrics(sample)}}); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errs:
			return err
		case <-t.C:
		}
	}
}

func (n *Node) metrics(at time.Time) *pb.MetricsReport {
	n.mu.Lock()
	defer n.mu.Unlock()
	s := &pb.MetricsSample{UnixMs: at.UnixMilli(), Node: &pb.NodeSample{CpuPercent: 12, MemoryUsed: 64 << 30, DiskUsed: n.cfg.Disk / 4, DiskTotal: n.cfg.Disk}}
	for _, d := range n.devices {
		s.Devices = append(s.Devices, &pb.DeviceSample{Uuid: d.Uuid, MemoryUsed: 40 << 30, Utilization: 55, Temperature: 60, PowerWatts: 300, OtherMemory: n.cfg.OtherMemory[d.Index]})
	}
	for _, m := range n.members {
		s.Members = append(s.Members, &pb.MemberSample{ReplicaId: m.Desired.ReplicaId, Rank: m.Desired.Rank, Values: map[string]float64{"waiting": n.waiting, "running": 1, "kv_usage": 0.4, "generated_tokens": float64(at.Unix() % 100000)}})
	}
	return &pb.MetricsReport{Samples: []*pb.MetricsSample{s}}
}

func (n *Node) command(c *pb.Command) *pb.CommandResult {
	r := &pb.CommandResult{Id: c.Id, Ok: true}
	switch c.Type {
	case wire.CmdResolveImage:
		var a wire.ImageArgs
		_ = json.Unmarshal(c.ArgsJson, &a)
		r.DataJson, _ = json.Marshal(wire.ImageResult{Image: a.Image + "@sha256:" + fmt.Sprintf("%064x", 1)})
	case wire.CmdReadModelMeta:
		r.DataJson = []byte(`{"architectures":["LlamaForCausalLM"],"num_attention_heads":32}`)
	case wire.CmdConnectivity, wire.CmdAcceptance:
		r.DataJson, _ = json.Marshal([]api.CheckResult{{Name: "模拟检查", Ok: true, Message: "通过"}})
	case wire.CmdUpgrade:
		var a wire.ImageArgs
		_ = json.Unmarshal(c.ArgsJson, &a)
		if strings.Contains(a.Image, "broken") {
			r.Ok, r.Message = false, "新版本没有通过自检，已退回"
		}
	case launch.CmdCommTest:
		var a launch.CommTestArgs
		_ = json.Unmarshal(c.ArgsJson, &a)
		r.DataJson = []byte("[]")
		if a.Rank == 0 {
			r.DataJson, _ = json.Marshal([]api.CheckResult{{Name: launch.CommTestName, Ok: true, Value: 90, Unit: "GB/s", Message: fmt.Sprintf("%d 个节点、每个 %d 张卡", len(a.Hosts), len(a.Devices))}})
		}
	default:
		if n.cfg.Command == nil {
			break
		}
		v, err := n.cfg.Command(c.Type, c.ArgsJson)
		if err != nil {
			r.Ok, r.Message = false, err.Error()
			break
		}
		r.DataJson, _ = json.Marshal(v)
	}
	return r
}

// step 推进下载和启动，相当于节点代理的一轮调和。
func (n *Node) step() {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.manifest
	if m == nil || m.Maintenance {
		return
	}
	now := time.Now()
	for _, t := range m.Models {
		e := n.models[t.ModelId]
		if e == nil {
			var ref api.ModelRef
			_ = json.Unmarshal(t.ModelJson, &ref)
			n.refs[t.ModelId] = ref
			e = &api.CacheEntry{ModelId: t.ModelId, Node: n.cfg.Name, State: api.CacheQueued, SizeBytes: 20 << 30}
			n.models[t.ModelId] = e
		}
		if e.State == api.CacheQueued && t.Go {
			e.State, n.started[t.ModelId] = api.CacheDownloading, now
		}
		if e.State == api.CacheDownloading && now.Sub(n.started[t.ModelId]) >= n.cfg.Download {
			e.State, e.DoneBytes = api.CacheComplete, e.SizeBytes
		}
	}
	want := map[string]bool{}
	for _, d := range m.Members {
		k := key(d.ReplicaId, d.Rank)
		want[k] = true
		x := n.members[k]
		if x != nil && x.Desired.Generation != d.Generation {
			x.close()
			x = nil
		}
		if x == nil {
			x = &Member{Desired: d, since: now, Status: &pb.MemberStatus{ReplicaId: d.ReplicaId, Rank: d.Rank, Generation: d.Generation, State: wire.MemberStarting, Phase: string(api.PhaseModel), Attempt: 1, Address: n.cfg.Address}}
			n.members[k] = x
		}
		x.Desired = d
		n.advance(x, now)
	}
	for k, x := range n.members {
		if !want[k] {
			x.close()
			delete(n.members, k)
		}
	}
}

func (n *Node) advance(x *Member, now time.Time) {
	switch x.Status.State {
	case wire.MemberFailed:
		return
	case wire.MemberRunning, wire.MemberStalled:
		x.Status.State = wire.MemberRunning
		if n.stall[x.Desired.ReplicaId] {
			x.Status.State = wire.MemberStalled
		}
		return
	}
	var spec api.DeploymentSpec
	_ = json.Unmarshal(x.Desired.SpecJson, &spec)
	refs, adapters := []api.ModelRef{spec.Model}, []string(nil)
	for _, a := range spec.Adapters {
		refs, adapters = append(refs, a.Model), append(adapters, a.Name)
	}
	for _, ref := range refs {
		if e := n.models[wire.ModelID(ref)]; ref.Source != api.SourceLocal && (e == nil || e.State != api.CacheComplete) {
			x.since = now
			return
		}
	}
	if x.Desired.Size > 1 && !x.begun {
		if !x.Desired.Start {
			x.Status.State, x.Status.Phase = wire.MemberPrepared, string(api.PhasePreflight)
			return
		}
		x.begun, x.since = true, now
		x.Status.State, x.Status.DistPort = wire.MemberStarting, x.Desired.DistPort
		x.Status.ContainerId = fmt.Sprintf("sim-%s-m%d-g%d", x.Desired.ReplicaId, x.Desired.Rank, x.Desired.Generation)
	}
	x.Status.Phase = string(api.PhaseLoad)
	if d := n.fail[x.Desired.Deployment]; d != nil {
		x.failed(*d)
		return
	}
	if n.hold || now.Sub(x.since) < n.cfg.Start {
		return
	}
	x.Status.EngineKey = wire.NewSecret("ek-")
	x.Status.Port = 20001
	if x.Status.ContainerId == "" {
		x.Status.ContainerId = "sim-" + x.Desired.ReplicaId
	}
	x.Status.Command, x.Status.ColdStartSeconds = "docker run 模拟", now.Sub(x.since).Seconds()
	if n.cfg.Engines && serves(x.Desired) {
		ec := engine.Config{Served: x.Desired.Deployment, APIKey: x.Status.EngineKey, Tokens: 8, Adapters: adapters, ResponseStore: true}
		if n.cfg.Engine != nil {
			n.cfg.Engine(&ec)
		}
		if n.cfg.EngineArgs != nil {
			n.cfg.EngineArgs(spec.Args, &ec)
		}
		x.Engine = engine.New(ec)
		ln, err := net.Listen("tcp", n.cfg.Address+":0")
		if err != nil {
			x.failed(api.Diagnosis{Code: "port", Title: err.Error()})
			return
		}
		x.srv = &http.Server{Handler: x.Engine, ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = x.srv.Serve(ln) }()
		x.Status.Port = int32(ln.Addr().(*net.TCPAddr).Port)
	}
	x.Status.State, x.Status.Phase, x.Status.Progress, x.Status.ReadyUnixMs = wire.MemberRunning, string(api.PhaseJoin), 1, now.UnixMilli()
}

// serves 判断成员是否对外提供接口，规则与节点代理相同。
func serves(d *pb.DesiredMember) bool {
	var ev api.EngineVersionSpec
	var spec api.DeploymentSpec
	_ = json.Unmarshal(d.EngineJson, &ev)
	_ = json.Unmarshal(d.SpecJson, &spec)
	return catalog.Serves(&ev, spec.Resources, int(d.Size), int(d.Rank))
}

func (n *Node) reports() (*pb.InventoryReport, *pb.CacheReport, *pb.StatusReport) {
	n.mu.Lock()
	defer n.mu.Unlock()
	inv, _ := json.Marshal(api.Inventory{Hostname: n.cfg.Name, CpuCores: 64, MemoryBytes: 512 << 30, DriverVersion: "580.0", MaxCuda: "13.4", DockerVersion: "29.0", Arch: "amd64",
		Disk: api.Disk{Path: "/var/lib/yaihub", TotalBytes: n.cfg.Disk, FreeBytes: n.cfg.DiskFree}})
	devs, _ := json.Marshal(n.devices)
	es := []api.CacheEntry{}
	c := &pb.CacheReport{}
	for _, id := range sortedKeys(n.models) {
		e := n.models[id]
		es = append(es, *e)
		if e.State == api.CacheComplete {
			r := n.refs[id]
			fs, _ := json.Marshal([]api.ModelFile{{Path: "model.safetensors", Size: e.SizeBytes}})
			c.Manifests = append(c.Manifests, &pb.ModelManifest{ModelId: id, Source: string(r.Source), Name: r.Id, Revision: r.Revision, FilesJson: fs})
		}
	}
	c.CachesJson, _ = json.Marshal(es)
	s := &pb.StatusReport{}
	if n.manifest != nil {
		s.AppliedVersion = n.manifest.Version
	}
	for _, k := range sortedKeys(n.members) {
		x := proto.Clone(n.members[k].Status).(*pb.MemberStatus)
		s.Members = append(s.Members, x)
	}
	images, _ := json.Marshal(slices.Concat([]api.ImageEntry{}, n.cfg.Images))
	return &pb.InventoryReport{InventoryJson: inv, DevicesJson: devs, DataAddress: n.cfg.Address, ImagesJson: images}, c, s
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

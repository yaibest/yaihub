// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/plugin"
	"github.com/yaibest/yaihub/internal/wire"
)

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// testAgent 是不连接 Docker 的节点代理，只用来测试不碰容器的部分。
func testAgent(t *testing.T) *Agent {
	t.Helper()
	m, d := testModels(t)
	st, err := openStore(d)
	if err != nil {
		t.Fatal(err)
	}
	return &Agent{opt: Options{NoFirewall: true}, d: d, st: st, models: m, fw: &firewall{disable: true}, wakeCh: make(chan struct{}, 1), statusCh: make(chan struct{}, 1), members: map[memberKey]*member{}, starting: map[string]memberKey{}, caching: map[string]bool{}, ownAddr: "127.0.0.1"}
}

func TestCommConfig(t *testing.T) {
	on, off, gid := true, false, 3
	nics := []api.Nic{{Name: "eth0"}, {Name: "ib0", RdmaDevice: "mlx5_0"}, {Name: "mlx5_1", RdmaDevice: "mlx5_1"}}
	for _, c := range []struct {
		name string
		set  api.RdmaSettings
		nics []api.Nic
		rdma bool
		bad  string
	}{
		{"没有 RDMA 网卡", api.RdmaSettings{}, nics[:1], false, ""},
		{"有就自动用", api.RdmaSettings{}, nics, true, ""},
		{"关闭", api.RdmaSettings{Enabled: &off}, nics, false, ""},
		{"要求用却没有", api.RdmaSettings{Enabled: &on}, nics[:1], false, "没有检测到 RDMA"},
		{"指定设备", api.RdmaSettings{Devices: []string{"mlx5_1:1"}, GidIndex: &gid}, nics, true, ""},
		{"设备写错", api.RdmaSettings{Devices: []string{"mlx5_7"}}, nics, false, "mlx5_7 不存在"},
	} {
		got, err := rdmaConfig("eth0", &c.set, c.nics)
		if c.bad != "" {
			if err == nil || !strings.Contains(err.Error(), c.bad) {
				t.Errorf("%s：%v", c.name, err)
			}
			continue
		}
		if err != nil || got.RDMA != c.rdma || got.Interface != "eth0" || (c.rdma && !slices.Equal(got.RDMADevices, c.set.Devices)) {
			t.Errorf("%s：%+v %v", c.name, got, err)
		}
	}
	lo, err := commInterface("", "127.0.0.1")
	if err != nil || !strings.HasPrefix(lo, "lo") {
		t.Errorf("应选数据面地址所在的网卡：%q %v", lo, err)
	}
	if got, err := commInterface(lo, "10.9.9.9"); err != nil || got != lo {
		t.Errorf("%q %v", got, err)
	}
	for _, c := range [][2]string{{"nosuch0", "127.0.0.1"}, {"", "203.0.113.9"}} {
		if _, err := commInterface(c[0], c[1]); err == nil {
			t.Errorf("%v 应当报错", c)
		}
	}
}

func TestRDMANics(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOST_SYS", root)
	ib := filepath.Join(root, "class/infiniband")
	write(t, filepath.Join(ib, "mlx5_0/ports/1/link_layer"), "InfiniBand\n")
	write(t, filepath.Join(ib, "mlx5_1/ports/1/link_layer"), "InfiniBand\n")
	write(t, filepath.Join(ib, "mlx5_1/ports/1/rate"), "400 Gb/sec (4X NDR)\n")
	write(t, filepath.Join(ib, "mlx5_1/device/numa_node"), "1\n")
	write(t, filepath.Join(ib, "mlx5_bond_0/ports/1/link_layer"), "Ethernet\n")
	got := rdmaNics([]api.Nic{{Name: "ib0", RdmaDevice: "mlx5_0", Type: api.Infiniband}})
	if len(got) != 3 || got[0].Name != "ib0" || got[1].SpeedMbps != 400000 || got[1].NumaNode != 1 || got[1].Type != api.Infiniband || got[2].Type != api.Roce {
		t.Errorf("%+v", got)
	}
}

func TestCpuset(t *testing.T) {
	s := inventoryState{devs: []api.Device{{Uuid: "a", NumaNode: 0}, {Uuid: "b", NumaNode: 1}, {Uuid: "c", NumaNode: 1}, {Uuid: "d", NumaNode: 2}}}
	s.inv.NumaNodes = []api.NumaNode{{Id: 0, Cpus: "0-7", MemoryBytes: 1}, {Id: 1, Cpus: "8-15", MemoryBytes: 1}, {Id: 2, Cpus: "16-23"}}
	for _, c := range []struct{ in, cpus, mems string }{{"a", "0-7", "0"}, {"b,c", "8-15", "1"}, {"a,b", "", ""}, {"d", "16-23", ""}, {"x", "", ""}} {
		if cpus, mems := s.cpuset(strings.Split(c.in, ",")); cpus != c.cpus || mems != c.mems {
			t.Errorf("%s：%q %q", c.in, cpus, mems)
		}
	}
	s.inv.NumaNodes = s.inv.NumaNodes[:1]
	if cpus, mems := s.cpuset([]string{"a"}); cpus+mems != "" {
		t.Error("只有一个 NUMA 节点时不必绑定")
	}
}

func TestMIGMerge(t *testing.T) {
	inv := &plugin.Inventory{Devices: []plugin.Device{{UUID: "p", MIGEnabled: true}, {UUID: "new", MIGParent: "p"}}}
	h := &plugin.Health{Devices: []plugin.DeviceHealth{{UUID: "p", Health: api.DeviceHealthy}, {UUID: "new", Health: api.DeviceHealthy}}}
	old := []api.Device{{Uuid: "p"}, {Uuid: "old", MigParent: "p"}, {Uuid: "lost", MigParent: "q", Index: 1}}
	got := mergeDevices(old, inv, h)
	if len(got) != 3 || !got[0].MigEnabled || got[1].Uuid != "new" || got[1].MigParent != "p" || got[2].Uuid != "lost" || !got[2].Missing {
		t.Errorf("重新切分后旧切片应当消失，整卡掉线的切片应当保留：%+v", got)
	}
}

func TestDistPorts(t *testing.T) {
	d, _ := parsePorts("25000-25063", "")
	used := map[int]bool{}
	markDist(used, 25016)
	markDist(used, 0)
	if len(used) != distSpan {
		t.Fatalf("%d", len(used))
	}
	free := func(int) bool { return true }
	if p, err := pickDist(d, used, nil, free); err != nil || p != 25000 {
		t.Errorf("%d %v", p, err)
	}
	markDist(used, 25008) // 没有对齐的一段会挡住两段
	if p, err := pickDist(d, used, nil, free); err != nil || p != 25032 {
		t.Errorf("%d %v", p, err)
	}
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", ":0") // 与 portFree 一样监听全部地址：macOS 上只占一个地址不会冲突
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if p := l.Addr().(*net.TCPAddr).Port; distBusy(p) != p {
		t.Error("没有发现被占用的端口")
	}
}

func TestStartLock(t *testing.T) {
	a := testAgent(t)
	x, y := memberKey{"x", 0}, memberKey{"y", 0}
	unlock, _ := a.tryLock([]string{"g0", "g1"}, x)
	if unlock == nil {
		t.Fatal("空闲的卡应当能加锁")
	}
	if u, who := a.tryLock([]string{"g2", "g1"}, y); u != nil || who != x {
		t.Error("有一张卡被占用时应当失败，并说明是谁")
	}
	if u, _ := a.tryLock([]string{"g2"}, y); u == nil {
		t.Error("失败的加锁不应留下残余")
	}
	unlock()
	again, _ := a.tryLock([]string{"g0", "g1"}, y)
	unlock() // 重复释放不能影响别人
	if u, _ := a.tryLock([]string{"g0"}, x); again == nil || u != nil {
		t.Error("重复释放影响了后来的持有者")
	}
}

func TestContainerMemory(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOST_PROC", root)
	c1, c2 := strings.Repeat("a", 64), strings.Repeat("b", 64)
	write(t, filepath.Join(root, "10/cgroup"), "0::/system.slice/docker-"+c1+".scope\n")
	write(t, filepath.Join(root, "11/cgroup"), "12:devices:/docker/"+c2+"/docker/"+c1+"\n")
	write(t, filepath.Join(root, "12/cgroup"), "0::/user.slice\n")
	got := containerMemory([]plugin.ProcessMemory{{UUID: "g", PID: 10, MemoryUsed: 3}, {UUID: "g", PID: 11, MemoryUsed: 4}, {UUID: "g", PID: 12, MemoryUsed: 9}, {UUID: "g", PID: 99, MemoryUsed: 9}, {UUID: "h", Container: c2, MemoryUsed: 5}})
	if len(got) != 2 || got[c1]["g"] != 7 || got[c2]["h"] != 5 {
		t.Errorf("%v", got)
	}
}

func TestOtherMemory(t *testing.T) {
	ps := []plugin.ProcessMemory{{UUID: "g", Container: "mine", MemoryUsed: 3}, {UUID: "g", Container: "theirs", MemoryUsed: 4}, {UUID: "g", MemoryUsed: 9}, {UUID: "h", Container: "mine", MemoryUsed: 5}}
	if got := otherMemory(ps, containerMemory(ps), map[string]bool{"mine": true, "": true}); got["g"] != 13 || got["h"] != 0 {
		t.Errorf("%v", got)
	}
}

func TestOverBudget(t *testing.T) {
	a := testAgent(t)
	mk := func(id, budget string) *member {
		m, err := newMember(a, memberKey{id, 0}, &pb.DesiredMember{ReplicaId: id, Deployment: "d", Size: 1, SpecJson: toJSON(api.DeploymentSpec{Resources: api.Resources{MemoryBudget: budget}}), EngineJson: []byte("{}")})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m, alone := mk("r1", "8Gi"), mk("r2", "")
	told, now := map[string]time.Time{}, time.Now()
	for _, s := range []struct {
		m    *member
		used int64
		at   time.Duration
		want int
	}{{m, 8 << 30, 0, 0}, {m, 8236 << 20, 0, 0}, {m, 9 << 30, 0, 1}, {m, 9 << 30, 9 * time.Minute, 1}, {m, 9 << 30, 10 * time.Minute, 2}, {alone, 99 << 30, 0, 2}} {
		s.m.checkBudget(map[string]int64{"g": s.used}, told, now.Add(s.at))
		if len(a.events) != s.want {
			t.Errorf("%+v：%d 个事件", s, len(a.events))
		}
	}
	m.checkBudget(nil, told, now.Add(time.Hour)) // 没有数据就不判断
	if len(a.events) != 2 || a.events[0].Reason != "MemoryOverBudget" {
		t.Errorf("%v", a.events)
	}
}

// 部署可以给自己的模型指定镜像站和共享目录；没有指定的用节点配置。
func TestPerModelSettings(t *testing.T) {
	m, _ := testModels(t)
	var mu sync.Mutex
	dirs := map[string][]string{}
	m.shared = func(_ context.Context, ds []string, id string, _ api.ModelRef) (string, *modelManifest) {
		mu.Lock()
		defer mu.Unlock()
		dirs[id] = ds
		return "/x", &modelManifest{ModelID: id}
	}
	task := func(name string, s *api.EnvSettings) *pb.ModelTask {
		ref := api.ModelRef{Source: api.SourceHuggingFace, Id: name, Revision: "r"}
		x := &pb.ModelTask{ModelId: wire.ModelID(ref), ModelJson: toJSON(ref), Go: true}
		if s != nil {
			x.SettingsJson = toJSON(s)
		}
		return x
	}
	own := task("a/own", &api.EnvSettings{SharedDirs: []string{"/own"}, Huggingface: api.ModelSourceSettings{Endpoint: "https://mirror.own.example"}})
	plain := task("a/plain", nil)
	m.configure(&pb.Manifest{Models: []*pb.ModelTask{own, plain}}, api.EnvSettings{SharedDirs: []string{"/node"}})
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		_, a := m.path(own.ModelId)
		_, b := m.path(plain.ModelId)
		if a && b {
			break
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(dirs[own.ModelId], []string{"/own"}) || !slices.Equal(dirs[plain.ModelId], []string{"/node"}) {
		t.Errorf("配置用错了：%v", dirs)
	}
	m.h.proxy.mu.Lock()
	defer m.h.proxy.mu.Unlock()
	if !hostAllowed("mirror.own.example", m.h.proxy.cfg.hosts) {
		t.Error("部署的镜像站没有加入允许的下载域名")
	}
}

func TestTerm(t *testing.T) {
	a := testAgent(t)
	for i, c := range []struct {
		epoch, fencing uint64
		ok             bool
	}{{1, 5, true}, {1, 4, false}, {1, 0, true}, {1, 5, true}, {1, 7, true}, {1, 6, false}, {2, 1, true}, {2, 3, true}} {
		if a.st.observeTerm(c.epoch, c.fencing) != c.ok {
			t.Errorf("第 %d 步 %+v", i, c)
		}
	}
	st, err := openStore(a.d)
	if err != nil {
		t.Fatal(err)
	}
	if st.observeTerm(2, 2) {
		t.Error("重启后忘记了见过的任期")
	}
}

// instance 是一个假的控制面实例。
type instance struct {
	pb.UnimplementedNodeServiceServer
	url string
	ca  *pki.CA

	mu       sync.Mutex
	leader   bool
	fencing  uint64
	version  int64
	servers  []string
	accepted int
	drop     context.CancelFunc
}

func (i *instance) set(leader bool, fencing uint64) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.leader, i.fencing = leader, fencing
	if !leader && i.drop != nil {
		i.drop()
	}
}

func (i *instance) count() int { i.mu.Lock(); defer i.mu.Unlock(); return i.accepted }

func (i *instance) Renew(_ context.Context, _ *pb.RenewRequest) (*pb.JoinResponse, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.leader {
		return nil, status.Error(codes.Unavailable, "本实例不是主控制面")
	}
	return nil, status.Error(codes.InvalidArgument, "到了主控制面")
}

func (i *instance) Join(_ context.Context, r *pb.JoinRequest) (*pb.JoinResponse, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.leader {
		return nil, status.Error(codes.Unavailable, "本实例不是主控制面")
	}
	crt, _, err := i.ca.SignNode(r.CsrPem, r.NodeName)
	return &pb.JoinResponse{CertPem: crt, CaPem: i.ca.PEM}, err
}

func (i *instance) Connect(st grpc.BidiStreamingServer[pb.NodeMessage, pb.ControlMessage]) error {
	i.mu.Lock()
	if !i.leader {
		i.mu.Unlock()
		return status.Error(codes.Unavailable, "本实例不是主控制面")
	}
	ctx, cancel := context.WithCancel(st.Context())
	defer cancel()
	i.accepted++
	i.drop = cancel
	m := &pb.ControlMessage{Epoch: 1, FencingToken: i.fencing, Kind: &pb.ControlMessage_Manifest{Manifest: &pb.Manifest{Epoch: 1, Version: i.version, Servers: i.servers}}}
	i.mu.Unlock()
	if err := st.Send(m); err != nil {
		return err
	}
	<-ctx.Done()
	return status.Error(codes.Unavailable, "断开")
}

func newInstance(t *testing.T, ca *pki.CA) *instance {
	t.Helper()
	cert, err := ca.ServerCert([]string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	i := &instance{ca: ca, url: fmt.Sprintf("https://%s", ln.Addr())}
	s := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*cert}, ClientCAs: ca.Pool(), ClientAuth: tls.VerifyClientCertIfGiven})))
	pb.RegisterNodeServiceServer(s, i)
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(s.Stop)
	return i
}

// 主备切换：5 秒内连到新主；旧主还以为自己是主时，它的消息被拒绝。
func TestFailover(t *testing.T) {
	ca, err := pki.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	one, two := newInstance(t, ca), newInstance(t, ca)
	dead := "https://127.0.0.1:1" // 已经不存在的实例
	one.servers = []string{dead, two.url, one.url}
	two.servers = one.servers
	one.version, two.version = 1, 2
	one.set(true, 5)

	a := testAgent(t)
	csr, key, err := pki.NewCSR("n1")
	if err != nil {
		t.Fatal(err)
	}
	crt, _, err := ca.SignNode(csr, "n1")
	if err != nil {
		t.Fatal(err)
	}
	a.id = &Identity{Server: one.url, Name: "n1", Cert: string(crt), Key: string(key), CA: string(ca.PEM)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); a.connectLoop(ctx) }()
	defer func() { cancel(); <-done }()

	version := func() int64 { a.mu.Lock(); defer a.mu.Unlock(); return a.manifest.GetVersion() }
	wait := func(what string, ok func() bool) {
		t.Helper()
		start := time.Now()
		for !ok() {
			if time.Since(start) > 5*time.Second {
				t.Fatalf("5 秒内没有%s", what)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Logf("%s用了 %s", what, time.Since(start).Round(time.Millisecond))
	}
	wait("连上主控制面", func() bool { return version() == 1 })
	if err := a.renew(ctx); err == nil || !strings.Contains(err.Error(), "到了主控制面") {
		t.Errorf("续期没有找到主控制面：%v", err)
	}

	two.set(true, 6)
	one.set(false, 5)
	wait("切换到新主", func() bool { return version() == 2 })
	if err := a.renew(ctx); err == nil || !strings.Contains(err.Error(), "到了主控制面") {
		t.Errorf("切换后续期没有找到新主：%v", err)
	}
	if got := a.servers(); got[0] != two.url || !slices.Contains(got, one.url) || !slices.Contains(got, dead) {
		t.Errorf("实例列表：%v", got)
	}

	// 旧主恢复，仍以为自己是主，并带来一份“更新”的清单。
	one.mu.Lock()
	one.version = 99
	one.mu.Unlock()
	before := one.count()
	one.set(true, 5)
	two.set(false, 6)
	wait("试过旧主", func() bool { return one.count() > before })
	time.Sleep(200 * time.Millisecond)
	if version() != 2 {
		t.Fatal("执行了旧主的清单")
	}
	two.set(true, 7)
	n := two.count()
	wait("离开旧主", func() bool { return two.count() > n })
	if version() != 2 {
		t.Fatal("执行了旧主的清单")
	}
	if m, err := a.st.loadManifest(); err != nil || !slices.Equal(m.Servers, one.servers) {
		t.Errorf("实例列表没有保存：%v %v", m, err)
	}
}

// --server 写了多个地址：跳过不通的和备用的，找到主控制面加入，之后全部保留。
func TestJoinServers(t *testing.T) {
	ca, err := pki.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	standby, leader := newInstance(t, ca), newInstance(t, ca)
	leader.set(true, 1)
	a := testAgent(t)
	a.opt.Server = "https://127.0.0.1:1, " + standby.url + "/," + leader.url
	a.opt.Token, a.opt.CASHA256, a.opt.Name = "t", ca.Fingerprint(), "n1"
	start := time.Now()
	if err := a.EnsureJoined(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("跳过不可用的实例用了 %s", d)
	}
	if got := a.servers(); !slices.Equal(got, []string{"https://127.0.0.1:1", standby.url, leader.url}) {
		t.Errorf("%v", got)
	}
	a.opt.Server = "https://ok:1,http://bad"
	if err := a.join(t.Context()); err == nil || !strings.Contains(err.Error(), "http://bad") {
		t.Errorf("应当指出写错的地址：%v", err)
	}
}

// 每个阶段超时后都要说明是哪个阶段；加载和就绪两个阶段见 TestIntegrationPhaseTimeout。
func TestPhaseTimeout(t *testing.T) {
	a := testAgent(t)
	for p, limit := range phaseTimeout {
		if limit < time.Minute {
			t.Errorf("%s 的超时太短：%s", p, limit)
		}
		m := &member{a: a, key: memberKey{Replica: "r1"}}
		f := m.inPhase(t.Context(), p, catalog.SourceContainer, 10*time.Millisecond, func(c context.Context) error { <-c.Done(); return c.Err() })
		if f == nil || f.source != catalog.SourceTimeout || f.phase != p || !strings.Contains(f.lines[0], "阶段超时") {
			t.Errorf("%s：%+v", p, f)
		}
	}
}

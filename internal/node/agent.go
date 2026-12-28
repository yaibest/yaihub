// SPDX-License-Identifier: Apache-2.0

// Package node 是节点代理：连接控制面，按清单启停引擎容器，管理模型缓存，采集指标。
//
// 几条贯穿全部代码的规则：
//   - 控制面断开、节点代理重启或崩溃，都不影响正在运行的引擎容器。
//   - 状态以容器标签和数据目录为准，内存里的东西随时可以重建。
//   - 所有外部调用都有超时。
package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/types/container"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/plugin"
	"github.com/yaibest/yaihub/internal/version"
	"github.com/yaibest/yaihub/internal/wire"
)

// Options 是节点代理的启动参数。
type Options struct {
	Server, Token, CASHA256, Name string
	DataDir                       string
	Plugin                        string // 插件名或可执行文件路径
	DataAddress                   string
	MetricsListen                 string
	HelperPython, HelperDir       string
	SkipPreflight                 bool
	NoFirewall                    bool // 只用于测试
	CommTestImage                 string
	MinDiskGB                     int
	ReplicaPorts, DistPorts       string // 加入时写进节点配置；空表示用上级的
}

const (
	reconcileEvery = 2 * time.Second
	// startGrace：重启后先等控制面的最新清单，等不到再按本地保存的清单启动缺失的成员。
	startGrace    = 15 * time.Second
	watchdogLimit = 5 * time.Minute
	maxEvents     = 1000
)

// Agent 是一台节点上的节点代理。
type Agent struct {
	opt    Options
	d      dirs
	st     *store
	dk     *docker
	plug   *plugin.Runner
	models *models
	fw     *firewall
	host   *hostFS
	rules  atomic.Pointer[[]catalog.Rule] // 诊断规则：自带的，或清单里带来的
	self   string                         // 自己的容器标识
	image  string
	// dataMounted 表示数据目录按相同路径从主机挂载进来。
	dataMounted bool

	started  time.Time
	beat     atomic.Int64
	skew     atomic.Int64 // 与控制面的时间差，毫秒
	wakeCh   chan struct{}
	statusCh chan struct{}
	quit     context.CancelCauseFunc

	mu       sync.Mutex
	id       *Identity
	current  string // 最近一次连上的控制面实例
	manifest *pb.Manifest
	settings api.EnvSettings
	fresh    bool // 本次运行里已收到过控制面的清单
	applied  int64
	members  map[memberKey]*member
	orphans  map[string]string // 容器标识 → 说明
	events   []*pb.NodeEvent
	ownAddr  string // 自动选出的数据面地址
	dockerOK bool
	caFile   string

	portMu   sync.Mutex
	starting map[string]memberKey // 共享的卡 → 正在上面启动的成员，由 portMu 保护
	caching  map[string]bool      // 正被启动中的成员使用的编译缓存，由 portMu 保护
	testing  []string             // 正在做的多机通信测试的其他节点，由 mu 保护
	inv      inventoryState
	mx       metricsState
	bench    benchRuns
}

// ErrRestart 表示应当退出进程并由 Docker 重新拉起。
var ErrRestart = errors.New("节点代理需要重新启动")

// New 打开数据目录和 Docker，准备好各个模块，但还不连接控制面。
func New(o Options) (*Agent, error) {
	d := dirs{o.DataDir}
	if err := d.init(); err != nil {
		return nil, fmt.Errorf("准备数据目录失败：%w", err)
	}
	st, err := openStore(d)
	if err != nil {
		return nil, err
	}
	dk, err := newDocker()
	if err != nil {
		return nil, err
	}
	bin, err := pluginPath(o.Plugin)
	if err != nil {
		return nil, err
	}
	px, err := newProxy()
	if err != nil {
		return nil, err
	}
	a := &Agent{opt: o, d: d, st: st, dk: dk, plug: plugin.NewRunner(bin), fw: &firewall{disable: o.NoFirewall}, self: selfID(),
		started: time.Now(), wakeCh: make(chan struct{}, 1), statusCh: make(chan struct{}, 1),
		members: map[memberKey]*member{}, orphans: map[string]string{}, starting: map[string]memberKey{}, caching: map[string]bool{}, dockerOK: true, quit: func(error) {}}
	a.beat.Store(time.Now().UnixNano())
	if err := a.useRules(nil); err != nil {
		return nil, err
	}
	h := &helpers{python: o.HelperPython, dir: o.HelperDir, proxy: px, xetCache: filepath.Join(d.models(), helperHome), caFile: a.ca, maxMemory: helperMemory}
	if err := os.MkdirAll(h.xetCache, 0o700); err != nil {
		return nil, err
	}
	if a.models, err = newModels(d, h); err != nil {
		return nil, fmt.Errorf("读取模型缓存失败：%w", err)
	}
	a.models.event, a.models.changed, a.models.mounted, a.models.shared = a.event, a.statusChanged, dk.mounted, a.sharedModel
	if a.self != "" {
		if c, err := dk.inspect(context.Background(), a.self); err == nil {
			a.image = c.Config.Image
			if !c.HostConfig.NetworkMode.IsHost() {
				a.fw.blocked = errors.New("节点代理没有使用主机网络，规则不会对引擎端口生效")
			}
			a.dataMounted = slices.ContainsFunc(c.Mounts, func(m container.MountPoint) bool { return m.Source == d.root && m.Destination == d.root })
		}
	}
	a.host = &hostFS{d: dk, dataDir: o.DataDir, self: a.self, image: a.image}
	a.inv.init(st.knownDevices())
	return a, nil
}

// pluginPath 把内置插件名换成路径。
func pluginPath(p string) (string, error) {
	if strings.Contains(p, "/") {
		return p, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(exe), "yaihub-plugin-"+p), nil
}

// Close 释放子进程。引擎容器不受影响。
func (a *Agent) Close() {
	a.plug.Close()
	a.models.h.proxy.close()
}

func (a *Agent) ca() string { a.mu.Lock(); defer a.mu.Unlock(); return a.caFile }

func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (a *Agent) wake()          { poke(a.wakeCh) }
func (a *Agent) statusChanged() { poke(a.statusCh) }

// event 记录一个事件。断线期间缓存在内存里，重连后补发。
func (a *Agent) event(level api.Level, object, reason, msg string) {
	msg = a.redact(msg)
	slog.Info("事件", "level", level, "object", object, "reason", reason, "message", msg)
	a.mu.Lock()
	a.events = append(a.events, &pb.NodeEvent{UnixMs: time.Now().UnixMilli(), Level: string(level), Object: object, Reason: reason, Message: msg})
	a.events = lastN(a.events, maxEvents)
	a.mu.Unlock()
	a.statusChanged()
}

// redact 去掉文字里出现的凭据和引擎密钥。
func (a *Agent) redact(s string) string {
	a.mu.Lock()
	m := a.manifest
	a.mu.Unlock()
	if m != nil {
		for name, v := range m.Secrets {
			if len(v.Value) >= 4 {
				s = strings.ReplaceAll(s, v.Value, "<凭据 "+name+">")
			}
		}
	}
	return a.st.redactKeys(s)
}

// identity 返回当前身份的副本。
func (a *Agent) identity() Identity { a.mu.Lock(); defer a.mu.Unlock(); return *a.id }

// Run 运行到 ctx 结束，或需要重启进程时返回。
func (a *Agent) Run(ctx context.Context) error {
	ctx, a.quit = context.WithCancelCause(ctx)
	defer a.quit(nil)
	hand, err := a.beginUpgrade(ctx)
	if err != nil {
		return err
	}
	if err := a.restore(); err != nil {
		return err
	}
	a.cleanCommFiles()
	a.ownAddr = a.pickAddress()
	a.applyFirewall()
	var wg sync.WaitGroup
	for _, f := range []func(context.Context){a.reconcileLoop, a.deviceLoop, a.metricsLoop, a.serveMetrics, a.connectLoop, a.renewLoop, a.housekeeping} {
		wg.Go(func() { f(ctx) })
	}
	go a.watchdog(ctx, 10*time.Second, watchdogLimit, os.Exit)
	if hand != nil {
		wg.Go(func() { hand(ctx) })
	}
	<-ctx.Done()
	wg.Wait()
	if c := context.Cause(ctx); errors.Is(c, ErrRestart) {
		return c
	}
	return nil
}

// restore 读取上次的清单，控制面不在时也能按它恢复引擎。
func (a *Agent) restore() error {
	m, err := a.st.loadManifest()
	if err != nil {
		slog.Error("忽略损坏的本地清单，等待控制面重新下发", "err", err)
		return nil
	}
	if m != nil {
		a.useManifest(m)
	}
	return nil
}

func (a *Agent) useManifest(m *pb.Manifest) {
	var s api.EnvSettings
	if len(m.SettingsJson) > 0 {
		if err := json.Unmarshal(m.SettingsJson, &s); err != nil {
			slog.Error("清单里的节点配置无法解析，沿用旧配置", "err", err)
			a.mu.Lock()
			s = a.settings
			a.mu.Unlock()
		}
	}
	ca := a.writeCA(s.CaSecret, m.Secrets)
	a.mu.Lock()
	a.manifest, a.settings, a.caFile = m, s, ca
	a.mu.Unlock()
	a.models.configure(m, s)
	if err := a.useRules(m); err != nil { // 控制面比节点代理新时可能读不懂
		slog.Warn("清单里的诊断规则读不懂，用自带的", "err", err)
	}
}

// useRules 换成清单里带来的诊断规则。没有带，或不比自带的新，就用自带的。
func (a *Agent) useRules(m *pb.Manifest) error {
	built, err := catalog.Released()
	if err != nil {
		return err
	}
	rules, err := catalog.Builtin().Rules()
	if err != nil {
		return err
	}
	var bad error
	if len(m.GetDiagnosis()) > 0 && m.GetDiagnosisReleased() >= built.Unix() {
		var fresh []catalog.Rule
		for _, text := range m.Diagnosis {
			rs, err := catalog.ParseRules([]byte(text))
			if err != nil {
				bad = err
				break
			}
			fresh = append(fresh, rs...)
		}
		if bad == nil {
			rules = fresh
		}
	}
	a.rules.Store(&rules)
	return bad
}

// acceptManifest 处理控制面下发的清单。
func (a *Agent) acceptManifest(m *pb.Manifest) {
	a.mu.Lock()
	old := a.manifest
	a.mu.Unlock()
	if old != nil && old.Epoch == m.Epoch && m.Version < old.Version {
		slog.Warn("忽略过期的清单", "version", m.Version, "current", old.Version)
		return
	}
	if old != nil && old.Epoch != m.Epoch {
		a.event(api.LevelWarn, "", "EpochChanged", "控制面从备份恢复过：清单里没有的旧容器会保留，等管理员确认后再清理")
	}
	if err := a.st.saveManifest(m); err != nil {
		slog.Error("保存清单失败", "err", err)
	}
	a.useManifest(m)
	a.mu.Lock()
	a.fresh = true
	a.mu.Unlock()
	a.applyFirewall()
	a.wake()
}

// writeCA 把企业 CA 和系统自带的 CA 合成一个证书包。
func (a *Agent) writeCA(name string, secrets map[string]*pb.SecretValue) string {
	v := secrets[name]
	if name == "" || v == nil {
		return ""
	}
	sys, _ := os.ReadFile("/etc/ssl/certs/ca-certificates.crt")
	p := filepath.Join(a.d.root, "ca-bundle.crt")
	if err := writeFile(p, append(append(sys, '\n'), v.Value...), 0o644); err != nil {
		slog.Error("写入企业 CA 失败", "err", err)
		return ""
	}
	return p
}

func (a *Agent) portRanges(s *api.EnvSettings) (replica, dist portRange, err error) {
	if replica, err = parsePorts(s.ReplicaPorts, defaultReplicaPorts); err != nil {
		return
	}
	dist, err = parsePorts(s.DistPorts, defaultDistPorts)
	return
}

// nodePorts 返回本节点的端口区间，以及控制面分给跨节点副本的分布式端口段。
// 只看节点级的配置：防火墙按它放行，部署里另写区间会绕过防护。
func (a *Agent) nodePorts() (replica, dist portRange, assigned []int, err error) {
	a.mu.Lock()
	s := a.settings
	for _, m := range a.manifest.GetMembers() {
		if m.Size > 1 {
			assigned = append(assigned, int(m.DistPort))
		}
	}
	a.mu.Unlock()
	replica, dist, err = a.portRanges(&s)
	return
}

func (a *Agent) applyFirewall() {
	if a.opt.NoFirewall {
		return
	}
	a.mu.Lock()
	if a.manifest == nil { // 还没收到配置：不知道端口区间，也没有引擎要保护
		a.mu.Unlock()
		return
	}
	src, peers := a.manifest.GetAllowedSources(), slices.Clone(a.testing)
	for _, m := range a.manifest.GetMembers() {
		if m.Size > 1 {
			peers = append(peers, m.Peers...)
		}
	}
	s := a.settings
	a.mu.Unlock()
	r, d, err := a.portRanges(&s)
	if err != nil {
		slog.Error("端口区间不合法，防火墙使用默认区间", "err", err)
		r, d, _ = a.portRanges(&api.EnvSettings{})
	}
	want := guardedPorts{r.String(), d.String()}
	if old := a.st.guardedPorts(); old != want {
		// 规则会拦住外部对整段端口的访问，不能误伤正在用它们的程序。
		why := ""
		if busy := a.foreignPorts(r, d); len(busy) > 0 {
			why = fmt.Sprintf("端口区间 %s 里有平台以外的程序在用 %s。为避免拦住它们，没有启用这个区间，也不会启动新引擎；请在节点设置里换一段端口", portsText(r, d), listPorts(busy))
		}
		if a.fw.refuse(why) && why != "" {
			a.event(api.LevelWarn, "", "PortsInUse", why)
		}
		if why != "" {
			if old == (guardedPorts{}) {
				return
			}
			// 原来的区间继续保护，正在运行的引擎不受影响。
			r, _ = parsePorts(old.Replica, defaultReplicaPorts)
			d, _ = parsePorts(old.Dist, defaultDistPorts)
			want = old
		}
	} else {
		a.fw.refuse("")
	}
	if err := a.fw.ensure(fwRules{{r, parseSources(src)}, {d, parseSources(peers)}}); err != nil {
		slog.Error("设置主机防火墙失败", "err", err)
		return
	}
	a.st.setGuarded(want)
}

// pickAddress 选出连接控制面所用的本机地址。
func (a *Agent) pickAddress() string {
	if a.opt.DataAddress != "" {
		return a.opt.DataAddress
	}
	for _, server := range a.servers() {
		hp, _, err := serverAddr(server)
		if err != nil {
			continue
		}
		if c, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(context.Background(), "udp", hp); err == nil {
			defer func() { _ = c.Close() }()
			if u, ok := c.LocalAddr().(*net.UDPAddr); ok {
				return u.IP.String()
			}
		}
	}
	return "127.0.0.1"
}

// addresses 返回引擎监听的地址和上报给网关的地址。
// 管理员指定的地址不在本机网卡上时（例如经过地址转换），引擎监听自动选出的地址。
func (a *Agent) addresses() (bind, public string) {
	a.mu.Lock()
	own, want := a.ownAddr, ""
	if a.manifest != nil {
		want = a.manifest.DataAddress
	}
	a.mu.Unlock()
	if want == "" {
		return own, own
	}
	if localAddress(want) {
		return want, want
	}
	return own, want
}

func localAddress(s string) bool {
	ip := net.ParseIP(s)
	as, err := net.InterfaceAddrs()
	return err == nil && ip != nil && slices.ContainsFunc(as, func(x net.Addr) bool {
		n, ok := x.(*net.IPNet)
		return ok && n.IP.Equal(ip)
	})
}

// watchdog 在调和循环卡死时结束进程，由 Docker 重新拉起；引擎容器不受影响。
func (a *Agent) watchdog(ctx context.Context, every, limit time.Duration, exit func(int)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if idle := time.Since(time.Unix(0, a.beat.Load())); idle > limit {
				slog.Error("主循环没有响应，重启节点代理", "idle", idle)
				_ = pprof.Lookup("goroutine").WriteTo(os.Stderr, 1)
				exit(70)
				return
			}
		}
	}
}

// housekeeping 定期清理缓存和镜像，并确认防火墙规则还在。
func (a *Agent) housekeeping(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.applyFirewall()
			a.models.gc(ctx)
			a.gcImages(ctx)
		}
	}
}

// status 生成全部成员的状态上报。
func (a *Agent) status() *pb.StatusReport {
	a.mu.Lock()
	ms := slices.Collect(maps.Values(a.members))
	r := &pb.StatusReport{AppliedVersion: a.applied}
	a.mu.Unlock()
	for _, m := range ms {
		r.Members = append(r.Members, m.report())
	}
	slices.SortFunc(r.Members, func(x, y *pb.MemberStatus) int {
		if c := strings.Compare(x.ReplicaId, y.ReplicaId); c != 0 {
			return c
		}
		return int(x.Rank - y.Rank)
	})
	return r
}

func (a *Agent) hello() *pb.Hello {
	_, addr := a.addresses()
	a.mu.Lock()
	defer a.mu.Unlock()
	h := &pb.Hello{AgentVersion: version.Version, Protocol: wire.Protocol, DataAddress: addr, ReportsOtherMemory: true}
	if a.manifest != nil {
		h.Epoch, h.ManifestVersion = a.manifest.Epoch, a.manifest.Version
		if a.manifest.DataAddress != "" {
			h.DataAddress = a.ownAddr // 这里报告自动选出的地址；管理员指定的由控制面自己记着
		}
	}
	return h
}

// epoch 返回当前清单的纪元。
func (a *Agent) epoch() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.manifest == nil {
		return 0
	}
	return a.manifest.Epoch
}

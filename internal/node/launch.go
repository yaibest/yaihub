// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/plugin"
	"github.com/yaibest/yaihub/internal/wire"
)

// 各阶段的超时，见设计 13“启动阶段”。变量形式便于测试改短。
var phaseTimeout = map[api.Phase]time.Duration{
	api.PhaseImage: time.Hour, api.PhaseModel: 24 * time.Hour, api.PhasePreflight: time.Minute,
	api.PhaseCreate: time.Minute, api.PhaseReady: 10 * time.Minute, api.PhaseJoin: time.Minute,
}

const (
	minLoad      = 30 * time.Minute
	loadPerSec   = 100 << 20 // 估算加载超时用的最低读盘速度
	pollReady    = 500 * time.Millisecond
	pollRunning  = 2 * time.Second
	probeTimeout = 3 * time.Second
)

// engineClient 只访问本机引擎，不使用代理。
var engineClient = &http.Client{Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: probeTimeout}).DialContext, MaxIdleConnsPerHost: 1, IdleConnTimeout: time.Minute},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// inPhase 在阶段超时内执行 fn，并把错误变成失败。
func (m *member) inPhase(ctx context.Context, p api.Phase, source string, limit time.Duration, fn func(context.Context) error) *failure {
	c, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	m.set(wire.MemberStarting, p, 0, "")
	err := fn(c)
	if err == nil || ctx.Err() != nil {
		return nil
	}
	var f *failure
	if errors.As(err, &f) {
		f.phase = p
		return f
	}
	if errors.Is(c.Err(), context.DeadlineExceeded) {
		return &failure{source: catalog.SourceTimeout, phase: p, lines: []string{fmt.Sprintf("阶段超时（%s）：%v", limit, err)}}
	}
	var pe *PolicyError
	if errors.As(err, &pe) {
		return &failure{phase: p, noRetry: true, diag: &api.Diagnosis{Code: "policy_denied", Title: "违反节点的部署策略", Advice: pe.Error() + "。请换一个符合要求的配置，或请节点管理员修改数据目录里的 policy.yaml", Matched: []string{pe.Msg}}}
	}
	return &failure{source: source, phase: p, lines: strings.Split(err.Error(), "\n")}
}

// attempt 完成一次启动并一直监视到失败。ctx 结束时返回空的失败。
func (m *member) attempt(ctx context.Context, existing string, skip map[int]bool) *failure {
	began := time.Now()
	stopped := &failure{}
	if existing != "" {
		c, err := m.a.dk.inspect(ctx, existing)
		if err == nil && c.State.Running {
			return m.adopt(ctx, c, began)
		}
		// 容器在节点代理不在时退出：多半是主机或 Docker 重启过，直接重新启动一次。
	}
	if st, _ := m.a.st.member(m.key); m.grouped() && st.StartedAt != 0 {
		// 引擎已经启动过，现在不在了：不能只重启这一个成员。
		if existing != "" {
			m.mu.Lock()
			m.container = existing
			m.mu.Unlock()
		}
		return &failure{phase: api.PhaseCreate, free: true}
	}
	if err := m.removeContainers(ctx); err != nil {
		return &failure{source: catalog.SourceContainer, phase: api.PhaseCreate, lines: []string{err.Error()}}
	}
	in := launch.Input{Spec: &m.spec, Engine: &m.engine, Settings: &m.settings}
	d := m.desired()
	if f := m.inPhase(ctx, api.PhaseImage, catalog.SourceImage, phaseTimeout[api.PhaseImage], func(c context.Context) error {
		if err := m.checkPolicy(); err != nil {
			return err
		}
		return m.prepareImage(c, d.Image, &in)
	}); f != nil {
		return f
	}
	if ctx.Err() != nil {
		return stopped
	}
	if f := m.inPhase(ctx, api.PhaseModel, catalog.SourceModel, phaseTimeout[api.PhaseModel], func(c context.Context) (err error) {
		m.releaseModel()
		if in.ModelPath, err = m.prepareModel(c, m.spec.Model, "模型"); err != nil {
			return err
		}
		in.Adapters = map[string]string{}
		for _, x := range m.spec.Adapters {
			if in.Adapters[x.Name], err = m.prepareModel(c, x.Model, "LoRA 适配器 "+x.Name); err != nil {
				return fmt.Errorf("LoRA 适配器 %s：%w", x.Name, err)
			}
		}
		return nil
	}); f != nil {
		return f
	}
	if ctx.Err() != nil {
		return stopped
	}
	if f := m.inPhase(ctx, api.PhasePreflight, catalog.SourceContainer, phaseTimeout[api.PhasePreflight], func(c context.Context) error { return m.preflight(c, &in) }); f != nil {
		return f
	}
	// 多成员副本：先报告“已准备”，等控制面统一下令。
	for !m.desired().Start {
		m.set(wire.MemberPrepared, api.PhasePreflight, 1, "等待其他成员准备好")
		if m.sleep(300*time.Millisecond) != nil {
			return stopped
		}
	}
	if ctx.Err() != nil {
		return stopped
	}
	unlock, err := m.lockDevices(ctx)
	if err != nil {
		return stopped
	}
	defer unlock()
	release := func() {}
	defer func() { release() }()
	var id string
	if f := m.inPhase(ctx, api.PhaseCreate, catalog.SourceContainer, phaseTimeout[api.PhaseCreate], func(c context.Context) (err error) {
		if err = m.fitFree(c, &in); err != nil {
			return err
		}
		in.Member = m.desired()
		release = sync.OnceFunc(m.useEngineCache(&in))
		id, err = m.create(c, &in, skip)
		return err
	}); f != nil {
		return f
	}
	if ctx.Err() != nil {
		return stopped
	}
	if f := m.waitReady(ctx, id, time.Now()); f != nil || ctx.Err() != nil {
		m.dropCache = f != nil && len(in.CacheMounts) > 0
		return orStopped(f)
	}
	unlock()
	release()
	return m.serve(ctx, id, began)
}

// shared 表示这个成员与别的副本共享一张卡。
func (m *member) shared() bool { return m.spec.Resources.MemoryBudget != "" }

// lockDevices 让同一张卡上的副本依次启动：从创建容器到就绪或失败，一张卡上只有一个。
// 引擎启动时会测量剩余显存，同卡的其他进程此时变化会让它算错。
func (m *member) lockDevices(ctx context.Context) (func(), error) {
	if !m.shared() {
		return func() {}, nil
	}
	for {
		unlock, who := m.a.tryLock(m.desired().Devices, m.key)
		if unlock != nil {
			return unlock, nil
		}
		m.set(wire.MemberStarting, api.PhaseCreate, 0, "同一张卡上的副本 "+who.Replica+" 正在启动，等它就绪")
		if err := m.sleep(300 * time.Millisecond); err != nil {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
}

// tryLock 给几张卡一起加启动锁；有一张已被占用时返回占用者。
func (a *Agent) tryLock(uuids []string, k memberKey) (unlock func(), holder memberKey) {
	a.portMu.Lock()
	defer a.portMu.Unlock()
	for _, u := range uuids {
		if h, busy := a.starting[u]; busy {
			return nil, h
		}
	}
	for _, u := range uuids {
		a.starting[u] = k
	}
	return sync.OnceFunc(func() {
		a.portMu.Lock()
		defer a.portMu.Unlock()
		for _, u := range uuids {
			delete(a.starting, u)
		}
	}), memberKey{}
}

func orStopped(f *failure) *failure {
	if f == nil {
		return &failure{}
	}
	return f
}

// adopt 接管正在运行的容器，不重启它。
func (m *member) adopt(ctx context.Context, c *container.InspectResponse, began time.Time) *failure {
	slog.Info("接管已有的引擎容器", "member", m.key, "container", c.Name)
	m.mu.Lock()
	m.container = c.ID
	m.mu.Unlock()
	for _, r := range m.modelRefs() {
		if id := wire.ModelID(r); id != "" && m.a.models.hold(id) {
			m.mu.Lock()
			m.held = append(m.held, id)
			m.mu.Unlock()
		}
	}
	defer func() { m.unlock() }()
	if st, _ := m.a.st.member(m.key); st.Ready {
		m.unlock()
		return m.watch(ctx, c.ID)
	}
	if t, err := time.Parse(time.RFC3339Nano, c.State.StartedAt); err == nil {
		began = t
	}
	if f := m.waitReady(ctx, c.ID, began); f != nil || ctx.Err() != nil {
		return orStopped(f)
	}
	m.unlock()
	return m.serve(ctx, c.ID, began)
}

func (m *member) checkPolicy() error {
	p, err := loadPolicy(m.a.d.policy())
	if err != nil {
		return &PolicyError{err.Error()}
	}
	ref, err := launch.RewriteImage(m.desired().Image, m.settings.ImageRewrites)
	if err != nil {
		return err
	}
	if err := p.checkImage(ref); err != nil {
		return err
	}
	if err := p.checkRemoteCode(m.spec.TrustRemoteCode || catalog.UsesRemoteCode(&m.engine, m.spec.Args)); err != nil {
		return err
	}
	for _, r := range m.modelRefs() {
		if r.Source == api.SourceLocal {
			if err := p.checkHostPath(r.Id, m.a.opt.DataDir); err != nil {
				return err
			}
		}
	}
	return nil
}

// modelRefs 是主模型和全部 LoRA 适配器。
func (m *member) modelRefs() []api.ModelRef {
	out := []api.ModelRef{m.spec.Model}
	for _, x := range m.spec.Adapters {
		out = append(out, x.Model)
	}
	return out
}

func (m *member) prepareImage(ctx context.Context, image string, in *launch.Input) error {
	ref, err := m.a.ensureImage(ctx, image, &m.settings, func(p pullState) {
		ratio := 0.0
		if p.total > 0 {
			ratio = float64(p.done) / float64(p.total)
		}
		m.set(wire.MemberStarting, api.PhaseImage, ratio, fmt.Sprintf("正在拉取镜像：%s", p))
	})
	if err != nil {
		return err
	}
	in.Image = ref
	if !launch.HasExtras(m.spec.Extras) {
		return nil
	}
	user, err := m.a.dk.imageUser(ctx, ref)
	if err != nil {
		return err
	}
	x, err := launch.DeriveImage(ref, user, m.spec.Extras, m.settings.PipIndex)
	if err != nil {
		return &failure{source: catalog.SourceBuild, noRetry: true, lines: []string{err.Error()}}
	}
	if !m.a.dk.hasImage(ctx, x.Ref) {
		m.set(wire.MemberStarting, api.PhaseImage, 0, "正在构建派生镜像")
		log, err := m.a.dk.build(ctx, x, func(l string) {
			m.set(wire.MemberStarting, api.PhaseImage, 0, "正在构建派生镜像："+m.a.redact(l[:min(len(l), 200)]))
		})
		if err != nil {
			return &failure{source: catalog.SourceBuild, lines: append(log, err.Error())}
		}
	}
	m.a.st.touchImage(x.Ref, false, true)
	in.Image, in.Base = x.Ref, ref
	return nil
}

// prepareModel 等一个模型或适配器的缓存完整，返回它在主机上的目录，并登记使用。
func (m *member) prepareModel(ctx context.Context, ref api.ModelRef, what string) (string, error) {
	if ref.Source == api.SourceLocal {
		return ref.Id, m.a.host.exists(ctx, ref.Id)
	}
	id := wire.ModelID(ref)
	dir, err := m.a.models.acquire(ctx, id, ref, func(done, size int64, msg string) {
		p := 0.0
		if size > 0 {
			p = float64(done) / float64(size)
			if msg == "" {
				msg = fmt.Sprintf("正在下载%s：%s / %s", what, bytesText(done), bytesText(size))
			}
		}
		m.set(wire.MemberStarting, api.PhaseModel, p, msg)
	})
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	m.held = append(m.held, id)
	m.mu.Unlock()
	return dir, nil
}

func deviceFailure(format string, args ...any) error {
	return &failure{source: catalog.SourceDevice, lines: []string{fmt.Sprintf(format, args...)}}
}

// fitFree 按空闲的显存换算预算。要在占住这张卡之后量，否则会把正在启动的副本算漏。
func (m *member) fitFree(ctx context.Context, in *launch.Input) error {
	b := m.spec.Resources.MemoryBudget
	if b == "" {
		return nil
	}
	free, err := m.a.freeMemory(ctx, m.desired().Devices)
	if err != nil {
		return err
	}
	if in.MemoryFractionFree, err = launch.MemoryFraction(&m.engine, m.spec.Resources, free); err != nil {
		return &failure{diag: &api.Diagnosis{Code: "memory_busy", Title: "加速卡剩余的显存不够", Advice: fmt.Sprintf("显存预算是 %s，这张卡现在只剩 %s。请在节点页查看平台外占用，停掉占显存的程序，或调小预算。", b, bytesText(free))}}
	}
	return nil
}

// preflight 是启动前检查：加速卡、驱动、端口防护、被占用的卡。
func (m *member) preflight(ctx context.Context, in *launch.Input) error {
	if err := m.a.fw.ready(); err != nil {
		return &failure{diag: &api.Diagnosis{Code: "firewall", Title: "引擎端口没有受到保护", Advice: err.Error()}}
	}
	d := m.desired()
	if len(d.Devices) > 0 {
		for {
			err := m.checkDevices(ctx, d.Devices)
			if err == nil {
				break
			}
			var f *failure
			if errors.As(err, &f) {
				return err
			}
			// 卡还被别的副本占着或插件正在恢复：等一会儿，通常是旧副本正在停止。
			m.set(wire.MemberStarting, api.PhasePreflight, 0, err.Error())
			select {
			case <-ctx.Done():
				return err
			case <-time.After(time.Second):
			}
		}
		if r := m.engine.Requires; r != nil {
			inv, _ := m.a.inv.snapshot()
			if r.Cuda != "" && inv.MaxCuda != "" && catalog.VersionLess(inv.MaxCuda, r.Cuda) {
				return &failure{noRetry: true, diag: &api.Diagnosis{Code: "driver_mismatch", Title: "驱动不匹配", Advice: fmt.Sprintf("镜像需要 CUDA %s，本节点的驱动 %s 最高支持 %s；请升级驱动或换镜像", r.Cuda, inv.DriverVersion, inv.MaxCuda)}}
			}
		}
		var comm *plugin.Comm
		if m.grouped() {
			var err error
			if comm, err = m.a.comm(&m.settings); err != nil {
				return &failure{noRetry: true, diag: &api.Diagnosis{Code: "comm_config", Title: "多机通信的网卡配置不对", Advice: err.Error()}}
			}
		}
		a, err := m.a.plug.Allocate(ctx, d.Devices, comm)
		if err != nil {
			return err
		}
		in.Allocation = a
		in.Cpuset, in.CpusetMems = m.a.inv.cpuset(d.Devices)
		if m.shared() {
			if in.MemoryFraction, err = launch.MemoryFraction(&m.engine, m.spec.Resources, m.a.inv.memory(d.Devices)); err != nil {
				return &failure{noRetry: true, diag: &api.Diagnosis{Code: "memory_budget", Title: "显存预算不合适", Advice: err.Error()}}
			}
		}
		if len(a.CDI) > 0 {
			info, err := m.a.dk.info(ctx)
			if err != nil {
				return err
			}
			in.UseCDI = !slices.ContainsFunc(a.CDI, func(n string) bool {
				return !slices.ContainsFunc(info.DiscoveredDevices, func(x deviceInfo) bool { return x.ID == n })
			})
		}
	}
	if m.grouped() {
		if err := m.distFree(ctx, 5*time.Second); err != nil {
			return err
		}
	}
	m.a.mu.Lock()
	in.CAFile = m.a.caFile
	m.a.mu.Unlock()
	in.Epoch, in.Secrets = m.a.epoch(), m.a.secrets()
	return nil
}

// distFree 确认控制面分配的分布式端口在本机空闲。刚停掉的程序可能还没释放端口，先等一会儿。
// 端口被占时报告失败，控制面整组重来时会换一段。
func (m *member) distFree(ctx context.Context, wait time.Duration) error {
	base := int(m.desired().DistPort)
	if base == 0 {
		return &failure{noRetry: true, diag: &api.Diagnosis{Code: "bad_manifest", Title: "清单里没有分布式端口", Advice: "请升级控制面"}}
	}
	for end := time.Now().Add(wait); ; {
		busy := distBusy(base)
		if busy == 0 {
			return nil
		}
		if time.Now().After(end) || ctx.Err() != nil {
			return &failure{diag: &api.Diagnosis{Code: "dist_port_in_use", Title: fmt.Sprintf("分布式端口 %d 已被占用", busy), Advice: "平台会换一段端口整组重启。反复出现时，请停掉占用端口的程序，或在节点设置里改分布式端口区间。"}}
		}
		if err := m.sleep(500 * time.Millisecond); err != nil {
			return err
		}
	}
}

// checkDevices 确认卡都在、健康、没有被其他容器占用。
func (m *member) checkDevices(ctx context.Context, uuids []string) error {
	_, devs := m.a.inv.snapshot()
	for _, u := range uuids {
		i := slices.IndexFunc(devs, func(d api.Device) bool { return d.Uuid == u })
		if i < 0 {
			return fmt.Errorf("还没有检测到加速卡 %s", u)
		}
		if d := devs[i]; d.Missing || d.Health == api.DeviceFaulty {
			return deviceFailure("加速卡 %d 不可用：%s", d.Index, d.HealthReason)
		} else if d.MigEnabled {
			return deviceFailure("加速卡 %d 已开启 MIG，只能分配它的切片", d.Index)
		} else if d.MigParent != "" && len(uuids) > 1 {
			return deviceFailure("MIG 切片只能给单卡副本用")
		}
	}
	cs, err := m.a.dk.owned(ctx, "member")
	if err != nil {
		return err
	}
	for _, c := range cs {
		if c.State != container.StateRunning || labelKey(c.Labels) == m.key || (m.shared() && c.Labels[launch.LabelMemoryBudget] != "") {
			continue
		}
		for _, u := range strings.Split(c.Labels[wire.LabelDevices], ",") {
			if slices.Contains(uuids, u) {
				return fmt.Errorf("加速卡 %s 还被 %s 的副本 %s 占用，等它停止", u, c.Labels[wire.LabelDeployment], c.Labels[wire.LabelReplica])
			}
		}
	}
	return nil
}

func (m *member) create(ctx context.Context, in *launch.Input, skip map[int]bool) (string, error) {
	d := m.desired()
	in.Member = d
	in.Address, _ = m.a.addresses()
	_, public := m.a.addresses()
	if m.grouped() && d.Rank == 0 { // 等待其他成员期间端口可能被占；只有 0 号监听它
		if err := m.distFree(ctx, 0); err != nil {
			return "", err
		}
	}
	st, _ := m.a.st.member(m.key)
	in.EngineKey = st.EngineKey
	if err := m.allocatePorts(in, int(d.DistPort), public, skip); err != nil {
		return "", err
	}
	c, err := launch.Build(*in)
	if err != nil {
		return "", &failure{source: catalog.SourceContainer, noRetry: true, lines: []string{err.Error()}}
	}
	cmd := c.Command()
	if err := m.a.st.updateMember(m.key, func(s *memberState) { s.Command, s.StartedAt = cmd, time.Now().UnixMilli() }); err != nil {
		return "", fmt.Errorf("保存成员状态失败：%w", err)
	}
	id, err := m.a.dk.create(ctx, c.Options)
	if err != nil {
		return "", fmt.Errorf("创建容器失败：%w", err)
	}
	m.mu.Lock()
	m.container, m.stall = id, stallWatch{}
	m.mu.Unlock()
	if err := m.a.dk.start(ctx, id); err != nil {
		return id, fmt.Errorf("启动容器失败：%w", err)
	}
	return id, nil
}

// allocatePorts 选端口并立即登记，同时启动的其他副本就不会选到同一个。
func (m *member) allocatePorts(in *launch.Input, dist int, public string, skip map[int]bool) error {
	r, ds, assigned, err := m.a.nodePorts()
	if err != nil {
		return err
	}
	m.a.portMu.Lock()
	defer m.a.portMu.Unlock()
	used := m.a.st.ports(m.key)
	for _, p := range assigned {
		markDist(used, p)
	}
	if in.Port, err = pickPort(r, used, skip, portFree); err != nil {
		return err
	}
	if in.DistPort = dist; dist == 0 {
		if in.DistPort, err = pickDist(ds, used, skip, portFree); err != nil {
			return err
		}
	}
	return m.a.st.updateMember(m.key, func(s *memberState) {
		s.Port, s.DistPort, s.Bind, s.Address = in.Port, in.DistPort, in.Address, public
	})
}

// loadTimeout 估算加载权重的时间。
func (m *member) loadTimeout() time.Duration {
	if d, err := time.ParseDuration(m.spec.StartupTimeout); err == nil && d > 0 {
		return d
	}
	return max(minLoad, time.Duration(m.a.models.sizeOf(wire.ModelID(m.spec.Model))/loadPerSec)*time.Second)
}

type markers struct{ progress, loaded *regexp.Regexp }

func compileMarkers(in map[string]string) markers {
	get := func(k string) *regexp.Regexp {
		re, err := regexp.Compile(in[k])
		if in[k] == "" || err != nil {
			return nil
		}
		return re
	}
	return markers{get("progress"), get("weights_loaded")}
}

// waitReady 是“加载权重”和“就绪”两个阶段：看日志判断进度，轮询就绪地址。
func (m *member) waitReady(ctx context.Context, id string, started time.Time) *failure {
	m.set(wire.MemberStarting, api.PhaseLoad, 0, "")
	mk := compileMarkers(m.engine.ProgressMarkers)
	lctx, stopLogs := context.WithCancel(ctx)
	defer stopLogs()
	loaded := make(chan struct{}, 1)
	go func() {
		_ = m.a.dk.logs(lctx, id, "all", true, func(l logLine) bool {
			if mk.progress != nil {
				if g := mk.progress.FindStringSubmatch(l.text); len(g) > 1 {
					if p, err := strconv.ParseFloat(g[1], 64); err == nil && lctx.Err() == nil {
						m.set(wire.MemberStarting, api.PhaseLoad, min(p/100, 1), "正在加载权重")
					}
				}
			}
			if mk.loaded != nil && mk.loaded.MatchString(l.text) {
				poke(loaded)
				return false
			}
			return true
		})
	}()
	ready := phaseTimeout[api.PhaseReady]
	if r := m.engine.Ready; r != nil && r.Timeout != "" {
		if d, err := time.ParseDuration(r.Timeout); err == nil {
			ready = d
		}
	}
	phase, deadline := api.PhaseLoad, started.Add(m.loadTimeout())
	if mk.loaded == nil {
		deadline = deadline.Add(ready) // 分辨不出两个阶段，合在一起计时
	}
	t := time.NewTicker(pollReady)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-loaded:
			phase, deadline = api.PhaseReady, time.Now().Add(ready)
			m.set(wire.MemberStarting, phase, 0, "权重已加载，等待引擎就绪")
			continue
		case <-t.C:
		}
		if f := m.exited(ctx, id, phase); f != nil {
			return f
		}
		if !m.serves() || m.probeReady(ctx) { // 不对外服务的成员没有就绪地址，容器在运行就算就绪
			break
		}
		if time.Now().After(deadline) {
			f := &failure{source: catalog.SourceTimeout, phase: phase, lines: m.a.dk.tailLogs(ctx, id, diagnoseLines)}
			f.lines = append(f.lines, fmt.Sprintf("阶段超时：%s 内没有完成", time.Since(started).Round(time.Second)))
			return f
		}
	}
	stopLogs()
	return m.inPhase(ctx, api.PhaseJoin, catalog.SourceContainer, phaseTimeout[api.PhaseJoin], func(c context.Context) error {
		err := m.warmup(c)
		if err != nil {
			if f := m.exited(ctx, id, api.PhaseJoin); f != nil {
				return f
			}
		}
		return err
	})
}

// exited 在容器已经退出时返回失败，带上日志。连不上 Docker 时等它恢复。
func (m *member) exited(ctx context.Context, id string, phase api.Phase) *failure {
	lost := false
	for {
		c, err := m.a.dk.inspect(ctx, id)
		switch {
		case ctx.Err() != nil:
			return nil
		case errdefs.IsNotFound(err):
			return &failure{source: catalog.SourceContainer, phase: phase, lines: []string{"容器被平台以外的操作删除"}}
		case err != nil:
			lost = true
			if m.sleep(2*time.Second) != nil {
				return nil
			}
			continue
		case c.State.Running:
			return nil
		case lost:
			return &failure{phase: phase, free: true}
		}
		// Docker 正常重启时会先停掉容器再断开连接，稍等一下再确认。
		if c.State.ExitCode == 0 || c.State.ExitCode == 137 || c.State.ExitCode == 143 {
			if m.sleep(2*time.Second) != nil {
				return nil
			}
			if _, err := m.a.dk.info(ctx); err != nil {
				lost = true
				continue
			}
		}
		f := &failure{source: catalog.SourceContainer, phase: phase, exit: c.State.ExitCode, lines: m.a.dk.tailLogs(ctx, id, diagnoseLines)}
		if c.State.OOMKilled {
			f.lines = append(f.lines, "容器因内存超限被终止")
		}
		if c.State.Error != "" {
			f.lines = append(f.lines, c.State.Error)
		}
		f.lines = append(f.lines, fmt.Sprintf("容器已退出，退出码 %d", c.State.ExitCode))
		return f
	}
}

func (m *member) endpoint() string {
	st, _ := m.a.st.member(m.key)
	return "http://" + net.JoinHostPort(st.Bind, strconv.Itoa(st.Port))
}

func (m *member) probeReady(ctx context.Context) bool {
	p := "/health"
	if m.engine.Ready != nil && m.engine.Ready.Http != "" {
		p = m.engine.Ready.Http
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.endpoint()+p, nil)
	if err != nil {
		return false
	}
	resp, err := engineClient.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// serves 判断这个成员是否对外提供接口；多成员副本里只有部分成员提供。
func (m *member) serves() bool {
	d := m.desired()
	return d.Size <= 1 || d.Rank == 0 || m.engine.MultiNode == nil || m.engine.MultiNode.ServeFrom != "leader"
}

// warmup 发一个小请求，确认引擎真的能推理。
func (m *member) warmup(ctx context.Context) error {
	w := m.engine.Warmup
	if w == nil || w.Path == "" || !m.serves() {
		return nil
	}
	m.set(wire.MemberStarting, api.PhaseJoin, 0, "正在预热")
	st, _ := m.a.st.member(m.key)
	body, err := catalog.Vars{ServedName: m.desired().Deployment, ModelPath: launch.ModelMount}.Expand(w.Body)
	if err != nil {
		return err
	}
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoint()+w.Path, strings.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+st.EngineKey)
		resp, err := engineClient.Do(req)
		if err == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			switch {
			case resp.StatusCode < 400:
				return nil
			case resp.StatusCode < 500:
				// 例如向量模型不支持补全接口：不影响使用。
				m.a.event(api.LevelInfo, m.object(), "WarmupSkipped", fmt.Sprintf("引擎不接受预热请求（%d），已跳过", resp.StatusCode))
				return nil
			}
			err = fmt.Errorf("预热请求返回 %d：%s", resp.StatusCode, b)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("预热没有成功：%w", err)
		case <-time.After(2 * time.Second):
		}
	}
}

// serve 上报“运行中”，然后监视到容器退出。
func (m *member) serve(ctx context.Context, id string, began time.Time) *failure {
	if ctx.Err() != nil {
		return &failure{}
	}
	now := time.Now()
	cold := now.Sub(began).Seconds()
	if err := m.a.st.updateMember(m.key, func(s *memberState) {
		s.Ready, s.ReadyAt, s.ColdStart, s.Diagnosis = true, now.UnixMilli(), cold, nil
	}); err != nil {
		slog.Error("保存成员状态失败", "err", err)
	}
	slog.Info("引擎已就绪", "member", m.key, "seconds", int(cold))
	return m.watch(ctx, id)
}

func (m *member) watch(ctx context.Context, id string) *failure {
	m.mu.Lock()
	m.diag, m.scraping = nil, true
	m.mu.Unlock()
	m.set(wire.MemberRunning, "", 1, "")
	for {
		if m.sleep(pollRunning) != nil {
			return &failure{}
		}
		if f := m.exited(ctx, id, ""); f != nil {
			return f
		}
	}
}

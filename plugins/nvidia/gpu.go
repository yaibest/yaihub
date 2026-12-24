// SPDX-License-Identifier: Apache-2.0

//go:build cgo

package main

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/plugin"
)

// eventHold 是 Xid 事件影响健康结论的时长。控制面收到“故障”后会自己打上持久的标记，
// 这里不必永远记着，否则管理员处理完硬件也无法恢复。
const (
	eventHold    = 5 * time.Minute
	degradedHold = time.Hour
)

// 应用程序自身错误引起的 Xid，与硬件无关（与 NVIDIA k8s-device-plugin 的忽略列表一致）。
var appXid = map[uint64]bool{13: true, 31: true, 43: true, 45: true, 68: true, 109: true}

// 表示硬件故障的 Xid，见 NVIDIA 的 Xid 错误目录。其余未列出的按“降级”处理。
var fatalXid = map[uint64]string{
	48: "显存出现双比特 ECC 错误", 64: "显存行重映射失败", 74: "NVLink 错误", 79: "显卡从 PCIe 总线上掉线",
	95: "未能隔离的 ECC 错误", 119: "GSP 固件无响应", 120: "GSP 固件错误", 121: "C2C 链路错误", 140: "无法恢复的 ECC 错误",
}

type mark struct {
	health api.DeviceHealth
	reason string
	until  time.Time
}

type gpu struct {
	lib nvml.Interface
	now func() time.Time

	mu     sync.Mutex
	inited bool
	marks  map[string]mark
	// corrected 是上一轮的可纠正错误计数，用来判断“增多”。
	corrected map[string][2]uint64
	hotSince  map[string]time.Time
	slowSince map[string]time.Time // PCIe 代数从什么时候起偏低
}

func newGPU(lib nvml.Interface) *gpu {
	return &gpu{lib: lib, now: time.Now, marks: map[string]mark{}, corrected: map[string][2]uint64{}, hotSince: map[string]time.Time{}, slowSince: map[string]time.Time{}}
}

func ok(r nvml.Return) bool { return r == nvml.SUCCESS }

func (g *gpu) init() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inited {
		return nil
	}
	if r := g.lib.Init(); !ok(r) {
		return fmt.Errorf("NVML 初始化失败（%s）：请确认已安装显卡驱动，并且节点代理的启动命令带有 --gpus all", nvmlError(r))
	}
	g.inited = true
	return nil
}

func nvmlError(r nvml.Return) string {
	switch r {
	case nvml.ERROR_LIBRARY_NOT_FOUND:
		return "找不到驱动的 NVML 库"
	case nvml.ERROR_DRIVER_NOT_LOADED:
		return "驱动没有加载"
	case nvml.ERROR_LIB_RM_VERSION_MISMATCH:
		return "驱动版本与内核模块不一致，需要重启机器"
	}
	return fmt.Sprintf("错误码 %d", int(r))
}

type handle struct {
	nvml.Device
	uuid  string
	index int
	mig   bool // 已开启 MIG，整卡不能分配
}

// devices 列出还能访问的卡。
func (g *gpu) devices() ([]handle, error) {
	if err := g.init(); err != nil {
		return nil, err
	}
	n, r := g.lib.DeviceGetCount()
	if !ok(r) {
		return nil, fmt.Errorf("读取显卡数量失败：%s", nvmlError(r))
	}
	var out []handle
	for i := range n {
		d, r := g.lib.DeviceGetHandleByIndex(i)
		if !ok(r) {
			continue // 掉线的卡：不在列表里，由节点代理标为“检测不到”
		}
		u, r := d.GetUUID()
		if !ok(r) {
			continue
		}
		cur, _, r := d.GetMigMode()
		out = append(out, handle{d, u, i, ok(r) && cur == nvml.DEVICE_MIG_ENABLE})
	}
	return out, nil
}

func (g *gpu) Inventory() (*plugin.Inventory, error) {
	ds, err := g.devices()
	if err != nil {
		return nil, err
	}
	inv := &plugin.Inventory{Vendor: "nvidia", Devices: []plugin.Device{}}
	if v, r := g.lib.SystemGetDriverVersion(); ok(r) {
		inv.DriverVersion = v
	}
	if v, r := g.lib.SystemGetCudaDriverVersion(); ok(r) {
		inv.MaxCUDA = fmt.Sprintf("%d.%d", v/1000, v%1000/10)
	}
	var whole []handle
	var info []plugin.Device
	for _, d := range ds {
		x := plugin.Device{UUID: d.uuid, Index: d.index}
		x.Model, _ = d.GetName()
		if m, r := d.GetMemoryInfo(); ok(r) {
			x.MemoryBytes = int64(m.Total) //nolint:gosec // 显存不会超过 int64
		}
		if p, r := d.GetPciInfo(); ok(r) {
			x.PCIAddress = busID(p)
		}
		if major, minor, r := d.GetCudaComputeCapability(); ok(r) {
			x.ComputeCapability = fmt.Sprintf("%d.%d", major, minor)
		}
		// 不用 NVML 的 NUMA 编号：它只在显存本身是 NUMA 节点的平台上有值，含义也不同。
		x.NumaNode = numaFromSysfs(x.PCIAddress)
		x.MIGEnabled = d.mig
		inv.Devices = append(inv.Devices, x)
		if !d.mig { // 开启 MIG 后卡之间不能直接通信
			whole, info = append(whole, d), append(info, x)
		}
		for _, s := range instances(d) {
			y := x
			y.UUID, y.Model, y.MIGEnabled, y.MIGParent, y.MemoryBytes = s.uuid, sliceName(s, x), false, d.uuid, 0
			if m, r := s.GetMemoryInfo(); ok(r) {
				y.MemoryBytes = int64(m.Total) //nolint:gosec // 显存不会超过 int64
			}
			inv.Devices = append(inv.Devices, y)
		}
	}
	inv.Links = links(whole, info)
	var fabric *api.CheckResult
	inv.FabricManager, fabric = fabricState(ds)
	inv.Checks = append(inv.Checks, api.CheckResult{Name: "显卡驱动", Ok: len(ds) > 0, Message: fmt.Sprintf("驱动 %s，最高支持 CUDA %s，检测到 %d 张卡", inv.DriverVersion, inv.MaxCUDA, len(ds)), Fix: "用 nvidia-smi 确认能看到显卡；看不到时重新安装驱动或检查硬件"})
	if fabric != nil {
		inv.Checks = append(inv.Checks, *fabric)
	}
	inv.CommTest = commTest(len(whole))
	return inv, nil
}

func commTest(n int) *plugin.CommTest {
	if n == 0 {
		return nil
	}
	t := &plugin.CommTest{
		Image:   "", // 官方没有发布固定镜像，由管理员在设置里指定
		Pattern: `Avg bus bandwidth\s*:\s*([0-9.]+)`, Unit: "GB/s",
		Launch: []string{"sh", "-c", commLaunch}, Worker: []string{"sh", "-c", commWorker},
	}
	if n > 1 {
		t.Command = []string{"mpirun", "--allow-run-as-root", "-np", fmt.Sprint(n), "all_reduce_perf", "-b", "1G", "-e", "1G", "-g", "1"}
	}
	return t
}

func busID(p nvml.PciInfo) string {
	var b strings.Builder
	for _, c := range p.BusId {
		if c == 0 {
			break
		}
		b.WriteByte(byte(c)) //nolint:gosec // C 的 char 按原样转成字节
	}
	return b.String()
}

func links(ds []handle, info []plugin.Device) []api.DeviceLink {
	switched := make([]bool, len(ds))
	direct := map[[2]string]bool{}
	for i, d := range ds {
		for l := range nvml.NVLINK_MAX_LINKS {
			st, r := d.GetNvLinkState(l)
			if !ok(r) {
				if r == nvml.ERROR_NOT_SUPPORTED {
					break
				}
				continue
			}
			if st != nvml.FEATURE_ENABLED {
				continue
			}
			if t, r := d.GetNvLinkRemoteDeviceType(l); ok(r) && t == nvml.NVLINK_DEVICE_TYPE_SWITCH {
				switched[i] = true
			} else if p, r := d.GetNvLinkRemotePciInfo(l); ok(r) {
				direct[[2]string{info[i].PCIAddress, busID(p)}] = true
			}
		}
	}
	var out []api.DeviceLink
	for i := range ds {
		for j := range i {
			t := api.DeviceLinkType("system")
			a, b := info[i].PCIAddress, info[j].PCIAddress
			if (switched[i] && switched[j]) || direct[[2]string{a, b}] || direct[[2]string{b, a}] {
				t = "nvlink"
			} else if lv, r := ds[i].GetTopologyCommonAncestor(ds[j].Device); ok(r) {
				switch {
				case lv <= nvml.TOPOLOGY_MULTIPLE:
					t = "switch"
				case lv < nvml.TOPOLOGY_SYSTEM:
					t = "host"
				}
			} else if info[i].NumaNode == info[j].NumaNode {
				t = "host"
			}
			out = append(out, api.DeviceLink{A: ds[j].uuid, B: ds[i].uuid, Type: t})
		}
	}
	return out
}

// fabricState 从每张卡的互联注册状态判断 Fabric Manager 是否正常。没有 NVSwitch 的机器返回空。
func fabricState(ds []handle) (string, *api.CheckResult) {
	need, done := 0, 0
	for _, d := range ds {
		f, r := d.GetGpuFabricInfo()
		if !ok(r) || f.State == nvml.GPU_FABRIC_STATE_NOT_SUPPORTED {
			continue
		}
		need++
		if f.State == nvml.GPU_FABRIC_STATE_COMPLETED && f.Status == uint32(nvml.SUCCESS) {
			done++
		}
	}
	if need == 0 {
		return "", nil
	}
	c := &api.CheckResult{Name: "Fabric Manager", Ok: done == need, Message: fmt.Sprintf("%d/%d 张卡已加入 NVLink 互联", done, need), Fix: "启动并检查 nvidia-fabricmanager 服务，它的版本必须与驱动完全一致"}
	if c.Ok {
		return "running", c
	}
	return "not_ready", c
}

func (g *gpu) Health() (*plugin.Health, error) {
	ds, err := g.devices()
	if err != nil {
		return nil, err
	}
	h := &plugin.Health{Devices: []plugin.DeviceHealth{}}
	for _, d := range ds {
		st, why, alive := g.check(d)
		if !alive {
			continue
		}
		h.Devices = append(h.Devices, plugin.DeviceHealth{UUID: d.uuid, Health: st, Reason: why})
		for _, s := range instances(d) { // 切片与整卡是同一块硬件，健康结论相同
			h.Devices = append(h.Devices, plugin.DeviceHealth{UUID: s.uuid, Health: st, Reason: why})
		}
	}
	if _, c := fabricState(ds); c != nil {
		h.Checks = append(h.Checks, *c)
	}
	return h, nil
}

// check 给出一张卡的健康结论；alive 为假表示读取时已掉线。
func (g *gpu) check(d handle) (st api.DeviceHealth, why string, alive bool) {
	var bad, warn []string
	lost := false
	see := func(r nvml.Return) bool {
		if r == nvml.ERROR_GPU_IS_LOST || r == nvml.ERROR_RESET_REQUIRED {
			lost = true
		}
		return ok(r)
	}
	now := g.now()

	if n, r := d.GetTotalEccErrors(nvml.MEMORY_ERROR_TYPE_UNCORRECTED, nvml.VOLATILE_ECC); see(r) && n > 0 {
		bad = append(bad, fmt.Sprintf("%d 个不可纠正的 ECC 错误", n))
	}
	g.mu.Lock()
	if n, r := d.GetTotalEccErrors(nvml.MEMORY_ERROR_TYPE_CORRECTED, nvml.VOLATILE_ECC); see(r) {
		// 与约一小时内的基线比较：绝对值会随运行时间自然累积。
		base := g.corrected[d.uuid]
		hour := uint64(now.Unix() / 3600) //nolint:gosec // 时间戳为正
		if base[0] != hour {
			base = [2]uint64{hour, n}
			g.corrected[d.uuid] = base
		}
		if n > base[1]+100 {
			warn = append(warn, fmt.Sprintf("一小时内新增 %d 个可纠正的 ECC 错误", n-base[1]))
		}
	}
	g.mu.Unlock()
	if _, _, pending, failed, r := d.GetRemappedRows(); see(r) {
		if failed {
			bad = append(bad, "显存行重映射失败")
		} else if pending {
			warn = append(warn, "有显存行等待重映射，需要重置显卡")
		}
	}
	up, down := 0, 0
	for l := range nvml.NVLINK_MAX_LINKS {
		s, r := d.GetNvLinkState(l)
		if r == nvml.ERROR_NOT_SUPPORTED {
			break
		}
		if !ok(r) {
			continue
		}
		if s == nvml.FEATURE_ENABLED {
			up++
		} else {
			down++
		}
	}
	if up > 0 && down > 0 {
		warn = append(warn, fmt.Sprintf("%d 条 NVLink 断开", down))
	}
	if cur, r := d.GetCurrPcieLinkWidth(); see(r) {
		if m, r := d.GetMaxPcieLinkWidth(); ok(r) && cur < m {
			warn = append(warn, fmt.Sprintf("PCIe 降为 x%d（应为 x%d）", cur, m))
		}
	}
	// PCIe 速率在空闲时会自动降低以省电，只在有负载时判断。利用率是一段时间的平均值，
	// 负载刚开始或刚结束时和当前代数对不上，所以要持续一段时间才算。
	slow := ""
	if u, r := d.GetUtilizationRates(); see(r) && u.Gpu > 50 {
		if cur, r := d.GetCurrPcieLinkGeneration(); ok(r) {
			if m, r := d.GetMaxPcieLinkGeneration(); ok(r) && cur < m {
				slow = fmt.Sprintf("PCIe 降为第 %d 代（应为第 %d 代）", cur, m)
			}
		}
	}
	hot := false
	if t, r := d.GetCurrentClocksEventReasons(); see(r) {
		hot = t&(nvml.ClocksEventReasonSwThermalSlowdown|nvml.ClocksThrottleReasonHwThermalSlowdown) != 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if lasting(g.hotSince, d.uuid, hot, now) {
		warn = append(warn, "持续过热降频")
	}
	if lasting(g.slowSince, d.uuid, slow != "", now) {
		warn = append(warn, slow)
	}
	if m, seen := g.marks[d.uuid]; seen {
		switch {
		case now.After(m.until):
			delete(g.marks, d.uuid)
		case m.health == api.DeviceFaulty:
			bad = append(bad, m.reason)
		default:
			warn = append(warn, m.reason)
		}
	}
	switch {
	case lost:
		return "", "", false
	case len(bad) > 0:
		return api.DeviceFaulty, strings.Join(bad, "；"), true
	case len(warn) > 0:
		return api.DeviceDegraded, strings.Join(warn, "；"), true
	}
	return api.DeviceHealthy, "", true
}

// xid 把一次 Xid 事件记到卡上。
func (g *gpu) xid(uuid string, code uint64) {
	if appXid[code] {
		return
	}
	m := mark{api.DeviceDegraded, fmt.Sprintf("Xid %d 错误", code), g.now().Add(degradedHold)}
	if why, fatal := fatalXid[code]; fatal {
		m = mark{api.DeviceFaulty, fmt.Sprintf("Xid %d：%s", code, why), g.now().Add(eventHold)}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if old, seen := g.marks[uuid]; seen && old.health == api.DeviceFaulty && m.health != api.DeviceFaulty {
		return
	}
	g.marks[uuid] = m
}

// watch 持续等待 NVML 事件。
func (g *gpu) watch() {
	for {
		if err := g.watchOnce(); err != nil {
			log.Println("监听显卡事件：", err)
		}
		time.Sleep(30 * time.Second)
	}
}

func (g *gpu) watchOnce() error {
	ds, err := g.devices()
	if err != nil {
		return err
	}
	set, r := g.lib.EventSetCreate()
	if !ok(r) {
		return errors.New(nvmlError(r))
	}
	defer func() { _ = set.Free() }()
	const kinds = uint64(nvml.EventTypeXidCriticalError | nvml.EventTypeDoubleBitEccError)
	n := 0
	for _, d := range ds {
		// 只注册这张卡支持的事件：带上不支持的（没有 ECC 的消费级显卡），整个注册都会失败，Xid 也收不到。
		want := kinds
		if v, r := d.GetSupportedEventTypes(); ok(r) {
			want &= v
		}
		if want != 0 && ok(d.RegisterEvents(want, set)) {
			n++
		}
	}
	if n == 0 {
		return errors.New("没有支持事件的显卡")
	}
	for {
		e, r := set.Wait(5000)
		if r == nvml.ERROR_TIMEOUT {
			continue
		}
		if !ok(r) {
			return errors.New(nvmlError(r))
		}
		u, r := e.Device.GetUUID()
		if !ok(r) {
			// 掉线的卡读不出 UUID，下一轮健康检查会发现它不在了。
			continue
		}
		if e.EventType == nvml.EventTypeDoubleBitEccError {
			g.xid(u, 48)
		} else {
			g.xid(u, e.EventData)
		}
	}
}

var throttle = []struct {
	bit  uint64
	name string
}{
	{nvml.ClocksEventReasonSwPowerCap, "功耗上限"},
	{nvml.ClocksThrottleReasonHwSlowdown, "硬件降频"},
	{nvml.ClocksEventReasonSwThermalSlowdown, "软件过热降频"},
	{nvml.ClocksThrottleReasonHwThermalSlowdown, "硬件过热降频"},
	{nvml.ClocksThrottleReasonHwPowerBrakeSlowdown, "供电告警降频"},
}

// memoryUsed 返回已用显存，与 nvidia-smi 一致。旧接口把驱动保留的几百 MiB 也算作已用，只在新接口不可用时才用它。
func memoryUsed(d nvml.Device) int64 {
	if v, r := d.GetMemoryInfo_v2(); ok(r) {
		return int64(v.Used) //nolint:gosec // 显存不会超过 int64
	}
	if v, r := d.GetMemoryInfo(); ok(r) {
		return int64(v.Used) //nolint:gosec // 显存不会超过 int64
	}
	return 0
}

func (g *gpu) Metrics() (*plugin.Metrics, error) {
	ds, err := g.devices()
	if err != nil {
		return nil, err
	}
	m := &plugin.Metrics{Devices: []plugin.DeviceMetrics{}}
	for _, d := range ds {
		x := plugin.DeviceMetrics{UUID: d.uuid}
		x.MemoryUsed = memoryUsed(d)
		if v, r := d.GetUtilizationRates(); ok(r) {
			x.Utilization = float64(v.Gpu)
		}
		if v, r := d.GetTemperature(nvml.TEMPERATURE_GPU); ok(r) {
			x.Temperature = float64(v)
		}
		if v, r := d.GetPowerUsage(); ok(r) {
			x.PowerWatts = float64(v) / 1000
		}
		if v, r := d.GetClockInfo(nvml.CLOCK_SM); ok(r) {
			x.ClockMHz = float64(v)
		}
		if v, r := d.GetCurrentClocksEventReasons(); ok(r) {
			for _, t := range throttle {
				if v&t.bit != 0 {
					x.ThrottleReasons = append(x.ThrottleReasons, t.name)
				}
			}
		}
		m.Devices = append(m.Devices, x)
		ss := instances(d)
		for _, s := range ss {
			y := x
			y.UUID, y.Utilization = s.uuid, 0 // 切片没有单独的利用率
			y.MemoryUsed = memoryUsed(s)
			m.Devices = append(m.Devices, y)
			m.Processes = append(m.Processes, processes(s)...)
		}
		if !d.mig {
			m.Processes = append(m.Processes, processes(d)...)
		}
	}
	return m, nil
}

// lasting 记录一种现象从什么时候开始，持续满 2 分钟才返回 true。
func lasting(since map[string]time.Time, uuid string, on bool, now time.Time) bool {
	if !on {
		delete(since, uuid)
		return false
	}
	s, seen := since[uuid]
	if !seen {
		since[uuid] = now
	}
	return seen && now.Sub(s) >= 2*time.Minute
}

func (g *gpu) Allocate(p plugin.AllocateParams) (*plugin.Allocation, error) {
	ds, err := g.devices()
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, d := range ds {
		known[d.uuid] = !d.mig
		for _, s := range instances(d) {
			known[s.uuid] = true
		}
	}
	a := &plugin.Allocation{Request: &plugin.DriverRequest{Driver: "nvidia", Capabilities: []string{"compute", "utility"}}}
	for _, u := range p.UUIDs {
		if free, seen := known[u]; !seen {
			return nil, fmt.Errorf("检测不到显卡 %s", u)
		} else if !free {
			return nil, fmt.Errorf("显卡 %s 已开启 MIG，只能分配它的切片", u)
		}
		a.CDI = append(a.CDI, "nvidia.com/gpu="+u)
		a.Request.DeviceIDs = append(a.Request.DeviceIDs, u)
	}
	return a, a.AddComm(p.Comm)
}

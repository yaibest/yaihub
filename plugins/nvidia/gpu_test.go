// SPDX-License-Identifier: Apache-2.0

//go:build cgo

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock/dgxa100"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock/dgxh100"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock/dgxh200"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock/server"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/plugin"
)

// fill 补上模拟库没有实现的调用，默认是一台健康的 NVSwitch 机器。
func fill(t *testing.T, s *server.Server) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOST_SYS", root)
	for i, d := range s.Devices {
		m := &d.(*server.Device).Device
		addr := fmt.Sprintf("0000:%02x:00.0", 0x1a+i)
		dir := filepath.Join(root, "bus/pci/devices", addr)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "numa_node"), []byte(fmt.Sprintln(i/4)), 0o600); err != nil {
			t.Fatal(err)
		}
		m.GetPciInfoFunc = func() (nvml.PciInfo, nvml.Return) {
			var p nvml.PciInfo
			for j, c := range []byte("0000" + strings.ToUpper(addr)) {
				p.BusId[j] = int8(c)
			}
			return p, nvml.SUCCESS
		}
		m.GetNvLinkStateFunc = func(l int) (nvml.EnableState, nvml.Return) {
			if l >= 18 {
				return 0, nvml.ERROR_INVALID_ARGUMENT
			}
			return nvml.FEATURE_ENABLED, nvml.SUCCESS
		}
		m.GetNvLinkRemoteDeviceTypeFunc = func(int) (nvml.IntNvLinkDeviceType, nvml.Return) {
			return nvml.NVLINK_DEVICE_TYPE_SWITCH, nvml.SUCCESS
		}
		m.GetGpuFabricInfoFunc = func() (nvml.GpuFabricInfo, nvml.Return) {
			return nvml.GpuFabricInfo{State: nvml.GPU_FABRIC_STATE_COMPLETED}, nvml.SUCCESS
		}
		m.GetTotalEccErrorsFunc = func(nvml.MemoryErrorType, nvml.EccCounterType) (uint64, nvml.Return) { return 0, nvml.SUCCESS }
		m.GetRemappedRowsFunc = func() (int, int, bool, bool, nvml.Return) { return 0, 0, false, false, nvml.SUCCESS }
		m.GetCurrPcieLinkWidthFunc = func() (int, nvml.Return) { return 16, nvml.SUCCESS }
		m.GetMaxPcieLinkWidthFunc = func() (int, nvml.Return) { return 16, nvml.SUCCESS }
		m.GetCurrPcieLinkGenerationFunc = func() (int, nvml.Return) { return 5, nvml.SUCCESS }
		m.GetMaxPcieLinkGenerationFunc = func() (int, nvml.Return) { return 5, nvml.SUCCESS }
		m.GetUtilizationRatesFunc = func() (nvml.Utilization, nvml.Return) { return nvml.Utilization{Gpu: 90}, nvml.SUCCESS }
		m.GetCurrentClocksEventReasonsFunc = func() (uint64, nvml.Return) { return 0, nvml.SUCCESS }
		m.GetTemperatureFunc = func(nvml.TemperatureSensors) (uint32, nvml.Return) { return 55, nvml.SUCCESS }
		m.GetPowerUsageFunc = func() (uint32, nvml.Return) { return 350000, nvml.SUCCESS }
		m.GetClockInfoFunc = func(nvml.ClockType) (uint32, nvml.Return) { return 1980, nvml.SUCCESS }
		m.GetMemoryInfo_v2Func = func() (nvml.Memory_v2, nvml.Return) {
			return nvml.Memory_v2{Total: 80 << 30, Reserved: 500 << 20, Used: 3 << 30}, nvml.SUCCESS
		}
		m.GetSupportedEventTypesFunc = func() (uint64, nvml.Return) { return nvml.EventTypeAll, nvml.SUCCESS }
		m.GetComputeRunningProcessesFunc = func() ([]nvml.ProcessInfo, nvml.Return) { return nil, nvml.SUCCESS }
	}
}

func dev(s *server.Server, i int) *server.Device { return s.Devices[i].(*server.Device) }

func TestInventory(t *testing.T) {
	for _, c := range []struct {
		name    string
		s       *server.Server
		compute string
	}{{"A100", dgxa100.New(), "8.0"}, {"H100", dgxh100.New(), "9.0"}, {"H200", dgxh200.New(), "9.0"}} {
		fill(t, c.s)
		inv, err := newGPU(c.s).Inventory()
		if err != nil {
			t.Fatal(err)
		}
		if len(inv.Devices) != 8 || len(inv.Links) != 28 || inv.FabricManager != "running" || inv.DriverVersion == "" || inv.MaxCUDA == "" {
			t.Fatalf("%s：%+v", c.name, inv)
		}
		d := inv.Devices[5]
		if d.ComputeCapability != c.compute || d.NumaNode != 1 || d.MemoryBytes == 0 || d.UUID == "" || d.PCIAddress == "" {
			t.Errorf("%s：%+v", c.name, d)
		}
		for _, l := range inv.Links {
			if l.Type != "nvlink" {
				t.Errorf("NVSwitch 机器应全互联：%+v", l)
			}
		}
	}
}

func TestTopologyWithoutNVLink(t *testing.T) {
	s := dgxh100.New()
	fill(t, s)
	for i := range s.Devices {
		m := &dev(s, i).Device
		m.GetNvLinkStateFunc = func(int) (nvml.EnableState, nvml.Return) { return 0, nvml.ERROR_NOT_SUPPORTED }
		m.GetGpuFabricInfoFunc = func() (nvml.GpuFabricInfo, nvml.Return) { return nvml.GpuFabricInfo{}, nvml.ERROR_NOT_SUPPORTED }
		m.GetTopologyCommonAncestorFunc = func(o nvml.Device) (nvml.GpuTopologyLevel, nvml.Return) {
			j, _ := o.GetIndex()
			switch {
			case i/2 == j/2:
				return nvml.TOPOLOGY_SINGLE, nvml.SUCCESS
			case i/4 == j/4:
				return nvml.TOPOLOGY_NODE, nvml.SUCCESS
			}
			return nvml.TOPOLOGY_SYSTEM, nvml.SUCCESS
		}
	}
	inv, err := newGPU(s).Inventory()
	if err != nil {
		t.Fatal(err)
	}
	got := map[api.DeviceLinkType]int{}
	for _, l := range inv.Links {
		got[l.Type]++
	}
	if got["switch"] != 4 || got["host"] != 8 || got["system"] != 16 || inv.FabricManager != "" {
		t.Errorf("%v %q", got, inv.FabricManager)
	}
}

func TestHealth(t *testing.T) {
	s := dgxh100.New()
	fill(t, s)
	now := time.Now()
	g := newGPU(s)
	g.now = func() time.Time { return now }
	health := func() map[string]plugin.DeviceHealth {
		t.Helper()
		h, err := g.Health()
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]plugin.DeviceHealth{}
		for _, d := range h.Devices {
			m[d.UUID] = d
		}
		return m
	}
	for u, d := range health() {
		if d.Health != api.DeviceHealthy {
			t.Fatalf("%s 应健康：%+v", u, d)
		}
	}
	u := func(i int) string { return dev(s, i).UUID }

	dev(s, 0).GetTotalEccErrorsFunc = func(k nvml.MemoryErrorType, _ nvml.EccCounterType) (uint64, nvml.Return) {
		if k == nvml.MEMORY_ERROR_TYPE_UNCORRECTED {
			return 1, nvml.SUCCESS
		}
		return 0, nvml.SUCCESS
	}
	dev(s, 1).GetRemappedRowsFunc = func() (int, int, bool, bool, nvml.Return) { return 0, 8, false, true, nvml.SUCCESS }
	dev(s, 2).GetNvLinkStateFunc = func(l int) (nvml.EnableState, nvml.Return) {
		if l == 3 {
			return nvml.FEATURE_DISABLED, nvml.SUCCESS
		}
		return nvml.FEATURE_ENABLED, nvml.SUCCESS
	}
	dev(s, 3).GetCurrPcieLinkWidthFunc = func() (int, nvml.Return) { return 8, nvml.SUCCESS }
	dev(s, 4).GetCurrentClocksEventReasonsFunc = func() (uint64, nvml.Return) {
		return nvml.ClocksThrottleReasonHwThermalSlowdown, nvml.SUCCESS
	}
	dev(s, 5).GetTotalEccErrorsFunc = func(nvml.MemoryErrorType, nvml.EccCounterType) (uint64, nvml.Return) {
		return 0, nvml.ERROR_GPU_IS_LOST
	}
	g.xid(u(6), 79)
	g.xid(u(7), 13) // 应用错误，不影响健康
	health()        // 过热需要持续一段时间
	now = now.Add(3 * time.Minute)
	h := health()
	for i, want := range []api.DeviceHealth{api.DeviceFaulty, api.DeviceFaulty, api.DeviceDegraded, api.DeviceDegraded, api.DeviceDegraded, "", api.DeviceFaulty, api.DeviceHealthy} {
		if h[u(i)].Health != want {
			t.Errorf("第 %d 张：%+v，应为 %q", i, h[u(i)], want)
		}
	}
	now = now.Add(eventHold)
	if d := health()[u(6)]; d.Health != api.DeviceHealthy {
		t.Errorf("Xid 事件过期后应能恢复：%+v", d)
	}
}

// 负载刚起或刚停时，利用率（平均值）和 PCIe 代数（瞬时值）会短暂对不上，不能算降级。
func TestPcieGeneration(t *testing.T) {
	s := dgxh100.New()
	fill(t, s)
	now := time.Now()
	g := newGPU(s)
	g.now = func() time.Time { return now }
	d, gen := dev(s, 0), 1
	d.GetCurrPcieLinkGenerationFunc = func() (int, nvml.Return) { return gen, nvml.SUCCESS }
	for i, step := range []struct {
		gen  int
		wait time.Duration
		want api.DeviceHealth
	}{
		{1, 0, api.DeviceHealthy},
		{5, 30 * time.Second, api.DeviceHealthy},
		{1, 3 * time.Minute, api.DeviceHealthy}, // 中间恢复过，重新计时
		{1, time.Minute, api.DeviceHealthy},
		{1, time.Minute, api.DeviceDegraded},
		{5, 30 * time.Second, api.DeviceHealthy},
	} {
		gen, now = step.gen, now.Add(step.wait)
		h, err := g.Health()
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range h.Devices {
			if x.UUID == d.UUID && x.Health != step.want {
				t.Errorf("第 %d 步：%+v，应为 %q", i, x, step.want)
			}
		}
	}
}

func TestXidEvents(t *testing.T) {
	s := dgxh100.New()
	fill(t, s)
	for i := range s.Devices {
		dev(s, i).RegisterEventsFunc = func(uint64, nvml.EventSet) nvml.Return { return nvml.SUCCESS }
	}
	sent := []nvml.EventData{{Device: s.Devices[2], EventType: nvml.EventTypeXidCriticalError, EventData: 48}, {Device: s.Devices[3], EventType: nvml.EventTypeXidCriticalError, EventData: 63}}
	s.EventSetCreateFunc = func() (nvml.EventSet, nvml.Return) { return &events{list: sent}, nvml.SUCCESS }
	g := newGPU(s)
	if err := g.watchOnce(); err == nil {
		t.Fatal("事件流出错时应返回")
	}
	if g.marks[dev(s, 2).UUID].health != api.DeviceFaulty || g.marks[dev(s, 3).UUID].health != api.DeviceDegraded {
		t.Errorf("%+v", g.marks)
	}
}

// 没有 ECC 的消费级显卡：带上 ECC 事件注册会被整个拒绝，必须只注册 Xid。
func TestXidEventsWithoutECC(t *testing.T) {
	s := dgxh100.New()
	fill(t, s)
	for i := range s.Devices {
		dev(s, i).GetSupportedEventTypesFunc = func() (uint64, nvml.Return) {
			return nvml.EventTypeXidCriticalError | nvml.EventTypePState | nvml.EventTypeClock, nvml.SUCCESS
		}
		dev(s, i).RegisterEventsFunc = func(k uint64, _ nvml.EventSet) nvml.Return {
			if k != nvml.EventTypeXidCriticalError {
				return nvml.ERROR_NOT_SUPPORTED
			}
			return nvml.SUCCESS
		}
	}
	s.EventSetCreateFunc = func() (nvml.EventSet, nvml.Return) {
		return &events{list: []nvml.EventData{{Device: s.Devices[1], EventType: nvml.EventTypeXidCriticalError, EventData: 79}}}, nvml.SUCCESS
	}
	g := newGPU(s)
	_ = g.watchOnce()
	if g.marks[dev(s, 1).UUID].health != api.DeviceFaulty {
		t.Errorf("没有收到 Xid：%+v", g.marks)
	}
}

type events struct {
	nvml.EventSet
	list []nvml.EventData
}

func (e *events) Free() nvml.Return { return nvml.SUCCESS }
func (e *events) Wait(uint32) (nvml.EventData, nvml.Return) {
	if len(e.list) == 0 {
		return nvml.EventData{}, nvml.ERROR_UNKNOWN
	}
	v := e.list[0]
	e.list = e.list[1:]
	return v, nvml.SUCCESS
}

func TestMetricsAndAllocate(t *testing.T) {
	s := dgxa100.New()
	fill(t, s)
	g := newGPU(s)
	m, err := g.Metrics()
	if err != nil || len(m.Devices) != 8 || m.Devices[0].PowerWatts != 350 || m.Devices[0].Temperature != 55 {
		t.Fatalf("%v %+v", err, m)
	}
	if m.Devices[0].MemoryUsed != 3<<30 { // 不含驱动保留的部分
		t.Errorf("已用显存 %d", m.Devices[0].MemoryUsed)
	}
	dev(s, 0).GetMemoryInfo_v2Func = func() (nvml.Memory_v2, nvml.Return) {
		return nvml.Memory_v2{}, nvml.ERROR_FUNCTION_NOT_FOUND
	}
	dev(s, 0).GetMemoryInfoFunc = func() (nvml.Memory, nvml.Return) { return nvml.Memory{Used: 4 << 30}, nvml.SUCCESS }
	if m, err := g.Metrics(); err != nil || m.Devices[0].MemoryUsed != 4<<30 {
		t.Errorf("新接口不可用时应退回旧接口：%v %+v", err, m)
	}
	u := dev(s, 1).UUID
	a, err := g.Allocate(plugin.AllocateParams{UUIDs: []string{u}})
	if err != nil || len(a.CDI) != 1 || a.CDI[0] != "nvidia.com/gpu="+u || a.Request.DeviceIDs[0] != u {
		t.Fatalf("%v %+v", err, a)
	}
	if _, err := g.Allocate(plugin.AllocateParams{UUIDs: []string{"GPU-x"}}); err == nil {
		t.Error("不存在的卡不应能分配")
	}
}

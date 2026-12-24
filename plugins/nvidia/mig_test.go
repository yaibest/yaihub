// SPDX-License-Identifier: Apache-2.0

//go:build cgo

package main

import (
	"math"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock/dgxh100"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/plugin"
)

// slice 是模拟的 MIG 切片；name 为空表示旧驱动给不出名字。
func slice(uuid, name string, gi, ci uint32, mb uint64) nvml.Device {
	return &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) { return uuid, nvml.SUCCESS },
		GetNameFunc: func() (string, nvml.Return) {
			if name == "" {
				return "", nvml.ERROR_NOT_SUPPORTED
			}
			return name, nvml.SUCCESS
		},
		GetAttributesFunc: func() (nvml.DeviceAttributes, nvml.Return) {
			return nvml.DeviceAttributes{GpuInstanceSliceCount: gi, ComputeInstanceSliceCount: ci, MemorySizeMB: mb}, nvml.SUCCESS
		},
		GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
			return nvml.Memory{Total: mb << 20, Used: 1 << 30}, nvml.SUCCESS
		},
		GetMemoryInfo_v2Func: func() (nvml.Memory_v2, nvml.Return) {
			return nvml.Memory_v2{Total: mb << 20, Used: 1 << 30}, nvml.SUCCESS
		},
		GetComputeRunningProcessesFunc: func() ([]nvml.ProcessInfo, nvml.Return) {
			return []nvml.ProcessInfo{{Pid: 42, UsedGpuMemory: 1 << 30}, {Pid: 43, UsedGpuMemory: math.MaxUint64}}, nvml.SUCCESS
		},
	}
}

func TestMIG(t *testing.T) {
	s := dgxh100.New()
	fill(t, s)
	for i := range s.Devices {
		dev(s, i).GetComputeRunningProcessesFunc = func() ([]nvml.ProcessInfo, nvml.Return) {
			return []nvml.ProcessInfo{{Pid: 7, UsedGpuMemory: 5 << 30}}, nvml.SUCCESS
		}
	}
	parent := dev(s, 1)
	parent.MigMode = nvml.DEVICE_MIG_ENABLE
	list := []nvml.Device{slice("MIG-a", "NVIDIA H100 80GB HBM3 MIG 3g.40gb", 3, 3, 40448), nil, slice("MIG-b", "", 1, 1, 9984), slice("MIG-c", "", 2, 1, 20096)}
	parent.GetMaxMigDeviceCountFunc = func() (int, nvml.Return) { return 7, nvml.SUCCESS }
	parent.GetMigDeviceHandleByIndexFunc = func(i int) (nvml.Device, nvml.Return) {
		if i >= len(list) || list[i] == nil {
			return nil, nvml.ERROR_NOT_FOUND
		}
		return list[i], nvml.SUCCESS
	}
	g := newGPU(s)
	inv, err := g.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]plugin.Device{}
	for _, d := range inv.Devices {
		got[d.UUID] = d
	}
	p := got[parent.UUID]
	if len(got) != 11 || !p.MIGEnabled || len(inv.Links) != 21 {
		t.Fatalf("设备 %d 个，连接 %d 条，整卡 %+v", len(got), len(inv.Links), p)
	}
	for u, model := range map[string]string{"MIG-a": " MIG 3g.40gb", "MIG-b": " MIG 1g.10gb", "MIG-c": " MIG 1c.2g.20gb"} {
		d := got[u]
		if d.Model != p.Model+model || d.MIGParent != p.UUID || d.MIGEnabled || d.PCIAddress != p.PCIAddress || d.NumaNode != p.NumaNode || d.ComputeCapability != p.ComputeCapability || d.Index != 1 {
			t.Errorf("%s：%+v", u, d)
		}
	}
	if got["MIG-b"].MemoryBytes != 9984<<20 {
		t.Errorf("切片显存 %d", got["MIG-b"].MemoryBytes)
	}

	g.xid(parent.UUID, 79)
	h, err := g.Health()
	if err != nil {
		t.Fatal(err)
	}
	bad := 0
	for _, d := range h.Devices {
		if d.Health == api.DeviceFaulty {
			bad++
		}
	}
	if len(h.Devices) != 11 || bad != 4 {
		t.Errorf("整卡故障时切片也应故障：%d/%d", bad, len(h.Devices))
	}

	m, err := g.Metrics()
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Devices) != 11 || len(m.Processes) != 10 { // 7 张整卡各 1 个，3 个切片各 1 个
		t.Errorf("%d 条指标，%d 个进程", len(m.Devices), len(m.Processes))
	}

	a, err := g.Allocate(plugin.AllocateParams{UUIDs: []string{"MIG-a"}})
	if err != nil || a.CDI[0] != "nvidia.com/gpu=MIG-a" {
		t.Errorf("%v %+v", err, a)
	}
	if _, err := g.Allocate(plugin.AllocateParams{UUIDs: []string{parent.UUID}}); err == nil {
		t.Error("开启 MIG 的整卡不应能分配")
	}
	a, err = g.Allocate(plugin.AllocateParams{UUIDs: []string{dev(s, 0).UUID}, Comm: &plugin.Comm{Interface: "eth0"}})
	if err != nil || a.DefaultEnv["NCCL_SOCKET_IFNAME"] != "=eth0" {
		t.Errorf("%v %+v", err, a)
	}
}

// SPDX-License-Identifier: Apache-2.0

//go:build cgo

package main

import (
	"fmt"
	"math"
	"strings"

	"github.com/yaibest/yaihub/internal/plugin"
)

// instances 列出一张卡上的 MIG 切片。切片怎么切由管理员决定，这里只识别。
func instances(d handle) []handle {
	if !d.mig {
		return nil
	}
	n, r := d.GetMaxMigDeviceCount()
	if !ok(r) {
		return nil
	}
	var out []handle
	for i := range n {
		m, r := d.GetMigDeviceHandleByIndex(i)
		if !ok(r) {
			continue // 编号不连续，没有切片的位置返回“找不到”
		}
		if u, r := m.GetUUID(); ok(r) {
			out = append(out, handle{Device: m, uuid: u, index: d.index})
		}
	}
	return out
}

// sliceName 生成“父卡型号 MIG 1g.10gb”。新驱动的切片名字里已经有规格；旧驱动没有时按 NVIDIA go-nvlib 的规则算。
func sliceName(s handle, parent plugin.Device) string {
	if n, r := s.GetName(); ok(r) {
		if _, spec, found := strings.Cut(n, " MIG "); found {
			return parent.Model + " MIG " + spec
		}
	}
	a, r := s.GetAttributes()
	if !ok(r) {
		return parent.Model + " MIG"
	}
	const gb = 1 << 30
	part := float64(a.MemorySizeMB) * (1 << 20) / float64(max(parent.MemoryBytes, 1))
	size := math.Round(math.Ceil(part*8) / 8 * float64((parent.MemoryBytes+gb-1)/gb))
	spec := fmt.Sprintf("%dg.%.0fgb", a.GpuInstanceSliceCount, size)
	if a.ComputeInstanceSliceCount != a.GpuInstanceSliceCount {
		spec = fmt.Sprintf("%dc.%s", a.ComputeInstanceSliceCount, spec)
	}
	return parent.Model + " MIG " + spec
}

// processes 列出在这张卡或切片上计算的进程。
func processes(d handle) []plugin.ProcessMemory {
	ps, r := d.GetComputeRunningProcesses()
	if !ok(r) {
		return nil
	}
	var out []plugin.ProcessMemory
	for _, p := range ps {
		if p.UsedGpuMemory == math.MaxUint64 { // 驱动给不出数值
			continue
		}
		out = append(out, plugin.ProcessMemory{UUID: d.uuid, PID: int(p.Pid), MemoryUsed: int64(p.UsedGpuMemory)}) //nolint:gosec // 显存不会超过 int64
	}
	return out
}

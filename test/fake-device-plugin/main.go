// SPDX-License-Identifier: Apache-2.0

// 假设备插件：模拟任意数量、型号、拓扑的加速卡，并能注入故障。
//
// 配置来自环境变量 YAIHUB_PLUGIN_FAKE_CONFIG 指向的 JSON 文件，每次调用都重新读取，
// 所以测试运行中改文件就能注入故障。没有文件时用 YAIHUB_PLUGIN_FAKE_COUNT 等环境变量。
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/plugin"
)

// Config 描述模拟的硬件。
type Config struct {
	Count             int    `json:"count"`
	Vendor            string `json:"vendor"`
	Model             string `json:"model"`
	MemoryBytes       int64  `json:"memoryBytes"`
	ComputeCapability string `json:"computeCapability"`
	DriverVersion     string `json:"driverVersion"`
	MaxCUDA           string `json:"maxCuda"`
	// Prefix 是 UUID 前缀，默认取主机名，保证不同节点的卡不重名。
	Prefix string `json:"prefix"`
	// Topology：nvlink（默认，全互联）、switch（每 4 张一个交换芯片）、none（只有 NUMA 信息）。
	Topology string `json:"topology"`
	Numa     int    `json:"numa"`
	// CDI 为真时返回 CDI 名字 fake.com/gpu=<uuid>，需要节点上有对应的描述文件。
	CDI bool `json:"cdi"`
	// Devices 按编号注入故障。
	Devices map[string]Fault `json:"devices"`
	// Hang 列出要卡住的调用；Fail 列出要报错的调用；Crash 列出要崩溃的调用。
	Hang  []string `json:"hang"`
	Fail  []string `json:"fail"`
	Crash []string `json:"crash"`
	// Processes 原样出现在指标里，用来模拟每个进程或容器的显存；UUID 可以只写卡的编号。
	Processes []plugin.ProcessMemory `json:"processes"`
	// CommTest 原样返回，供验收测试使用。
	CommTest *plugin.CommTest `json:"commTest"`
	// Checks 是接入前检查的附加结果。
	Checks []api.CheckResult `json:"checks"`
	// FabricManager 是上报的 Fabric Manager 状态。
	FabricManager string `json:"fabricManager"`
}

// Fault 是一张卡上的故障和指标。
type Fault struct {
	XID         int     `json:"xid"`          // 任意非 0 值都视为硬件故障
	ECC         int     `json:"ecc"`          // 不可纠正的 ECC 错误数
	ECCCorrect  int     `json:"eccCorrected"` // 可纠正的 ECC 错误数，超过 100 为降级
	Missing     bool    `json:"missing"`      // 掉卡
	Degraded    string  `json:"degraded"`     // 直接指定降级原因
	Utilization float64 `json:"utilization"`
	Temperature float64 `json:"temperature"`
	// MIG 列出这张卡的切片，例如 ["1g.10gb", "3g.40gb"]；空数组表示开启了 MIG 但还没有切。
	MIG []string `json:"mig"`
}

// sliceBytes 从 1g.10gb 这样的规格里取显存大小。
func sliceBytes(spec string) int64 {
	_, size, _ := strings.Cut(spec, ".")
	n, _ := strconv.ParseInt(strings.TrimSuffix(size, "gb"), 10, 64)
	return n << 30
}

func (c *Config) slice(i, j int) string { return fmt.Sprintf("MIG-fake-%s-%d-%d", c.Prefix, i, j) }

type fake struct{}

func env(k, def string) string {
	if v := os.Getenv("YAIHUB_PLUGIN_FAKE_" + k); v != "" {
		return v
	}
	return def
}

func load() (*Config, error) {
	host, _ := os.Hostname()
	c := &Config{Vendor: "nvidia", Model: env("MODEL", "NVIDIA H100 80GB HBM3"), MemoryBytes: 80 << 30, ComputeCapability: "9.0", DriverVersion: "595.45", MaxCUDA: "13.4", Prefix: env("PREFIX", host), Topology: env("TOPOLOGY", "nvlink"), Numa: 2}
	var err error
	if c.Count, err = strconv.Atoi(env("COUNT", "8")); err != nil {
		return nil, err
	}
	if p := os.Getenv("YAIHUB_PLUGIN_FAKE_CONFIG"); p != "" {
		b, err := os.ReadFile(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err == nil {
			if err := json.Unmarshal(b, c); err != nil {
				return nil, fmt.Errorf("配置 %s 不合法：%w", p, err)
			}
		}
	}
	return c, nil
}

func (c *Config) uuid(i int) string { return fmt.Sprintf("GPU-fake-%s-%d", c.Prefix, i) }

func (c *Config) fault(i int) Fault { return c.Devices[strconv.Itoa(i)] }

func (c *Config) numa(i int) int {
	if c.Numa < 2 || c.Count < 2 {
		return 0
	}
	return i * c.Numa / c.Count
}

// inject 执行调用级的故障注入。
func inject(method string) (*Config, error) {
	c, err := load()
	if err != nil {
		return nil, err
	}
	for _, m := range c.Hang {
		if m == method {
			time.Sleep(24 * time.Hour)
		}
	}
	for _, m := range c.Crash {
		if m == method {
			os.Exit(139)
		}
	}
	for _, m := range c.Fail {
		if m == method {
			return nil, errors.New("注入的错误")
		}
	}
	return c, nil
}

func (fake) Inventory() (*plugin.Inventory, error) {
	c, err := inject(plugin.MethodInventory)
	if err != nil {
		return nil, err
	}
	inv := &plugin.Inventory{Vendor: c.Vendor, DriverVersion: c.DriverVersion, MaxCUDA: c.MaxCUDA, ToolkitVersion: "fake", FabricManager: c.FabricManager, CommTest: c.CommTest, Checks: c.Checks, Devices: []plugin.Device{}}
	for i := range c.Count {
		if c.fault(i).Missing {
			continue
		}
		d := plugin.Device{UUID: c.uuid(i), Index: i, Model: c.Model, MemoryBytes: c.MemoryBytes, PCIAddress: fmt.Sprintf("00000000:%02X:00.0", i+1), ComputeCapability: c.ComputeCapability, NumaNode: c.numa(i), MIGEnabled: c.fault(i).MIG != nil}
		inv.Devices = append(inv.Devices, d)
		for j, spec := range c.fault(i).MIG {
			s := d
			s.UUID, s.Model, s.MemoryBytes, s.MIGEnabled, s.MIGParent = c.slice(i, j), c.Model+" MIG "+spec, sliceBytes(spec), false, d.UUID
			inv.Devices = append(inv.Devices, s)
		}
		for j := range i {
			if d.MIGEnabled || c.fault(j).MIG != nil {
				continue
			}
			t := api.DeviceLinkType("host")
			switch {
			case c.Topology == "none":
				continue
			case c.Topology == "nvlink":
				t = "nvlink"
			case c.numa(i) != c.numa(j):
				t = "system"
			case i/4 == j/4:
				t = "switch"
			}
			inv.Links = append(inv.Links, api.DeviceLink{A: c.uuid(j), B: c.uuid(i), Type: t})
		}
	}
	return inv, nil
}

func (fake) Health() (*plugin.Health, error) {
	c, err := inject(plugin.MethodHealth)
	if err != nil {
		return nil, err
	}
	h := &plugin.Health{Devices: []plugin.DeviceHealth{}}
	for i := range c.Count {
		f := c.fault(i)
		if f.Missing {
			continue
		}
		d := plugin.DeviceHealth{UUID: c.uuid(i), Health: api.DeviceHealthy}
		switch {
		case f.XID != 0:
			d.Health, d.Reason = api.DeviceFaulty, fmt.Sprintf("Xid %d 错误", f.XID)
		case f.ECC != 0:
			d.Health, d.Reason = api.DeviceFaulty, fmt.Sprintf("%d 个不可纠正的 ECC 错误", f.ECC)
		case f.Degraded != "":
			d.Health, d.Reason = api.DeviceDegraded, f.Degraded
		case f.ECCCorrect > 100:
			d.Health, d.Reason = api.DeviceDegraded, "可纠正的 ECC 错误增多"
		}
		h.Devices = append(h.Devices, d)
		for j := range f.MIG {
			d.UUID = c.slice(i, j)
			h.Devices = append(h.Devices, d)
		}
	}
	return h, nil
}

func (fake) Metrics() (*plugin.Metrics, error) {
	c, err := inject(plugin.MethodMetrics)
	if err != nil {
		return nil, err
	}
	m := &plugin.Metrics{Devices: []plugin.DeviceMetrics{}}
	for i := range c.Count {
		f := c.fault(i)
		if f.Missing {
			continue
		}
		m.Devices = append(m.Devices, plugin.DeviceMetrics{UUID: c.uuid(i), MemoryUsed: c.MemoryBytes / 10, Utilization: f.Utilization, Temperature: max(f.Temperature, 40), PowerWatts: 100, ClockMHz: 1980})
		for j, spec := range f.MIG {
			m.Devices = append(m.Devices, plugin.DeviceMetrics{UUID: c.slice(i, j), MemoryUsed: sliceBytes(spec) / 10, Temperature: max(f.Temperature, 40), PowerWatts: 100, ClockMHz: 1980})
		}
	}
	for _, p := range c.Processes {
		if i, err := strconv.Atoi(p.UUID); err == nil {
			p.UUID = c.uuid(i)
		}
		m.Processes = append(m.Processes, p)
	}
	return m, nil
}

func (fake) Allocate(p plugin.AllocateParams) (*plugin.Allocation, error) {
	c, err := inject(plugin.MethodAllocate)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for i := range c.Count {
		f := c.fault(i)
		known[c.uuid(i)] = !f.Missing && f.MIG == nil
		for j := range f.MIG {
			known[c.slice(i, j)] = !f.Missing
		}
	}
	a := &plugin.Allocation{Env: map[string]string{}}
	ids := ""
	for i, u := range p.UUIDs {
		if !known[u] {
			return nil, fmt.Errorf("没有这张卡，或它已开启 MIG：%s", u)
		}
		if i > 0 {
			ids += ","
		}
		ids += u
		if c.CDI {
			a.CDI = append(a.CDI, "fake.com/gpu="+u)
		}
	}
	a.Env["FAKE_VISIBLE_DEVICES"] = ids
	return a, a.AddComm(p.Comm)
}

func main() {
	if err := plugin.Serve(fake{}, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

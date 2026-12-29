// SPDX-License-Identifier: Apache-2.0

package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/plugin"
)

var (
	healthEvery = 10 * time.Second
	hostEvery   = time.Minute
)

const (
	pluginStrike = 3 // 连续超时这么多次，视为加速卡故障
	skewWarn     = 2 * time.Second
)

type inventoryState struct {
	mu      sync.Mutex
	inv     api.Inventory
	devs    []api.Device
	images  []api.ImageEntry
	checks  []api.CheckResult
	comm    *plugin.CommTest
	ready   bool
	strikes int
	failing bool
}

func (s *inventoryState) init(known []api.Device) { s.devs = known }

func (s *inventoryState) snapshot() (api.Inventory, []api.Device) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inv, slices.Clone(s.devs)
}

// memory 返回这些卡里最小的显存；有不认识的卡时为 0。
func (s *inventoryState) memory(uuids []string) int64 {
	_, devs := s.snapshot()
	var out []int64
	for _, d := range devs {
		if slices.Contains(uuids, d.Uuid) {
			out = append(out, d.MemoryBytes)
		}
	}
	if len(out) != len(uuids) || len(out) == 0 {
		return 0
	}
	return slices.Min(out)
}

// cpuset 返回与这些卡同一 NUMA 节点的 CPU 和内存节点；卡分散在多个节点上，或机器只有一个节点时为空。
func (s *inventoryState) cpuset(uuids []string) (cpus, mems string) {
	inv, devs := s.snapshot()
	if len(inv.NumaNodes) < 2 {
		return "", ""
	}
	node := -1
	for _, d := range devs {
		if !slices.Contains(uuids, d.Uuid) {
			continue
		}
		if node >= 0 && node != d.NumaNode {
			return "", ""
		}
		node = d.NumaNode
	}
	for _, n := range inv.NumaNodes {
		if n.Id != node || n.Cpus == "" {
			continue
		}
		if n.MemoryBytes > 0 { // 有的节点只有 CPU 没有内存，绑上去容器起不来
			mems = strconv.Itoa(n.Id)
		}
		return n.Cpus, mems
	}
	return "", ""
}

// deviceLoop 盘点硬件，并持续检查加速卡健康。
func (a *Agent) deviceLoop(ctx context.Context) {
	var hostAt time.Time
	t := time.NewTicker(healthEvery)
	defer t.Stop()
	for {
		if now := time.Now(); due(hostAt, now, hostEvery, healthEvery) {
			hostAt = now
			a.scanHost(ctx)
		}
		a.scanDevices(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// scanDevices 读取设备列表和健康状态。
func (a *Agent) scanDevices(ctx context.Context) {
	inv, err := a.plug.Inventory(ctx)
	var h *plugin.Health
	if err == nil {
		h, err = a.plug.Health(ctx)
	}
	if ctx.Err() != nil {
		return
	}
	s := &a.inv
	s.mu.Lock()
	if err != nil {
		s.failing = true
		if errors.Is(err, plugin.ErrTimeout) {
			s.strikes++
		}
		strikes := s.strikes
		if strikes >= pluginStrike {
			for i := range s.devs {
				s.devs[i].Health, s.devs[i].HealthReason = api.DeviceFaulty, "设备插件连续多次没有响应，加速卡或驱动可能已卡住"
			}
		}
		s.ready = true
		s.mu.Unlock()
		msg := "设备插件出错，已重新启动它：" + err.Error()
		if strikes >= pluginStrike {
			msg = "设备插件连续 " + strconv.Itoa(strikes) + " 次没有响应，本节点的加速卡标为故障"
		}
		if strikes <= pluginStrike {
			a.event(api.LevelSerious, "", "DevicePluginFailed", msg)
		}
		return
	}
	recovered := s.failing
	s.strikes, s.failing = 0, false
	s.devs = mergeDevices(s.devs, inv, h)
	devs := slices.Clone(s.devs)
	s.inv.DriverVersion, s.inv.MaxCuda, s.inv.ToolkitVersion, s.inv.FabricManager, s.inv.DeviceLinks = inv.DriverVersion, inv.MaxCUDA, inv.ToolkitVersion, inv.FabricManager, inv.Links
	s.checks, s.comm, s.ready = append(inv.Checks, h.Checks...), inv.CommTest, true
	s.mu.Unlock()
	if recovered {
		a.event(api.LevelGood, "", "DevicePluginRecovered", "设备插件已恢复")
	}
	a.st.saveDevices(devs)
	a.statusChanged()
}

// mergeDevices 合并盘点和健康结果。以前见过、现在没有的卡标为“检测不到”。
func mergeDevices(old []api.Device, inv *plugin.Inventory, h *plugin.Health) []api.Device {
	health := map[string]plugin.DeviceHealth{}
	for _, d := range h.Devices {
		health[d.UUID] = d
	}
	seen := map[string]bool{}
	out := []api.Device{}
	for _, d := range inv.Devices {
		x := api.Device{Uuid: d.UUID, Index: d.Index, Vendor: inv.Vendor, Model: d.Model, MemoryBytes: d.MemoryBytes, PciAddress: d.PCIAddress, ComputeCapability: d.ComputeCapability, NumaNode: d.NumaNode, MigEnabled: d.MIGEnabled, MigParent: d.MIGParent}
		if r, ok := health[d.UUID]; ok {
			x.Health, x.HealthReason = r.Health, r.Reason
		} else {
			x.Health, x.HealthReason, x.Missing = api.DeviceFaulty, "已检测不到", true
		}
		seen[d.UUID] = true
		out = append(out, x)
	}
	for _, d := range old {
		if d.MigParent != "" && seen[d.MigParent] {
			continue // 整卡还在，是管理员重新切分了它
		}
		if !seen[d.Uuid] {
			d.Health, d.HealthReason, d.Missing = api.DeviceFaulty, "已检测不到", true
			out = append(out, d)
		}
	}
	slices.SortStableFunc(out, func(x, y api.Device) int { return x.Index - y.Index })
	return out
}

func (a *Agent) scanHost(ctx context.Context) {
	h := hostFacts(a.d.models())
	if info, err := a.dk.info(ctx); err == nil {
		h.DockerVersion, h.Kernel, h.Os, h.CpuCores, h.MemoryBytes = info.ServerVersion, info.KernelVersion, info.OperatingSystem, info.NCPU, info.MemTotal
	}
	id := a.identity()
	if tc, err := id.tls(); err == nil {
		if _, skew, err := probeServer(ctx, a.servers()[0], tc); err == nil {
			h.ClockSkewMs = skew.Milliseconds()
			old := time.Duration(a.skew.Swap(h.ClockSkewMs)) * time.Millisecond
			if skew.Abs() > skewWarn && old.Abs() <= skewWarn {
				a.event(api.LevelWarn, "", "ClockSkew", fmt.Sprintf("与控制面的时间相差 %.1f 秒，请检查时间同步服务", skew.Seconds()))
			}
		}
	}
	var disk struct {
		ReadMBps float64 `json:"readMBps"`
	}
	_ = readJSON(a.d.state("disk.json"), &disk)
	h.Disk.ReadMBps = disk.ReadMBps
	images := a.imageEntries(ctx)
	s := &a.inv
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.inv
	h.DriverVersion, h.MaxCuda, h.ToolkitVersion, h.FabricManager, h.DeviceLinks = o.DriverVersion, o.MaxCuda, o.ToolkitVersion, o.FabricManager, o.DeviceLinks
	s.inv, s.images = h, images
}

// hostFacts 读取不需要 Docker 的主机信息。
func hostFacts(dataDir string) api.Inventory {
	inv := api.Inventory{Arch: runtime.GOARCH, CpuCores: runtime.NumCPU(), NumaNodes: numaNodes(), Nics: nics(), Disk: api.Disk{Path: dataDir, FsType: fsType(dataDir)}}
	inv.Hostname, _ = os.Hostname()
	inv.CpuModel = procField(filepath.Join(hostProc(), "cpuinfo"), "model name")
	inv.Disk.TotalBytes, inv.Disk.FreeBytes, _ = diskUsage(dataDir)
	return inv
}

func procField(file, key string) string {
	f, err := os.Open(file)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if k, v, ok := strings.Cut(sc.Text(), ":"); ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func numaNodes() []api.NumaNode {
	dirs, _ := filepath.Glob(filepath.Join(hostSys(), "devices/system/node/node[0-9]*"))
	var out []api.NumaNode
	for _, d := range dirs {
		id, _ := strconv.Atoi(strings.TrimPrefix(filepath.Base(d), "node"))
		n := api.NumaNode{Id: id, Cpus: readTrim(filepath.Join(d, "cpulist"))}
		if f := strings.Fields(procField(filepath.Join(d, "meminfo"), fmt.Sprintf("Node %d MemTotal", id))); len(f) > 0 {
			kb, _ := strconv.ParseInt(f[0], 10, 64)
			n.MemoryBytes = kb << 10
		}
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b api.NumaNode) int { return a.Id - b.Id })
	return out
}

// linkState 读取链路状态：有 RDMA 设备时看它的端口，否则看网卡；读不到时返回空。
func linkState(rdma, nic string) api.NicLink {
	if v := readTrim(filepath.Join(rdma, "ports/1/state")); rdma != "" && v != "" { // 内核写作“4: ACTIVE”
		if strings.HasSuffix(v, " ACTIVE") {
			return api.LinkUp
		}
		return api.LinkDown
	}
	if v := readTrim(filepath.Join(nic, "operstate")); nic != "" && (v == "up" || v == "down") {
		return api.NicLink(v)
	}
	return ""
}

var virtualNIC = regexp.MustCompile(`^(lo|veth|docker|br-|cni|flannel|cali|virbr|tap|tunl|dummy)`)

// rdmaNics 补上没有对应网卡名的 RDMA 设备，例如没有配置 IPoIB 的 InfiniBand，或做了绑定的 RoCE。
func rdmaNics(have []api.Nic) []api.Nic {
	dirs, _ := filepath.Glob(filepath.Join(hostSys(), "class/infiniband/*"))
	for _, d := range dirs {
		n := api.Nic{Name: filepath.Base(d), RdmaDevice: filepath.Base(d), Type: api.Infiniband}
		if slices.ContainsFunc(have, func(x api.Nic) bool { return x.RdmaDevice == n.RdmaDevice }) {
			continue
		}
		if readTrim(filepath.Join(d, "ports/1/link_layer")) == "Ethernet" {
			n.Type = api.Roce
		}
		if v, err := strconv.Atoi(readTrim(filepath.Join(d, "device/numa_node"))); err == nil && v > 0 {
			n.NumaNode = v
		}
		n.Link = linkState(d, "")
		// 内核写作“400 Gb/sec (4X NDR)”。
		if f := strings.Fields(readTrim(filepath.Join(d, "ports/1/rate"))); len(f) > 1 {
			if v, err := strconv.ParseFloat(f[0], 64); err == nil {
				n.SpeedMbps = int(v * 1000)
			}
		}
		have = append(have, n)
	}
	return have
}

func nics() []api.Nic {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []api.Nic
	for _, i := range ifs {
		if i.Flags&net.FlagLoopback != 0 || virtualNIC.MatchString(i.Name) {
			continue
		}
		base := filepath.Join(hostSys(), "class/net", i.Name)
		n := api.Nic{Name: i.Name, Type: api.Ethernet}
		if v, err := strconv.Atoi(readTrim(filepath.Join(base, "speed"))); err == nil && v > 0 {
			n.SpeedMbps = v
		}
		if v, err := strconv.Atoi(readTrim(filepath.Join(base, "device/numa_node"))); err == nil && v > 0 {
			n.NumaNode = v
		}
		if r, _ := filepath.Glob(filepath.Join(base, "device/infiniband/*")); len(r) > 0 {
			n.RdmaDevice, n.Type = filepath.Base(r[0]), api.Roce
			n.Link = linkState(filepath.Join(hostSys(), "class/infiniband", n.RdmaDevice), base)
		} else {
			n.Link = linkState("", base)
		}
		if readTrim(filepath.Join(base, "type")) == "32" {
			n.Type = api.Infiniband
		}
		as, _ := i.Addrs()
		for _, x := range as {
			if p, ok := x.(*net.IPNet); ok && !p.IP.IsLinkLocalUnicast() {
				n.Addresses = append(n.Addresses, p.IP.String())
			}
		}
		if len(n.Addresses) > 0 || n.RdmaDevice != "" {
			out = append(out, n)
		}
	}
	return rdmaNics(out)
}

// fsType 从挂载表找出目录所在的文件系统类型。
func fsType(dir string) string {
	b := readTrim("/proc/self/mountinfo")
	best, typ := "", ""
	for _, l := range strings.Split(b, "\n") {
		left, right, ok := strings.Cut(l, " - ")
		f, r := strings.Fields(left), strings.Fields(right)
		if !ok || len(f) < 5 || len(r) < 1 {
			continue
		}
		if mp := f[4]; (mp == "/" || dir == mp || strings.HasPrefix(dir, mp+"/")) && len(mp) >= len(best) {
			best, typ = mp, r[0]
		}
	}
	return typ
}

// inventoryReport 生成盘点上报；还没有第一次结果时返回假。
func (a *Agent) inventoryReport() (*pb.InventoryReport, bool) {
	inv, devs := a.inv.snapshot()
	a.inv.mu.Lock()
	ready, images := a.inv.ready && inv.Hostname != "", a.inv.images
	a.inv.mu.Unlock()
	if !ready {
		return nil, false
	}
	a.mu.Lock()
	own := a.ownAddr
	a.mu.Unlock()
	if images == nil {
		images = []api.ImageEntry{}
	}
	if devs == nil {
		devs = []api.Device{}
	}
	return &pb.InventoryReport{InventoryJson: toJSON(inv), DevicesJson: toJSON(devs), ImagesJson: toJSON(images), DataAddress: own}, true
}

// sameInventory 忽略不断变化的可用空间和时间差，它们随定期上报更新即可。
func sameInventory(a, b *pb.InventoryReport) bool {
	if a == nil || b == nil {
		return false
	}
	strip := func(r *pb.InventoryReport) string {
		var v api.Inventory
		if err := json.Unmarshal(r.InventoryJson, &v); err != nil {
			slog.Error("盘点数据无法解析", "err", err)
		}
		v.ClockSkewMs, v.Disk.FreeBytes = 0, 0
		return string(toJSON(v)) + string(r.DevicesJson) + string(r.ImagesJson) + r.DataAddress
	}
	return strip(a) == strip(b)
}

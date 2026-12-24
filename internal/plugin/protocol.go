// SPDX-License-Identifier: Apache-2.0

// Package plugin 定义设备插件接口，并负责在节点代理里运行插件进程。
//
// 插件是独立进程：从标准输入逐行读请求，向标准输出逐行写响应，每行一个 JSON。
// 接口说明见 docs/design/plugin-api.md。兼容规则：只增加字段，不修改已有字段。
package plugin

import (
	"encoding/json"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// Version 是接口版本。
const Version = 1

// 四个调用。
const (
	MethodInventory = "inventory"
	MethodHealth    = "health"
	MethodMetrics   = "metrics"
	MethodAllocate  = "allocate"
)

// Request 是一行请求。
type Request struct {
	ID      uint64          `json:"id"`
	Version int             `json:"version"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response 是一行响应；Error 非空表示调用失败。
type Response struct {
	ID     uint64          `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// Device 是盘点到的一张加速卡。
type Device struct {
	UUID              string `json:"uuid"`
	Index             int    `json:"index"`
	Model             string `json:"model"`
	MemoryBytes       int64  `json:"memoryBytes"`
	PCIAddress        string `json:"pciAddress,omitempty"`
	ComputeCapability string `json:"computeCapability,omitempty"`
	NumaNode          int    `json:"numaNode"`
	// MIGEnabled 表示这张卡已切分，整卡不能再分配。
	MIGEnabled bool `json:"migEnabled,omitempty"`
	// MIGParent 是切片所在整卡的 UUID；不是切片时为空。
	MIGParent string `json:"migParent,omitempty"`
}

// Inventory 是盘点结果。
type Inventory struct {
	Vendor         string           `json:"vendor"`
	DriverVersion  string           `json:"driverVersion,omitempty"`
	MaxCUDA        string           `json:"maxCuda,omitempty"`
	ToolkitVersion string           `json:"toolkitVersion,omitempty"`
	FabricManager  string           `json:"fabricManager,omitempty"`
	Devices        []Device         `json:"devices"`
	Links          []api.DeviceLink `json:"links,omitempty"`
	// Checks 是厂商相关的接入前检查，由插件给出结论和修复办法。
	Checks []api.CheckResult `json:"checks,omitempty"`
	// CommTest 描述单机多卡通信测试；没有时验收跳过这一项。
	CommTest *CommTest `json:"commTest,omitempty"`
}

// CommTest 是用容器执行的多卡通信测试。
type CommTest struct {
	Image   string   `json:"image"`
	Command []string `json:"command"`
	// Pattern 是带一个捕获组的正则，从输出里取带宽。
	Pattern string `json:"pattern"`
	Unit    string `json:"unit"`
	// Launch 和 Worker 用于多机测试：0 号节点执行 Launch，其余节点执行 Worker；都为空表示不支持。
	// 容器里能用的文件和环境变量见 docs/design/plugin-api.md。
	Launch []string `json:"launch,omitempty"`
	Worker []string `json:"worker,omitempty"`
}

// DeviceHealth 是一张卡的健康结论。判断规则属于厂商知识，由插件负责。
type DeviceHealth struct {
	UUID   string           `json:"uuid"`
	Health api.DeviceHealth `json:"health"`
	Reason string           `json:"reason,omitempty"`
}

// Health 是健康检查结果。没有列出的卡视为掉线。
type Health struct {
	Devices []DeviceHealth `json:"devices"`
	// Checks 是节点级的检查，例如互联管理服务是否正常。
	Checks []api.CheckResult `json:"checks,omitempty"`
}

// DeviceMetrics 是一张卡的实时指标。
type DeviceMetrics struct {
	UUID            string   `json:"uuid"`
	MemoryUsed      int64    `json:"memoryUsed"`
	Utilization     float64  `json:"utilization"`
	Temperature     float64  `json:"temperature"`
	PowerWatts      float64  `json:"powerWatts"`
	ClockMHz        float64  `json:"clockMhz"`
	ThrottleReasons []string `json:"throttleReasons,omitempty"`
}

// ProcessMemory 是一个进程或一个容器在一张卡上占用的显存。PID 是主机上的进程号，与 Container 填一个即可。
type ProcessMemory struct {
	UUID       string `json:"uuid"`
	PID        int    `json:"pid,omitempty"`
	Container  string `json:"container,omitempty"`
	MemoryUsed int64  `json:"memoryUsed"`
}

// Metrics 是指标结果。
type Metrics struct {
	Devices []DeviceMetrics `json:"devices"`
	// Processes 用来核对共享一张卡的副本有没有超出显存预算；读不到时不返回，节点代理不做判断。
	Processes []ProcessMemory `json:"processes,omitempty"`
}

// AllocateParams 指定要注入容器的卡。
type AllocateParams struct {
	UUIDs []string `json:"uuids"`
	// Comm 只在跨节点副本和多机通信测试时有值。
	Comm *Comm `json:"comm,omitempty"`
}

// Allocation 说明怎么把卡交给容器。优先返回 CDI 名字；厂商没有 CDI 描述时返回设备文件、挂载和环境变量。
type Allocation struct {
	CDI []string `json:"cdi,omitempty"`
	// Request 是 Docker 设备驱动的请求方式（相当于 --gpus），只在 Docker 没有这些 CDI 设备时使用。
	Request *DriverRequest    `json:"request,omitempty"`
	Devices []DeviceFile      `json:"devices,omitempty"`
	Mounts  []Mount           `json:"mounts,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	// DefaultEnv 是可以被环境配置和部署覆盖的环境变量，例如通信库的参数。
	DefaultEnv map[string]string `json:"defaultEnv,omitempty"`
}

// DriverRequest 对应 Docker 的 DeviceRequest。
type DriverRequest struct {
	Driver       string   `json:"driver"`
	DeviceIDs    []string `json:"deviceIds"`
	Capabilities []string `json:"capabilities"`
}

// DeviceFile 是要映射进容器的设备文件。
type DeviceFile struct {
	Host      string `json:"host"`
	Container string `json:"container,omitempty"`
}

// Mount 是只读挂载。
type Mount struct {
	Host      string `json:"host"`
	Container string `json:"container"`
}

// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Comm 是跨节点副本的通信要求，由节点代理按节点设置给出。单节点副本没有。
type Comm struct {
	// Interface 是多机通信使用的网卡名。
	Interface string `json:"interface"`
	RDMA      bool   `json:"rdma"`
	// RDMADevices 是指定的 RDMA 设备名；空表示由通信库自己选。
	RDMADevices []string `json:"rdmaDevices,omitempty"`
	GIDIndex    *int     `json:"gidIndex,omitempty"`
}

// NCCLEnv 生成使用 NCCL 的厂商所需的环境变量。含义见 NCCL 文档的 Environment Variables 一章和 PyTorch 的分布式通信文档。
func NCCLEnv(c *Comm) map[string]string {
	if c == nil {
		return nil
	}
	env := map[string]string{}
	if c.Interface != "" {
		// NCCL 默认按前缀匹配，“=”表示名字完全相同；Gloo 没有这种写法。
		env["NCCL_SOCKET_IFNAME"], env["GLOO_SOCKET_IFNAME"] = "="+c.Interface, c.Interface
	}
	if !c.RDMA {
		env["NCCL_IB_DISABLE"] = "1"
		return env
	}
	env["NCCL_IB_DISABLE"] = "0"
	if len(c.RDMADevices) > 0 {
		env["NCCL_IB_HCA"] = "=" + strings.Join(c.RDMADevices, ",")
	}
	if c.GIDIndex != nil {
		env["NCCL_IB_GID_INDEX"] = strconv.Itoa(*c.GIDIndex)
	}
	return env
}

func hostSys() string {
	if p := os.Getenv("HOST_SYS"); p != "" {
		return p
	}
	if _, err := os.Stat("/host/sys"); err == nil { // 节点代理容器里挂载的主机目录
		return "/host/sys"
	}
	return "/sys"
}

// RDMAFiles 列出使用这些 RDMA 设备要映射进容器的设备文件；names 为空表示全部。
// 插件看不到主机的 /dev，所以从 /sys 推出文件名。
func RDMAFiles(names []string) ([]DeviceFile, error) {
	dirs, _ := filepath.Glob(filepath.Join(hostSys(), "class/infiniband_verbs/uverbs*"))
	found := map[string]string{}
	for _, d := range dirs {
		if b, err := os.ReadFile(filepath.Join(d, "ibdev")); err == nil {
			found[strings.TrimSpace(string(b))] = filepath.Base(d)
		}
	}
	if len(names) == 0 {
		names = slices.Sorted(maps.Keys(found))
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("没有找到 RDMA 设备；请确认网卡驱动已加载，并且加载了 ib_uverbs 内核模块")
	}
	out := []DeviceFile{{Host: "/dev/infiniband/rdma_cm"}}
	if _, err := os.Stat(filepath.Join(hostSys(), "class/misc/rdma_cm")); err != nil {
		out = nil // 没有加载 rdma_cm 模块；NCCL 不依赖它
	}
	for _, n := range names {
		n, _, _ = strings.Cut(n, ":") // 去掉端口号
		f, ok := found[n]
		if !ok {
			return nil, fmt.Errorf("没有 RDMA 设备 %s，本节点有：%s", n, strings.Join(slices.Sorted(maps.Keys(found)), "、"))
		}
		out = append(out, DeviceFile{Host: "/dev/infiniband/" + f})
	}
	return out, nil
}

// AddComm 按通信要求补上 NCCL 的环境变量和 RDMA 设备文件，供使用 NCCL 的插件调用。
func (a *Allocation) AddComm(c *Comm) error {
	if c == nil {
		return nil
	}
	a.DefaultEnv = NCCLEnv(c)
	if !c.RDMA {
		return nil
	}
	fs, err := RDMAFiles(c.RDMADevices)
	a.Devices = append(a.Devices, fs...)
	return err
}

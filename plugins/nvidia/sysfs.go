// SPDX-License-Identifier: Apache-2.0

//go:build cgo

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// numaFromSysfs 从内核读取显卡所在的 NUMA 节点。单路机器上内核给出 -1，按 0 处理。
func numaFromSysfs(pci string) int {
	root := os.Getenv("HOST_SYS")
	if root == "" {
		root = "/sys"
	}
	addr := strings.ToLower(pci)
	// NVML 的域是 8 位，内核用 4 位。
	if i := strings.IndexByte(addr, ':'); i == 8 {
		addr = addr[4:]
	}
	b, err := os.ReadFile(filepath.Join(root, "bus/pci/devices", filepath.Base(addr), "numa_node"))
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

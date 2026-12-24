// SPDX-License-Identifier: Apache-2.0

//go:build cgo

// NVIDIA 设备插件，基于 NVML。需要 cgo：NVML 是由驱动提供的 C 库，运行时加载。
package main

import (
	"fmt"
	"os"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/yaibest/yaihub/internal/plugin"
)

func main() {
	g := newGPU(nvml.New())
	go g.watch()
	if err := plugin.Serve(g, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

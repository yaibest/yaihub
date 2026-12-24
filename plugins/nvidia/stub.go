// SPDX-License-Identifier: Apache-2.0

//go:build !cgo

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "这个 NVIDIA 设备插件编译时没有启用 cgo，不能使用；请用 CGO_ENABLED=1 重新构建")
	os.Exit(1)
}

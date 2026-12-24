// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package gateway

import "syscall"

// limitUnacked 只在 Linux 上有效；其他系统只用于开发。
func limitUnacked(_, _ string, _ syscall.RawConn) error { return nil }

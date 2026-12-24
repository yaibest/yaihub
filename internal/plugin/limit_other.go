// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package plugin

// limitMemory 只在 Linux 上生效。
func limitMemory(int, uint64) error { return nil }

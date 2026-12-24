// SPDX-License-Identifier: Apache-2.0

package node

import (
	"os"

	"golang.org/x/sys/unix"
)

// dropCache 让内核丢掉这个文件的页缓存，之后的读取才是真的读盘。
func dropCache(f *os.File) { _ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED) }

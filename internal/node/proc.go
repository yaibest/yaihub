// SPDX-License-Identifier: Apache-2.0

package node

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// 主机的 /proc 和 /sys。节点代理容器里挂在 /host 下，直接在主机上运行时用原路径。
func hostProc() string { return hostDir("/host/proc", "/proc", "HOST_PROC") }
func hostSys() string  { return hostDir("/host/sys", "/sys", "HOST_SYS") }

func hostDir(mounted, native, env string) string {
	if v := os.Getenv(env); v != "" {
		return v
	}
	if st, err := os.Stat(mounted); err == nil && st.IsDir() {
		return mounted
	}
	return native
}

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// groupRSS 汇总一个进程组占用的内存。不支持 /proc 的系统返回 0。
func groupRSS(pgid int) int64 {
	dirs, _ := filepath.Glob("/proc/[0-9]*/stat")
	var total int64
	for _, d := range dirs {
		s := readTrim(d)
		i := strings.LastIndexByte(s, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(s[i+1:]) // f[0] 是状态，f[2] 是进程组，f[21] 是常驻页数
		if len(f) < 22 || f[2] != strconv.Itoa(pgid) {
			continue
		}
		n, _ := strconv.ParseInt(f[21], 10, 64)
		total += n * int64(os.Getpagesize())
	}
	return total
}

// diskUsage 返回目录所在文件系统的总量和可用空间。
func diskUsage(dir string) (total, free int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	bs := int64(st.Bsize)                                    //nolint:unconvert,nolintlint // 各平台类型不同
	return int64(st.Blocks) * bs, int64(st.Bavail) * bs, nil //nolint:gosec // 容量不会超过 int64
}

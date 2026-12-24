// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// limitMemory 限制子进程自己分配的内存。超过时子进程分配失败而退出，由调用方重新启动；
// 整个容器内存不够时，系统也先终止子进程，不动节点代理。
func limitMemory(pid int, limit uint64) error {
	if err := os.WriteFile("/proc/"+strconv.Itoa(pid)+"/oom_score_adj", []byte("500"), 0o600); err != nil {
		return err
	}
	return unix.Prlimit(pid, unix.RLIMIT_DATA, &unix.Rlimit{Cur: limit, Max: limit}, nil)
}

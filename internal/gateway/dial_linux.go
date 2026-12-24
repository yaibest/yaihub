// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// unackedLimit 是发出的数据多久没有被对端确认就断开。有数据没确认时，保活探测不工作，要靠它。
const unackedLimit = 15 * time.Second

func limitUnacked(_, _ string, c syscall.RawConn) error {
	var err error
	if e := c.Control(func(fd uintptr) {
		err = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(unackedLimit/time.Millisecond)) //nolint:gosec // 文件描述符不会溢出
	}); e != nil {
		return e
	}
	return err
}

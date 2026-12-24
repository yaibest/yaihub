// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"fmt"
	"strconv"
	"strings"
)

// 默认端口区间，见设计 04“端口”。
const (
	DefaultReplicaPorts = "20000-24999"
	DefaultDistPorts    = "25000-29999"
	// DistSpan 是每个副本占用的分布式端口段长度：引擎可能在基准端口之上再用几个相邻端口。
	DistSpan = 16
)

// ParsePorts 解析 20000-24999 这样的端口区间；s 为空时用 def。
func ParsePorts(s, def string) (from, to int, err error) {
	if s == "" {
		s = def
	}
	a, b, ok := strings.Cut(s, "-")
	from, err1 := strconv.Atoi(strings.TrimSpace(a))
	to, err2 := strconv.Atoi(strings.TrimSpace(b))
	if !ok || err1 != nil || err2 != nil || from < 1024 || to > 65535 || from > to {
		return 0, 0, fmt.Errorf("端口区间 %q 不合法，应为 %s 这样的写法", s, def)
	}
	return from, to, nil
}

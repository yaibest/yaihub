// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"io"
	"strings"
)

// sse 读取事件流里的 data 行。
func sse(r io.Reader, on func([]byte)) error {
	s := bufio.NewScanner(r)
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		if d, ok := strings.CutPrefix(s.Text(), "data: "); ok {
			on([]byte(d))
		}
	}
	return s.Err()
}

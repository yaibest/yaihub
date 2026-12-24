// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"testing"
	"time"
)

// 心跳在一轮调和进行时到期，要马上再跑一轮，不能等到下一次定时：U5 只留了 1 秒余量。
func TestNextExpiry(t *testing.T) {
	const after = 14 * time.Second
	now := time.Now()
	for _, c := range []struct {
		name     string
		expires  time.Duration // 到期时刻，相对现在
		started  time.Duration // 上一轮开始时刻，相对现在
		min, max time.Duration
	}{
		{"还没到期", 5 * time.Second, -time.Second, 4 * time.Second, 6 * time.Second},
		{"上一轮进行时到期", -100 * time.Millisecond, -300 * time.Millisecond, 0, 50 * time.Millisecond},
		{"上一轮之前就到期", -time.Second, -300 * time.Millisecond, time.Hour, time.Hour},
	} {
		h := newNodeHub(nil)
		h.seen["n"] = now.Add(c.expires - after)
		if d := h.nextExpiry(after, now.Add(c.started)); d < c.min || d > c.max {
			t.Errorf("%s：等 %s，应在 %s 到 %s 之间", c.name, d, c.min, c.max)
		}
	}
}

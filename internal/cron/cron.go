// SPDX-License-Identifier: Apache-2.0

// Package cron 解析五段式的时间表，算出上一次和下一次是什么时候。
package cron

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule 是一条时间表。每一段是一个位图。
type Schedule struct {
	minute, hour, dom, month, dow uint64
	// 日和星期都写了时，满足一个就算。
	anyDay bool
}

var parts = [5]struct {
	name     string
	min, max int
}{{"分", 0, 59}, {"时", 0, 23}, {"日", 1, 31}, {"月", 1, 12}, {"星期", 0, 7}}

// years 是最多往前或往后找多久。2 月 29 日最长要隔 8 年。
const years = 9

// Parse 解析“分 时 日 月 星期”。每一段可以写 *、数字、范围、列表和步长；星期天写 0 或 7。
func Parse(text string) (*Schedule, error) {
	f := strings.Fields(text)
	if len(f) != len(parts) {
		return nil, fmt.Errorf("时间表 %q 应有 5 段：分 时 日 月 星期，例如 0 8 * * 1-5 是周一到周五的 8:00", text)
	}
	s := &Schedule{}
	for i, to := range []*uint64{&s.minute, &s.hour, &s.dom, &s.month, &s.dow} {
		p := parts[i]
		for item := range strings.SplitSeq(f[i], ",") {
			bits, err := field(item, p.min, p.max)
			if err != nil {
				return nil, fmt.Errorf("时间表 %q 的“%s”写错了：%w", text, p.name, err)
			}
			*to |= bits
		}
	}
	if s.dow&(1<<7) != 0 {
		s.dow |= 1
	}
	s.anyDay = !strings.HasPrefix(f[2], "*") && !strings.HasPrefix(f[4], "*")
	if s.Next(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)).IsZero() {
		return nil, fmt.Errorf("时间表 %q 永远不会到：没有这样的日期", text)
	}
	return s, nil
}

func field(item string, low, high int) (bits uint64, err error) {
	span, by, stepped := strings.Cut(item, "/")
	step := 1
	if stepped {
		if step, err = strconv.Atoi(by); err != nil || step < 1 {
			return 0, fmt.Errorf("步长 %q 应是大于 0 的整数", by)
		}
	}
	from, to := low, high
	if span != "*" {
		a, b, ranged := strings.Cut(span, "-")
		if from, err = strconv.Atoi(a); err != nil {
			return 0, fmt.Errorf("%q 应是 * 或数字", a)
		}
		switch {
		case ranged:
			if to, err = strconv.Atoi(b); err != nil {
				return 0, fmt.Errorf("%q 应是数字", b)
			}
		case !stepped:
			to = from
		}
		if from < low || to > high || from > to {
			return 0, fmt.Errorf("%q 应在 %d 到 %d 之间，小的写在前面", span, low, high)
		}
	}
	for i := from; i <= to; i += step {
		bits |= 1 << i
	}
	return bits, nil
}

func (s *Schedule) day(t time.Time) bool {
	if s.month&(1<<int(t.Month())) == 0 {
		return false
	}
	dom, dow := s.dom&(1<<t.Day()) != 0, s.dow&(1<<int(t.Weekday())) != 0
	if s.anyDay {
		return dom || dow
	}
	return dom && dow
}

// Next 返回 t 之后的下一次，按 t 的时区算。
func (s *Schedule) Next(t time.Time) time.Time {
	return s.find(t, 1)
}

// Prev 返回最近的一次，正好是 t 也算。
func (s *Schedule) Prev(t time.Time) time.Time {
	return s.find(t, -1)
}

func (s *Schedule) find(t time.Time, way int) time.Time {
	y, m, d := t.Date()
	for i := range 366 * years {
		day := time.Date(y, m, d+way*i, 12, 0, 0, 0, t.Location()) // 用中午，免得碰上夏令时少掉的那个小时
		if !s.day(day) {
			continue
		}
		var best time.Time
		for n := range 24 * 60 {
			if way < 0 {
				n = 24*60 - 1 - n
			}
			if s.hour&(1<<(n/60)) == 0 || s.minute&(1<<(n%60)) == 0 {
				continue
			}
			at := time.Date(day.Year(), day.Month(), day.Day(), n/60, n%60, 0, 0, t.Location())
			if way > 0 && at.After(t) || way < 0 && !at.After(t) {
				best = at
				break
			}
		}
		if !best.IsZero() {
			return best
		}
	}
	return time.Time{}
}

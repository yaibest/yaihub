// SPDX-License-Identifier: Apache-2.0

package soak

import "testing"

func TestGrowth(t *testing.T) {
	flat, leak, jump := make([]float64, 400), make([]float64, 400), make([]float64, 400)
	for i := range flat {
		flat[i], leak[i], jump[i] = 100+float64(i%7), 100+float64(i)/4, 100
		if i > 100 && i < 200 {
			jump[i] = 300 // 突增之后回落
		}
	}
	for _, c := range []struct {
		name string
		xs   []float64
		want bool
	}{{"平稳", flat, false}, {"持续增长", leak, true}, {"突增后回落", jump, false}, {"数据太少", leak[:3], false}} {
		if q, grew := Growth(c.xs, 20); grew != c.want {
			t.Errorf("%s：判断为 %v，四段中位数 %v", c.name, grew, q)
		}
	}
}

func TestRead(t *testing.T) {
	if s := read(); s.Goroutines < 1 || s.Started.IsZero() {
		t.Errorf("没有读到本进程的数据：%+v", s)
	}
}

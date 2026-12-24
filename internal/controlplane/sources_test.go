// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFirstOK(t *testing.T) {
	type look = func(context.Context) (string, error)
	give := func(v string) look { return func(context.Context) (string, error) { return v, nil } }
	fail := func(m string) look { return func(context.Context) (string, error) { return "", errors.New(m) } }
	hang := func(c context.Context) (string, error) { <-c.Done(); return "", c.Err() }
	never := func(context.Context) (string, error) { t.Error("不该请节点代查"); return "", nil }
	for name, c := range map[string]struct {
		main, backup look
		delay        time.Duration
		want, err    string
	}{
		"控制面能查到，不打扰节点": {give("a"), never, time.Minute, "a", ""},
		"控制面立刻失败":      {fail("x"), give("b"), time.Minute, "b", ""},
		"控制面一直没结果":     {hang, give("b"), 10 * time.Millisecond, "b", ""},
		"都失败时说控制面的原因":  {fail("x"), fail("y"), time.Minute, "", "x"},
	} {
		got, err := firstOK(t.Context(), c.delay, c.main, c.backup)
		if got != c.want || (err == nil) != (c.err == "") || (err != nil && err.Error() != c.err) {
			t.Errorf("%s：%q %v", name, got, err)
		}
	}
}

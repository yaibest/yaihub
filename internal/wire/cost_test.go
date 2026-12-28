// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"testing"

	"github.com/yaibest/yaihub/internal/pb"
)

func TestCost(t *testing.T) { // 2-L5
	r := &pb.RequestRecord{InputTokens: 10, CachedTokens: 4, OutputTokens: 3, Images: 2, Status: 200}
	p := &pb.GwPrice{Input: 1.234, CachedInput: 0.5, Output: 7, Image: 0.02}
	if got := Cost(p, r); got != 6*1234+4*500+3*7000+2*20_000_000 {
		t.Errorf("成本 %d", got)
	}
	if Cost(nil, r) != 0 || Cost(p, &pb.RequestRecord{InputTokens: 10, Status: 503}) != 0 {
		t.Error("没填单价的、失败的不算")
	}
	if big := Cost(&pb.GwPrice{Input: 100_000}, &pb.RequestRecord{InputTokens: 10_000_000, Status: 200}); big != ToCost(1_000_000) {
		t.Errorf("大数也要准：%d", big)
	}
	for n, want := range map[int64]string{0: "0", ToCost(12.3456): "12.35", ToCost(100): "100", ToCost(0.0012345): "0.00123", 1: "0.000000001", ToCost(1e9): "1000000000", ToCost(0.99999): "1"} {
		if got := CostText(n); got != want {
			t.Errorf("%d 写成 %s，应为 %s", n, got, want)
		}
	}
	if got := AmountText(InCost, ToCost(3.5), Currency("")) + "、" + AmountText(InTokens, 1200, "元"); got != "3.5 元、1200" {
		t.Error(got)
	}
}

// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"strings"
	"unicode"
	"unicode/utf8"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

// 内部成本：单价写在服务上，网关按请求当时的单价算好，和 token 数一起记。见设计 17“看得更细的用量”。

// maxPrice 是单价的上限，再大的数多半是写错了单位。
const maxPrice = 100_000

func checkPrice(p *api.ServicePrice) error {
	if p == nil {
		return nil
	}
	cached := p.Input
	if p.CachedInput != nil {
		cached = *p.CachedInput
	}
	if min(p.Input, cached, p.Output, p.Image) < 0 || max(p.Input, cached, p.Output, p.Image) > maxPrice {
		return invalid("单价应在 0–%d 之间；token 按每百万个，图片按张", maxPrice)
	}
	return nil
}

// pricePB 是交给网关的单价。几项都是 0 时和没填一样。
func pricePB(p *api.ServicePrice) *pb.GwPrice {
	if p == nil {
		return nil
	}
	out := &pb.GwPrice{Input: p.Input, CachedInput: p.Input, Output: p.Output, Image: p.Image}
	if p.CachedInput != nil {
		out.CachedInput = *p.CachedInput
	}
	if cmp.Or(out.Input, out.CachedInput, out.Output, out.Image) == 0 {
		return nil
	}
	return out
}

// checkCurrency 检查货币的写法。和默认的一样就不存。
func checkCurrency(c *string) error {
	if *c = strings.TrimSpace(*c); *c == wire.DefaultCurrency {
		*c = ""
	}
	if utf8.RuneCountInString(*c) > 8 || strings.ContainsFunc(*c, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return invalid("货币最长 8 个字，例如 元、CNY、USD")
	}
	return nil
}

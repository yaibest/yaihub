// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"cmp"
	"math"
	"strconv"

	"github.com/yaibest/yaihub/internal/pb"
)

const (
	// CostUnit：成本存成整数，单位是货币的十亿分之一。每百万 token 的单价写到小数点后三位，每个 token 的成本也是整的。
	CostUnit = 1_000_000_000
	// perToken 把“每百万 token 多少钱”换成一个 token 多少个 CostUnit。
	perToken = CostUnit / 1_000_000
)

// DefaultCurrency 是没有设置货币时写在成本后面的。
const DefaultCurrency = "元"

// Currency 是写在成本后面的货币。
func Currency(set string) string { return cmp.Or(set, DefaultCurrency) }

// Cost 按单价算出一个请求的成本。没有填单价的、没有成功的是 0。
func Cost(p *pb.GwPrice, r *pb.RequestRecord) int64 {
	if p == nil || Failed(r.Status) {
		return 0
	}
	tokens := float64(r.InputTokens-r.CachedTokens)*p.Input + float64(r.CachedTokens)*p.CachedInput + float64(r.OutputTokens)*p.Output
	return ToCost(tokens*perToken/CostUnit + float64(r.Images)*p.Image)
}

// ToCost 和 FromCost 在货币和存下来的整数之间换算。
func ToCost(money float64) int64 { return int64(math.Round(money * CostUnit)) }

// FromCost 见 ToCost。
func FromCost(n int64) float64 { return float64(n) / CostUnit }

// CostText 把成本写给人看：一元以上写到分，更小的写三位有效数字。
func CostText(n int64) string {
	v := FromCost(n)
	if math.Abs(v) >= 1 {
		v = math.Round(v*100) / 100
	} else {
		v, _ = strconv.ParseFloat(strconv.FormatFloat(v, 'g', 3, 64), 64)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// AmountText 把一种额度的数量写给人看，成本带上货币。
func AmountText(kind int, n int64, currency string) string {
	if kind == InCost {
		return CostText(n) + " " + currency
	}
	return strconv.FormatInt(n, 10)
}

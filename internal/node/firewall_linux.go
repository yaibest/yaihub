// SPDX-License-Identifier: Apache-2.0

package node

import (
	"fmt"
	"net/netip"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

const fwTable = "yaihub"

func firewallPresent() bool {
	c, err := nftables.New()
	if err != nil {
		return false
	}
	rs, err := c.GetRules(&nftables.Table{Name: fwTable, Family: nftables.TableFamilyINet}, &nftables.Chain{Name: "input"})
	return err == nil && len(rs) > 0
}

// interval 把网段变成区间集合的元素。
func interval(p netip.Prefix) []nftables.SetElement {
	first, last, err := nftables.NetFirstAndLastIP(p.String())
	if err != nil {
		return nil
	}
	b := last.To16()
	if p.Addr().Is4() {
		first, b = first.To4(), last.To4()
	}
	end, ok := netip.AddrFromSlice(b)
	if !ok {
		return nil
	}
	out := []nftables.SetElement{{Key: first}}
	if next := end.Next(); next.IsValid() {
		out = append(out, nftables.SetElement{Key: next.AsSlice(), IntervalEnd: true})
	}
	return out
}

// applyFirewall 在一个事务里重建整张表，中间不会出现没有规则的时刻。
// 规则见 docs/spikes/s07：优先级在 Docker 之前，只管副本端口，其他流量不受影响。
func applyFirewall(r fwRules) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	t := &nftables.Table{Name: fwTable, Family: nftables.TableFamilyINet}
	c.AddTable(t) // 先建再删，保证删除一定成功
	c.DelTable(t)
	c.AddTable(t)
	policy := nftables.ChainPolicyAccept
	ch := c.AddChain(&nftables.Chain{Name: "input", Table: t, Type: nftables.ChainTypeFilter, Hooknum: nftables.ChainHookInput, Priority: nftables.ChainPriorityRef(*nftables.ChainPriorityFilter - 10), Policy: &policy})

	for i, g := range r {
		pr := g.ports
		v4 := &nftables.Set{Table: t, Name: fmt.Sprintf("allowed4_%d", i), KeyType: nftables.TypeIPAddr, Interval: true}
		v6 := &nftables.Set{Table: t, Name: fmt.Sprintf("allowed6_%d", i), KeyType: nftables.TypeIP6Addr, Interval: true}
		var e4, e6 []nftables.SetElement
		for _, p := range g.allowed {
			if p.Addr().Is4() {
				e4 = append(e4, interval(p)...)
			} else {
				e6 = append(e6, interval(p)...)
			}
		}
		if err := c.AddSet(v4, e4); err != nil {
			return err
		}
		if err := c.AddSet(v6, e6); err != nil {
			return err
		}
		match := func(ex ...expr.Any) []expr.Any {
			return append(ex,
				&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_TCP}},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
				&expr.Range{Op: expr.CmpOpEq, Register: 1, FromData: binaryutil.BigEndian.PutUint16(uint16(pr.from)), ToData: binaryutil.BigEndian.PutUint16(uint16(pr.to))}, //nolint:gosec // 解析时已限制在 65535 以内
			)
		}
		add := func(v expr.VerdictKind, ex ...expr.Any) {
			c.AddRule(&nftables.Rule{Table: t, Chain: ch, Exprs: append(match(ex...), &expr.Counter{}, &expr.Verdict{Kind: v})})
		}
		lo := make([]byte, 16)
		copy(lo, "lo\x00")
		add(expr.VerdictAccept, &expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: lo})
		add(expr.VerdictAccept,
			&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4}, &expr.Lookup{SourceRegister: 1, SetName: v4.Name, SetID: v4.ID})
		add(expr.VerdictAccept,
			&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV6}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 8, Len: 16}, &expr.Lookup{SourceRegister: 1, SetName: v6.Name, SetID: v6.ID})
		add(expr.VerdictDrop)
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("写入 nftables 规则失败：%w", err)
	}
	return nil
}

// probeFirewall 在一个事务里建一张空表再删掉，确认有权限、内核也支持。空表没有挂钩，不影响任何流量。
func probeFirewall() error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	t := &nftables.Table{Name: fwTable + "_check", Family: nftables.TableFamilyINet}
	c.AddTable(t)
	c.DelTable(t)
	if err := c.Flush(); err != nil {
		return fmt.Errorf("不能设置 nftables 规则：%w", err)
	}
	return nil
}

// removeFirewall 删除整张表，只在节点被移除时调用。
func removeFirewall() {
	if c, err := nftables.New(); err == nil {
		c.DelTable(&nftables.Table{Name: fwTable, Family: nftables.TableFamilyINet})
		_ = c.Flush()
	}
}

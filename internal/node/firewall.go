// SPDX-License-Identifier: Apache-2.0

package node

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
)

// firewall 保证只有允许的来源能访问副本端口。节点代理退出时不删除规则。
type firewall struct {
	blocked error // 不在主机网络里：规则只会写进容器自己的网络空间，起不到保护作用
	mu      sync.Mutex
	applied string
	err     error
	refused string // 端口区间里有平台以外的程序：不启用这个区间，也不启动新引擎
	disable bool   // 只用于测试：没有 NET_ADMIN 权限也允许启动引擎
}

// fwRules 是防火墙应有的内容：每个端口区间只允许各自的来源。本机访问自己总是放行。
// 推理端口给网关，分布式端口只给同一副本的其他成员。
type fwRules []fwGroup

type fwGroup struct {
	ports   portRange
	allowed []netip.Prefix
}

func (g fwGroup) String() string {
	from := "本机"
	for _, p := range g.allowed {
		from += "、" + p.String()
	}
	return g.ports.String() + " 只允许 " + from
}

func (r fwRules) String() string {
	s := make([]string, len(r))
	for i, g := range r {
		s[i] = g.String()
	}
	return strings.Join(s, "；")
}

// parseSources 解析允许的来源；不合法的条目忽略并记录，不能因为一条写错就放开或全断。
func parseSources(in []string) []netip.Prefix {
	var out []netip.Prefix
	for _, s := range in {
		s = strings.TrimSpace(s)
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		if a, err := netip.ParseAddr(s); err == nil {
			a = a.Unmap()
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		slog.Warn("忽略不合法的允许来源", "source", s)
	}
	slices.SortFunc(out, func(a, b netip.Prefix) int { return strings.Compare(a.String(), b.String()) })
	out = slices.Compact(out)
	// 去掉被更大网段包含的条目：区间集合不允许重叠。
	return slices.DeleteFunc(slices.Clone(out), func(p netip.Prefix) bool {
		return slices.ContainsFunc(out, func(q netip.Prefix) bool { return q != p && q.Bits() < p.Bits() && q.Contains(p.Addr()) })
	})
}

// ensure 让规则符合要求；内容没变且规则还在时什么都不做。
func (f *firewall) ensure(r fwRules) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	want := r.String()
	if f.applied == want && f.err == nil && firewallPresent() {
		return nil
	}
	if f.err = f.blocked; f.err == nil {
		f.err = applyFirewall(r)
	}
	if f.err != nil {
		f.applied = ""
		return f.err
	}
	slog.Info("已更新主机防火墙", "rules", want)
	f.applied = want
	return nil
}

// probe 试探能不能设置规则，不改变主机上已有的规则。
func (f *firewall) probe() error {
	if f.blocked != nil {
		return f.blocked
	}
	return probeFirewall()
}

// refuse 记下不能启用端口区间的原因；空表示可以启用。返回原因有没有变。
func (f *firewall) refuse(why string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	changed := f.refused != why
	f.refused = why
	return changed
}

// ready 在启动引擎前确认端口受保护。
func (f *firewall) ready() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.disable {
		return nil
	}
	if f.refused != "" {
		return errors.New(f.refused)
	}
	if f.err != nil {
		return fmt.Errorf("无法设置主机防火墙，为避免引擎端口暴露，拒绝启动：%w。请确认节点代理的启动命令带有 --cap-add NET_ADMIN 和 --network host", f.err)
	}
	if f.applied == "" {
		return fmt.Errorf("主机防火墙还没有设置好")
	}
	return nil
}

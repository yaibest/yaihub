// SPDX-License-Identifier: Apache-2.0

package recipes

import (
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Card 是节点上的一种卡。
type Card struct {
	Vendor  string // 例如 nvidia
	Model   string // 驱动报的型号，例如 NVIDIA GeForce RTX 4090
	Compute string // 算力架构，例如 8.9
	Memory  int64  // 一张卡的显存，字节
}

func (c Card) arch() string {
	if c.Compute == "" {
		return ""
	}
	return "sm" + strings.ReplaceAll(c.Compute, ".", "")
}

// 型号里不影响是不是同一种卡的词。除此以外多出来的词都算另一种卡，例如 Laptop、D、Max-Q。
var (
	fluff  = regexp.MustCompile(`^(nvidia|geforce|tesla|tensor|core|gpu|blackwell|server|workstation|edition|pcie|sxm\d*|hbm\d*e?|nvl\d*|\d+gb|\d+x)$`)
	splits = regexp.MustCompile(`[^a-z0-9.]+`)
)

func words(s string) []string {
	return slices.DeleteFunc(splits.Split(strings.ToLower(s), -1), func(w string) bool { return w == "" || fluff.MatchString(w) })
}

// Is 判断是不是官方登记的这一种卡：型号、架构、每张卡的显存都要对得上。
func (p Profile) Is(c Card) bool {
	if p.GPUs <= 0 || !strings.EqualFold(p.Brand, c.Vendor) || p.Arch != c.arch() || !slices.Equal(words(p.Name), words(c.Model)) {
		return false
	}
	each := p.MemoryGB / float64(p.GPUs)
	have := float64(c.Memory) / 1e9 // 官方有的按 10 进制写，有的按 2 进制写，相差不到一成
	return have > each*0.88 && have < each*1.15
}

// Listed 判断官方有没有写明某个精度能用在这种卡上；没有限定时算写了。
// 没写不等于不行，只是官方没有确认过。
func (r *Recipe) Listed(variant string, h Hardware) bool {
	v, ok := r.Variants[variant]
	if !ok {
		v = r.Variants[defaultVariant]
	}
	return len(v.SupportedHardware) == 0 || h.ID != "" && slices.Contains(v.SupportedHardware, h.ID) || h.Arch != "" && slices.Contains(v.SupportedHardware, "arch:"+h.Arch)
}

// HardwareOf 把 n 张卡对应到官方的几个名字。官方没有登记这种卡时，仍然能按架构和厂商对上一部分。
func HardwareOf(profiles map[string]Profile, c Card, n int) Hardware {
	h := Hardware{Arch: c.arch(), Brand: strings.ToLower(c.Vendor)}
	for _, id := range slices.Sorted(maps.Keys(profiles)) {
		p := profiles[id]
		if p.Arch == h.Arch && h.Arch != "" && h.Generation == "" {
			h.Generation = p.Generation
		}
		if p.Is(c) && (p.GPUs == n || !p.Restricted) {
			h.ID, h.Generation = id, p.Generation
		}
	}
	return h
}

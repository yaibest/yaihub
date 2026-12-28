// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"hash/fnv"
	"iter"
	"math"
	"strconv"
	"unicode/utf8"
)

// 前缀亲和：开头相同的请求去同一个副本，引擎算过的开头不用重算。规则见设计 18 第 3 节。
//
// 选部署、选副本、选成员都用一致性哈希：各个网关算出来的都一样，不用互相同步；
// 改权重、增减副本时，只有相应比例的对话换地方。

const (
	routingPrefix = "prefix"
	// prefixChars 是第一条用户消息取前多少个字符。
	prefixChars = 4000

	// 一个副本正在处理的请求，比平均值多这么多就算太忙，去下一个。
	// 人少的时候平均值不到 1，没有 crowdedBy 的话，两三个人同时用就会把对话挤走。
	crowdedRatio = 1.25
	crowdedBy    = 2
)

// prefixKey 是请求开头的哈希，用请求里的原文算。这个接口不参与，或没有开头时返回 0。
func (p *payload) prefixKey(path string) uint64 {
	h := prefixHash{sha256.New(), false}
	switch {
	case path == "/v1/chat/completions":
		h.add("tools", p.field("tools"))
		h.messages(p.field("messages"))
	case isMessages(path):
		h.add("system", p.field("system"))
		h.add("tools", p.field("tools"))
		h.messages(p.field("messages"))
	case path == pathResponses:
		h.add("instructions", p.field("instructions"))
		h.add("tools", p.field("tools"))
		h.messages(p.field("input"))
	case path == "/v1/completions":
		h.add("prompt", clip(p.field("prompt")))
	}
	if !h.any {
		return 0
	}
	return max(1, binary.BigEndian.Uint64(h.Sum(nil)))
}

type prefixHash struct {
	hash.Hash
	any bool
}

func (h *prefixHash) add(name string, b []byte) {
	if len(b) == 0 {
		return
	}
	h.any = true
	_, _ = h.Write(strconv.AppendInt([]byte(name), int64(len(b)), 10)) // 写上长度，免得两段连起来碰巧相同
	_, _ = h.Write(b)
}

// messages 取到第一条用户消息为止。后面几轮只在末尾增加，所以这一段每一轮都一样。
func (h *prefixHash) messages(b []byte) {
	if len(b) == 0 || b[0] != '[' { // Responses 的 input 可以直接写文字
		h.add("text", clip(b))
		return
	}
	for m := range elements(b) {
		if roleOf(m) == `"user"` {
			h.add("user", clip(m))
			return
		}
		h.add("message", m)
	}
}

// field 返回顶层字段的原文。重复时以最后一个为准，和引擎一样。
func (p *payload) field(name string) []byte {
	for i := len(p.fields) - 1; i >= 0; i-- {
		if m := p.fields[i]; m.name == name {
			return p.body[m.value.from:m.value.to]
		}
	}
	return nil
}

// elements 列出数组的成员。b 必须是合法的 JSON 数组。
func elements(b []byte) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		for i := 1; ; {
			switch i = skipSpace(b, i); b[i] {
			case ']':
				return
			case ',':
				i++
				continue
			}
			end := skipValue(b, i)
			if !yield(b[i:end]) {
				return
			}
			i = end
		}
	}
}

// roleOf 返回一条消息的 role 的原文。
func roleOf(m []byte) (role string) {
	if m[0] != '{' {
		return ""
	}
	fields, _ := scan(m)
	for _, f := range fields {
		if f.name == "role" {
			role = string(m[f.value.from:f.value.to])
		}
	}
	return role
}

// clip 取前 prefixChars 个字符。
func clip(b []byte) []byte {
	if len(b) <= prefixChars {
		return b
	}
	n := 0
	for i := range b {
		if utf8.RuneStart(b[i]) {
			if n == prefixChars {
				return b[:i]
			}
			n++
		}
	}
	return b
}

// affinity 是一个候选对这个开头的分数，越大越靠前。分数第一的份额和权重成正比；
// 候选增减、权重改变时，其他候选的分数不变，所以只有该动的动。
func affinity(key uint64, name string, weight int32) float64 {
	f := fnv.New64a()
	_, _ = f.Write([]byte(name))
	x := key ^ f.Sum64()
	x = (x ^ x>>30) * 0xbf58476d1ce4e5b9
	x = (x ^ x>>27) * 0x94d049bb133111eb
	x ^= x >> 31
	return float64(weight) / -math.Log((float64(x>>11)+0.5)/(1<<53))
}

// near 选这个开头对应的副本，太忙就去下一个。
func near(key uint64, rs []*replica) *replica {
	total := 1
	for _, r := range rs {
		total += r.inflight
	}
	average := float64(total) / float64(len(rs))
	most := max(average*crowdedRatio, average+crowdedBy)
	var best *replica
	top := 0.0
	for _, r := range rs {
		if float64(r.inflight+1) > most {
			continue
		}
		// 用编号不用标识：副本坏了，补上来的编号不变，别的副本上的对话就不用动。
		if s := affinity(key, r.deployment+"/"+strconv.Itoa(int(r.index)), 1); best == nil || s > top || s == top && r.id > best.id {
			best, top = r, s
		}
	}
	return best
}

// facing 选副本里对外服务的成员：每个成员各有各的缓存。
func facing(key uint64, r *replica) int {
	at, top := 0, 0.0
	for i := range r.endpoints {
		if s := affinity(key, "member/"+strconv.Itoa(i), 1); s > top {
			at, top = i, s
		}
	}
	return at
}

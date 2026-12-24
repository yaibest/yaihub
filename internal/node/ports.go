// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/yaibest/yaihub/internal/wire"
)

const (
	defaultReplicaPorts = wire.DefaultReplicaPorts
	defaultDistPorts    = wire.DefaultDistPorts
	distSpan            = wire.DistSpan
)

type portRange struct{ from, to int }

func (r portRange) String() string { return fmt.Sprintf("%d-%d", r.from, r.to) }

func (r portRange) overlaps(o portRange) bool { return r.from <= o.to && o.from <= r.to }

// portsText 把推理和分布式两段端口写成一句；相邻时合并。
func portsText(r, d portRange) string {
	if r.to+1 == d.from {
		return portRange{r.from, d.to}.String()
	}
	return r.String() + "," + d.String()
}

// listPorts 列出端口，太多时只写前几个。
func listPorts(ps []int) string {
	const most = 8
	s := make([]string, 0, most)
	for _, p := range ps[:min(len(ps), most)] {
		s = append(s, strconv.Itoa(p))
	}
	if len(ps) > most {
		return fmt.Sprintf("%s 等 %d 个端口", strings.Join(s, "、"), len(ps))
	}
	return "端口 " + strings.Join(s, "、")
}

// foreignPorts 返回区间里正被平台以外的程序监听、而且其他主机能访问到的端口。只监听本机的不受防火墙影响，不算。
func (a *Agent) foreignPorts(rs ...portRange) []int {
	own := a.st.ports(memberKey{})
	a.mu.Lock()
	for _, m := range a.manifest.GetMembers() {
		if m.Size > 1 {
			markDist(own, int(m.DistPort))
		}
	}
	a.mu.Unlock()
	var out []int
	for p, open := range listening() {
		if open && !own[p] && slices.ContainsFunc(rs, func(r portRange) bool { return p >= r.from && p <= r.to }) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// suggestPorts 找一段连续、没人用、也不和系统临时端口重叠的端口，给出两个区间；找不到时为空。
// 先找 5000 个的，没有再找小一些的：最小的一段也够放几十个副本。
func suggestPorts(busy map[int]bool, eph portRange) (replica, dist string) {
	used := func(w portRange) bool {
		for p := range busy {
			if p >= w.from && p <= w.to {
				return true
			}
		}
		return eph.to > 0 && w.overlaps(eph)
	}
	for _, span := range []int{5000, 2000, 1000} {
		for _, from := range []int{20000, 21000, 22000, 23000, 24000, 25000, 26000, 27000, 28000, 29000, 10000, 11000, 12000, 13000, 14000, 15000} {
			if w := (portRange{from, from + span - 1}); !used(w) {
				split := from + span*2/5 // 分布式通信每个副本要一段，多分一些
				return portRange{from, split - 1}.String(), portRange{split, w.to}.String()
			}
		}
	}
	return "", ""
}

func parsePorts(s, def string) (portRange, error) {
	from, to, err := wire.ParsePorts(s, def)
	return portRange{from, to}, err
}

// portFree 确认所有地址上都能监听。
func portFree(p int) bool {
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", ":"+strconv.Itoa(p))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// markDist 把从 p 开始的一段分布式端口记为已占用；0 表示还没有分配。
func markDist(used map[int]bool, p int) {
	for i := range distSpan {
		if p > 0 {
			used[p+i] = true
		}
	}
}

// distBusy 返回一段分布式端口里被占用的第一个；都空闲时为 0。
func distBusy(p int) int {
	for i := range distSpan {
		if !portFree(p + i) {
			return p + i
		}
	}
	return 0
}

var errNoPort = errors.New("端口区间已用完，请在节点设置里扩大区间或减少副本")

// pickPort 选一个推理端口。skip 是本次启动里已经证明不能用的端口。
func pickPort(r portRange, used, skip map[int]bool, free func(int) bool) (int, error) {
	for p := r.from; p <= r.to; p++ {
		if !used[p] && !skip[p] && free(p) {
			return p, nil
		}
	}
	return 0, errNoPort
}

// pickDist 选一段分布式端口，返回第一个。
func pickDist(r portRange, used, skip map[int]bool, free func(int) bool) (int, error) {
next:
	for p := r.from; p+distSpan-1 <= r.to; p += distSpan {
		if skip[p] {
			continue
		}
		for i := range distSpan {
			if used[p+i] || !free(p+i) {
				continue next
			}
		}
		return p, nil
	}
	return 0, errNoPort
}

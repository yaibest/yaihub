// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/plugin"
)

// deviceMemory 是成员样本里容器实际占用显存的键。
const deviceMemory = "device_memory_bytes"

// overBudgetEvery：同一个副本超出显存预算时，最多隔这么久提醒一次。
const overBudgetEvery = 10 * time.Minute

// overBudgetPercent：超出预算不到这个比例不提醒。引擎守着预算时，也常会多出几十 MiB。
const overBudgetPercent = 5

var cgroupID = regexp.MustCompile(`[0-9a-f]{64}`)

// containerOf 从主机进程的 cgroup 找出它属于哪个容器；不在容器里时为空。
func containerOf(pid int) string {
	ids := cgroupID.FindAllString(readTrim(filepath.Join(hostProc(), strconv.Itoa(pid), "cgroup")), -1)
	if len(ids) == 0 {
		return ""
	}
	return ids[len(ids)-1] // 嵌套时最里层的容器在最后
}

// containerMemory 把各进程的显存按容器和卡汇总。
func containerMemory(ps []plugin.ProcessMemory) map[string]map[string]int64 {
	out := map[string]map[string]int64{}
	for _, p := range ps {
		id := p.Container
		if id == "" && p.PID > 0 {
			id = containerOf(p.PID)
		}
		if id == "" {
			continue
		}
		if out[id] == nil {
			out[id] = map[string]int64{}
		}
		out[id][p.UUID] += p.MemoryUsed
	}
	return out
}

// otherMemory 是每张卡上的平台外占用：进程不属于 own 里任何一个容器。驱动读不到进程时算不出来，按 0 处理。
func otherMemory(ps []plugin.ProcessMemory, by map[string]map[string]int64, own map[string]bool) map[string]int64 {
	out := map[string]int64{}
	for _, p := range ps {
		out[p.UUID] += p.MemoryUsed
	}
	for id, cards := range by {
		if own[id] {
			for u, n := range cards {
				out[u] -= n
			}
		}
	}
	return out
}

// freeMemory 现查这些卡空闲的显存，取最小的一张。
func (a *Agent) freeMemory(ctx context.Context, uuids []string) (int64, error) {
	ms, err := a.plug.Metrics(ctx)
	if err != nil {
		return 0, fmt.Errorf("读不到加速卡的显存占用：%w", err)
	}
	free := a.inv.memory(uuids)
	total := free
	for _, d := range ms.Devices {
		if slices.Contains(uuids, d.UUID) {
			free = min(free, total-d.MemoryUsed)
		}
	}
	return free, nil
}

// budget 返回成员的显存预算；独占一张卡时为 0。
func (m *member) budget() int64 {
	if !m.shared() {
		return 0
	}
	b, err := catalog.ParseSize(m.spec.Resources.MemoryBudget)
	if err != nil {
		return 0
	}
	return b
}

// checkBudget 在实际显存超出预算时告警。told 记录每个副本上次告警的时间，只由指标循环访问。
func (m *member) checkBudget(used map[string]int64, told map[string]time.Time, now time.Time) {
	limit := m.budget()
	for u, n := range used {
		if limit == 0 || n <= limit+limit*overBudgetPercent/100 || now.Sub(told[m.key.Replica]) < overBudgetEvery {
			continue
		}
		told[m.key.Replica] = now
		m.a.event(api.LevelWarn, m.object(), "MemoryOverBudget", fmt.Sprintf("%s 在加速卡 %s 上占用显存 %s，超出预算 %s，可能影响同一张卡上的其他副本。请调大额外显存或显存预算", m.title(), u, bytesText(n), bytesText(limit)))
	}
	maps.DeleteFunc(told, func(_ string, t time.Time) bool { return now.Sub(t) >= overBudgetEvery })
}

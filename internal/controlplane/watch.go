// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"log/slog"
	"sync"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

const (
	// 时钟每秒走一次，隔了这么久才走，说明进程自己停住过：虚拟机暂停、主机休眠、机器忙不过来。
	stallAfter = 5 * time.Second
	// 全部节点没有消息超过这么久，才写成事件；刚启动时等节点重连也会安静一会儿。
	isolatedAfter = 30 * time.Second
	// 控制面刚启动或刚恢复时，给节点这么久重连。节点代理重试的间隔，旧版本最长 22.5 秒。
	defaultReconnectGrace = 30 * time.Second
)

// watch 记录控制面从什么时候起，能正常收到节点的消息。
//
// 收不到心跳，可能是节点坏了，也可能是控制面自己停住、断网或者刚启动。后几种不能马上算节点失联：
// 引擎和网关都好好的，判了失联，网关反而会把全部副本摘掉。
type watch struct {
	mu    sync.Mutex
	since time.Time // 从这时起能正常收到消息
	tick  time.Time
	quiet time.Time // 从这时起，全部节点都没有消息；零值表示没有这种情况
	told  bool      // 这一次安静已经写过事件
}

// begin 重新开始观察。
func (x *watch) begin(now time.Time) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.since, x.tick, x.quiet, x.told = now, now, time.Time{}, false
}

// check 返回从什么时候开始观察。每秒至少调用一次；隔得太久就重新开始。
func (x *watch) check(now time.Time) time.Time {
	x.mu.Lock()
	defer x.mu.Unlock()
	if d := now.Round(0).Sub(x.tick.Round(0)); d > stallAfter { // 比较墙上时钟：主机休眠时，单调时钟不走
		slog.Warn("控制面停住过，给节点时间重连，暂不判断失联", "duration", d.Round(time.Second))
		x.since = now
	}
	x.tick = now
	return x.since
}

func (x *watch) loop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			x.check(time.Now())
		}
	}
}

// trust 在每次判断失联之前调用，返回控制面从什么时候起能正常收到消息：从那以后还没有消息的节点，要给它时间重连。
// 一台节点没有消息，是它的问题；两台以上同时没有消息，多半是控制面自己断网，这时返回现在，谁都不判。
func (x *watch) trust(w *World, lostAfter time.Duration) (since time.Time, events []PlanEvent) {
	since = x.check(w.Now)
	online, heard := 0, time.Time{}
	for _, n := range w.Nodes {
		if n.State == api.NodeLost {
			continue
		}
		online++
		if n.LastSeen != nil && n.LastSeen.After(heard) {
			heard = *n.LastSeen
		}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	silence := w.Now.Sub(heard)
	// 判失联要 14 秒，8 秒没有消息就算安静：心跳每 5 秒一次，各节点到期的时间会错开这么多。
	if online < 2 || silence <= lostAfter*4/7 {
		if x.told {
			events = []PlanEvent{{api.LevelGood, "cluster", "NodesHeard", "又能收到节点的消息了"}}
		}
		x.quiet, x.told = time.Time{}, false
		return since, events
	}
	if silence > lostAfter { // 连接多半已经断了，恢复后要给它们时间重连
		x.since = w.Now
	}
	if x.quiet.IsZero() {
		x.quiet = w.Now
	}
	if !x.told && w.Now.Sub(x.quiet) > isolatedAfter {
		x.told = true
		events = []PlanEvent{{api.LevelCritical, "cluster", "NodesSilent", "同时收不到全部节点的消息，多半是控制面自己断网了。网关继续按原来的副本列表转发；请检查控制节点的网络"}}
	}
	return w.Now, events
}

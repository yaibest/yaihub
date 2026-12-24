// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/moby/moby/api/types/container"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

// reconcileLoop 让本机容器符合清单。同一份清单执行多少次结果都一样。
func (a *Agent) reconcileLoop(ctx context.Context) {
	t := time.NewTicker(reconcileEvery)
	defer t.Stop()
	for {
		a.beat.Store(time.Now().UnixNano())
		if err := a.reconcile(ctx); err != nil && ctx.Err() == nil {
			slog.Error("调和失败，稍后重试", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-a.wakeCh:
		case <-t.C:
		}
	}
}

func labelKey(l map[string]string) memberKey {
	r, _ := strconv.ParseInt(l[wire.LabelRank], 10, 32)
	return memberKey{l[wire.LabelReplica], int32(r)}
}

func (a *Agent) reconcile(ctx context.Context) error {
	cs, err := a.dk.owned(ctx, "member")
	a.mu.Lock()
	was := a.dockerOK
	a.dockerOK = err == nil
	man := a.manifest
	mayStart := (a.fresh || time.Since(a.started) > startGrace) && man != nil && !man.Maintenance
	a.mu.Unlock()
	if err != nil {
		if was {
			a.event(api.LevelSerious, "", "DockerUnavailable", "连接不上 Docker，暂时无法管理副本："+err.Error())
		}
		return err
	}
	if !was {
		a.event(api.LevelGood, "", "DockerRecovered", "Docker 已恢复")
	}
	if man == nil {
		return nil // 还没收到过清单，什么都不动
	}
	have := map[memberKey]container.Summary{}
	for _, c := range cs {
		k := labelKey(c.Labels)
		if old, dup := have[k]; dup && old.Created > c.Created {
			c = old
		}
		have[k] = c
	}
	want := map[memberKey]*pb.DesiredMember{}
	for _, d := range man.Members {
		want[memberKey{d.ReplicaId, d.Rank}] = d
	}

	pending := false
	a.mu.Lock()
	// 1. 清单里没有的成员：停掉；纪元变了的只是不再管理，容器保留。
	for k, m := range a.members {
		d := want[k]
		switch {
		case d == nil:
			if st, ok := a.st.member(k); ok && st.Epoch != man.Epoch && have[k].ID != "" {
				m.detach()
				delete(a.members, k)
				continue
			}
			m.stop()
			pending = true
		case d.Generation != m.generation:
			m.stop()
			pending = true
		default:
			m.update(d, man.Epoch)
		}
	}
	// 2. 清单里有、还没有管理的成员：接管已有容器，或启动新的。
	// 协程等全部成员都登记之后再启动，这样正在启动的容器一定先占住自己的卡。
	var begin []func()
	defer func() {
		for _, f := range begin {
			go f()
		}
	}()
	for k, d := range want {
		if a.members[k] != nil {
			continue
		}
		c, exists := have[k]
		live := exists && c.State == container.StateRunning && c.Labels[wire.LabelGeneration] == strconv.Itoa(int(d.Generation))
		st, known := a.st.member(k)
		done := known && st.Generation == d.Generation && st.Failed
		if !live && !done && !mayStart {
			// 维护中，或刚重启还在等最新清单。已有状态的先报告出来，避免控制面以为它消失了。
			pending = pending || !man.Maintenance
			continue
		}
		m, err := newMember(a, k, d)
		if err != nil {
			slog.Error("清单里的成员无法解析", "member", k, "err", err)
			a.eventLater(api.LevelSerious, "deployment/"+d.Deployment, "BadManifest", err.Error())
			continue
		}
		if live && !st.Ready && m.shared() {
			if unlock, _ := a.tryLock(d.Devices, k); unlock != nil {
				m.unlock = unlock
			}
		}
		a.members[k] = m
		begin = append(begin, func() { m.run(c.ID) })
	}
	// 3. 没有人管理的容器：同一纪元的删除，旧纪元的保留并报告。
	var remove []container.Summary
	seen := map[string]bool{}
	for k, c := range have {
		if want[k] != nil || a.members[k] != nil {
			continue
		}
		epoch, _ := strconv.ParseUint(c.Labels[wire.LabelEpoch], 10, 64)
		if st, ok := a.st.member(k); ok {
			epoch = st.Epoch
		}
		if epoch == man.Epoch {
			remove = append(remove, c)
			continue
		}
		seen[c.ID] = true
		if _, told := a.orphans[c.ID]; !told {
			a.orphans[c.ID] = fmt.Sprintf("%s（副本 %s）", c.Labels[wire.LabelDeployment], c.Labels[wire.LabelReplica])
			a.eventLater(api.LevelWarn, "deployment/"+c.Labels[wire.LabelDeployment], "OrphanContainer", fmt.Sprintf("发现控制面恢复前留下的容器 %s，已保留；确认不需要后请执行“清理旧容器”", a.orphans[c.ID]))
		}
	}
	for id := range a.orphans {
		if !seen[id] {
			delete(a.orphans, id)
		}
	}
	a.mu.Unlock()
	for _, c := range remove {
		slog.Info("删除清单里没有的容器", "name", c.Names)
		if err := a.dk.remove(ctx, c.ID, 30); err != nil {
			return err
		}
		_ = a.st.dropMember(labelKey(c.Labels))
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !pending && a.manifest == man && a.applied != man.Version {
		a.applied = man.Version
		a.statusChanged()
	}
	return nil
}

// eventLater 供已持有锁的调用方使用。
func (a *Agent) eventLater(l api.Level, obj, reason, msg string) { go a.event(l, obj, reason, msg) }

// finished 在成员的容器删除之后调用。
func (a *Agent) finished(m *member) {
	a.mu.Lock()
	if a.members[m.key] == m {
		delete(a.members, m.key)
	}
	a.mu.Unlock()
	a.wake()
	a.statusChanged()
}

// removeOrphans 清掉旧纪元留下的容器。
func (a *Agent) removeOrphans(ctx context.Context) (int, error) {
	a.mu.Lock()
	ids := make([]string, 0, len(a.orphans))
	for id := range a.orphans {
		ids = append(ids, id)
	}
	a.mu.Unlock()
	for i, id := range ids {
		c, err := a.dk.inspect(ctx, id)
		if err != nil {
			continue // 已经不在了
		}
		if err := a.dk.remove(ctx, id, 30); err != nil {
			return i, err
		}
		if c.Config != nil {
			_ = a.st.dropMember(labelKey(c.Config.Labels))
		}
	}
	a.wake()
	return len(ids), nil
}

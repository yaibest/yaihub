// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"log/slog"
	"net"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

func joinHostPort(h string, p int) string { return net.JoinHostPort(h, strconv.Itoa(p)) }

// reconcileLoop 定时调和；有变化时立即再跑一次，但两次之间至少隔 200 毫秒。
func (s *Server) reconcileLoop(ctx context.Context) {
	s.scaler.reset()
	t := time.NewTicker(s.cfg.Tick)
	defer t.Stop()
	expiry := time.NewTimer(time.Hour) // 某个节点的心跳快要到期时提前醒来，不等下一轮
	defer expiry.Stop()
	for {
		start := time.Now()
		if err := s.reconcile(ctx); err != nil && ctx.Err() == nil {
			slog.Error("调和失败，稍后重试", "err", err)
		}
		d := time.Since(start)
		s.reconciled.Observe(d.Seconds())
		if d > time.Second {
			slog.Warn("调和耗时过长", "duration", d)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
		expiry.Reset(s.nodes.nextExpiry(s.cfg.LostAfter, start))
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-expiry.C:
		case <-s.kick:
		}
	}
}

// reconcile 执行一次：读状态 → 编排 → 写库 → 下发清单和快照。
func (s *Server) reconcile(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := s.nodes.flush(ctx); err != nil {
		return err
	}
	var w *World
	var events []PlanEvent
	var models *modelPlan
	err := s.locked(ctx, func(tx pgx.Tx) error {
		var err error
		if w, err = s.loadWorld(ctx, tx); err != nil {
			return err
		}
		if err = s.loadDemand(ctx, tx, w); err != nil {
			return err
		}
		p := &Planner{W: w, LostAfter: s.cfg.LostAfter, Grace: s.cfg.ReconnectGrace, Scaler: s.scaler}
		p.Since, p.Events = s.watch.trust(w, s.cfg.LostAfter)
		p.Run()
		events = p.Events
		if _, err = saveWorld(ctx, tx, w); err != nil {
			return err
		}
		models, err = s.planModels(ctx, tx, w)
		return err
	})
	if err != nil {
		return err
	}
	blocked := map[string]string{}
	for _, d := range w.Deployments {
		if d.Blocked != "" {
			blocked[d.Name] = d.Blocked
		}
		if d.scaled {
			s.wake() // 马上让温备顶上，或让多出来的排空
		}
	}
	s.blockedMu.Lock()
	s.blocked = blocked
	s.blockedMu.Unlock()
	for _, e := range events {
		s.emit(ctx, e.Level, e.Object, e.Reason, e.Message)
	}
	// 先告诉网关再告诉节点：停止容器之前，网关应该已经不再转发。
	snap, err := s.buildSnapshot(ctx, w)
	if err != nil {
		return err
	}
	if err := s.gateways.push(w, snap); err != nil {
		return err
	}
	if err := s.trackFallbacks(ctx, w); err != nil {
		slog.Warn("记录备用目标的使用情况失败，稍后重试", "err", err)
	}
	if err := s.trackOverloads(ctx, w); err != nil {
		slog.Warn("记录过载的服务失败，稍后重试", "err", err)
	}
	return s.buildManifests(ctx, w, models)
}

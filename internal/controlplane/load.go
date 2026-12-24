// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
)

// loadWorld 读出整个集群的状态。修订只读当前的和仍有副本在用的。
func (s *Server) loadWorld(ctx context.Context, q store.Querier) (*World, error) {
	w := &World{Now: time.Now(), Settings: s.globalSettings(), Nodes: map[string]*Node{}, Cached: map[string]map[string]bool{}}
	nodes, err := store.Many[Node](ctx, q, `SELECT * FROM nodes`)
	if err != nil {
		return nil, err
	}
	began := s.startedAt()
	for i := range nodes {
		n := &nodes[i]
		n.LastSeen = s.nodes.lastSeen(n.Name, n.LastSeen)
		// 控制面刚启动时节点还没来得及重连，不能立刻判失联。
		if n.State != api.NodeLost && (n.LastSeen == nil || n.LastSeen.Before(began)) {
			n.LastSeen = &began
		}
		w.Nodes[n.Name] = n
	}
	if err := attachPools(ctx, q, slices.Collect(maps.Values(w.Nodes))...); err != nil {
		return nil, err
	}
	devices, err := store.Many[Device](ctx, q, `SELECT * FROM devices ORDER BY node, idx, uuid`)
	if err != nil {
		return nil, err
	}
	for i := range devices {
		if n := w.Nodes[devices[i].Node]; n != nil {
			d := &devices[i]
			var ok bool
			if d.other, ok = s.metrics.otherMemory(n.Name, d.UUID); !ok && !d.Missing {
				d.measuring = s.nodes.measuring(n.Name)
			}
			n.Devices = append(n.Devices, d)
		}
	}
	if err := loadDeployments(ctx, q, w, ""); err != nil {
		return nil, err
	}
	if err := loadProjects(ctx, q, w); err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT node, model_id FROM cache_entries WHERE state='complete'`)
	if err != nil {
		return nil, err
	}
	var node, model string
	if _, err = pgx.ForEachRow(rows, []any{&node, &model}, func() error {
		if w.Cached[node] == nil {
			w.Cached[node] = map[string]bool{}
		}
		w.Cached[node][model] = true
		return nil
	}); err != nil {
		return nil, err
	}
	w.Inflight, w.Gateways = s.gateways.inflight()
	return w, nil
}

// loadDeployments 读部署、修订、副本、成员；name 为空时读全部。
func loadDeployments(ctx context.Context, q store.Querier, w *World, name string) error {
	deps, err := store.Many[Deployment](ctx, q, `SELECT * FROM deployments WHERE $1='' OR name=$1 ORDER BY created_at, name`, name)
	if err != nil {
		return err
	}
	byName := map[string]*Deployment{}
	for i := range deps {
		deps[i].Revisions = map[int]*Revision{}
		byName[deps[i].Name] = &deps[i]
		w.Deployments = append(w.Deployments, &deps[i])
	}
	revs, err := store.Many[Revision](ctx, q, `SELECT v.* FROM revisions v JOIN deployments d ON d.name=v.deployment
		WHERE ($1='' OR d.name=$1) AND (v.number=d.revision OR EXISTS (SELECT 1 FROM replicas r WHERE r.deployment=v.deployment AND r.revision=v.number))`, name)
	if err != nil {
		return err
	}
	for i := range revs {
		if d := byName[revs[i].Deployment]; d != nil {
			d.Revisions[revs[i].Number] = &revs[i]
		}
	}
	reps, err := store.Many[Replica](ctx, q, `SELECT * FROM replicas WHERE $1='' OR deployment=$1 ORDER BY deployment, idx, created_at, id`, name)
	if err != nil {
		return err
	}
	byID := map[string]*Replica{}
	for i := range reps {
		byID[reps[i].ID] = &reps[i]
		w.Replicas = append(w.Replicas, &reps[i])
	}
	mems, err := store.Many[Member](ctx, q, `SELECT m.* FROM members m JOIN replicas r ON r.id=m.replica_id WHERE $1='' OR r.deployment=$1 ORDER BY replica_id, rank`, name)
	if err != nil {
		return err
	}
	for i := range mems {
		if r := byID[mems[i].ReplicaID]; r != nil {
			r.Members = append(r.Members, &mems[i])
		}
	}
	return nil
}

// saveWorld 把调和改过的部分写回数据库。成员的观测字段由状态上报写入，这里只增删成员行。
func saveWorld(ctx context.Context, tx pgx.Tx, w *World) (changed bool, err error) {
	b := &pgx.Batch{}
	for _, n := range w.Nodes {
		if n.dirty {
			b.Queue(`UPDATE nodes SET state=$2, lost_at=$3, migrate_after=$4 WHERE name=$1`, n.Name, n.State, n.LostAt, n.MigrateAfter)
		}
	}
	for _, r := range w.Replicas {
		switch {
		case r.gone && r.isNew:
			continue
		case r.gone:
			b.Queue(`DELETE FROM replicas WHERE id=$1`, r.ID)
			continue
		case r.isNew:
			b.Queue(`INSERT INTO replicas (id, deployment, idx, revision, state, generation, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
				r.ID, r.Deployment, r.Index, r.Revision, r.State, r.Generation, r.CreatedAt)
		case !r.dirty:
			continue
		}
		b.Queue(`UPDATE replicas SET state=$2, reason=$3, diagnosis=$4, generation=$5, replaces=$6, avoid_devices=$7, place_reasons=$8, ready_at=$9, drain_deadline=$10, drain_started=$11, dist_port=$12, restarts=$13, standby=$14 WHERE id=$1`,
			r.ID, r.State, r.Reason, r.Diagnosis, r.Generation, r.Replaces, nonNil(r.AvoidDevices), nonNil(r.PlaceReasons), r.ReadyAt, r.DrainDeadline, r.DrainStarted, r.DistPort, r.Restarts, r.Standby)
		if r.replaceMembers {
			b.Queue(`DELETE FROM members WHERE replica_id=$1`, r.ID)
			for _, m := range r.Members {
				b.Queue(`INSERT INTO members (replica_id, rank, node, devices) VALUES ($1,$2,$3,$4)`, r.ID, m.Rank, m.Node, m.Devices)
			}
		}
	}
	for _, d := range w.Deployments {
		if d.gone {
			b.Queue(`DELETE FROM deployments WHERE name=$1`, d.Name)
		}
	}
	if b.Len() == 0 {
		return false, nil
	}
	return true, tx.SendBatch(ctx, b).Close()
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

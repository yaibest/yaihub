// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
)

// defaultPool 是节点加入时所在的资源池，不能删除。
const defaultPool = "default"

type pool struct {
	Name           string          `db:"name"`
	Version        int64           `db:"version"`
	Description    string          `db:"description"`
	Settings       api.EnvSettings `db:"settings"`
	GatewayAddress string          `db:"gateway_address"`
	CreatedAt      time.Time       `db:"created_at"`
	UpdatedAt      time.Time       `db:"updated_at"`
}

// attachPools 把资源池一级的配置挂到节点上，供逐层合并。
func attachPools(ctx context.Context, q store.Querier, nodes ...*Node) error {
	ps, err := store.Many[pool](ctx, q, `SELECT * FROM pools`)
	if err != nil {
		return err
	}
	by := map[string]api.EnvSettings{}
	for _, p := range ps {
		by[p.Name] = p.Settings
	}
	for _, n := range nodes {
		n.PoolSettings = by[n.Pool]
	}
	return nil
}

// poolSnapshot 从完整快照裁出某个资源池自己的网关要的部分：只有这个池里的副本，和能用这个池的项目的服务。
// pool 为空是共用网关，拿完整快照。
func poolSnapshot(snap *pb.GatewaySnapshot, w *World, pool string) *pb.GatewaySnapshot {
	if pool == "" {
		return snap
	}
	inPool := map[string]bool{}
	for _, r := range w.Replicas {
		ok := len(r.Members) > 0
		for _, m := range r.Members {
			n := w.Nodes[m.Node]
			ok = ok && n != nil && n.Pool == pool
		}
		inPool[r.ID] = ok
	}
	out := proto.CloneOf(snap)
	for _, d := range out.Deployments {
		d.Replicas = slices.DeleteFunc(d.Replicas, func(r *pb.GwReplica) bool { return !inPool[r.Id] })
	}
	out.Services = slices.DeleteFunc(out.Services, func(v *pb.GwService) bool { return !w.Projects[w.ServiceProject[v.Name]].allows(pool) })
	keepExternals(out)
	return out
}

func (s *Server) poolViews(ctx context.Context, name string) ([]api.Pool, error) {
	type row struct {
		pool
		Nodes    []string `db:"nodes"`
		Gateways []string `db:"gateways"`
		Projects []string `db:"projects"`
		Devices  int      `db:"devices"`
		Used     int      `db:"used"`
	}
	rows, err := store.Many[row](ctx, s.db, `SELECT p.*,
		(SELECT coalesce(array_agg(n.name ORDER BY n.name), '{}') FROM nodes n WHERE n.pool=p.name) AS nodes,
		(SELECT coalesce(array_agg(g.id ORDER BY g.id), '{}') FROM gateways g WHERE g.pool=p.name AND g.last_seen>now()-interval '2 minutes') AS gateways,
		(SELECT coalesce(array_agg(x.name ORDER BY x.name), '{}') FROM projects x WHERE p.name=ANY(x.pools) AND ($2::text[] IS NULL OR x.name=ANY($2))) AS projects,
		(SELECT count(*) FROM devices d JOIN nodes n ON n.name=d.node WHERE n.pool=p.name) AS devices,
		(SELECT count(DISTINCT u) FROM members m JOIN replicas r ON r.id=m.replica_id JOIN nodes n ON n.name=m.node, unnest(m.devices) u
			WHERE n.pool=p.name AND r.state<>'waiting' AND NOT (r.state='failed' AND m.node_state='gone')) AS used
		FROM pools p WHERE $1='' OR p.name=$1 ORDER BY p.name`, name, scopeOf(ctx))
	if err != nil {
		return nil, err
	}
	out := make([]api.Pool, 0, len(rows))
	for _, p := range rows {
		out = append(out, api.Pool{Name: p.Name, Version: p.Version, Description: p.Description, Settings: p.Settings, GatewayAddress: p.GatewayAddress,
			Nodes: p.Nodes, Gateways: p.Gateways, Projects: p.Projects, Devices: p.Devices, DevicesUsed: p.Used, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt})
	}
	return out, nil
}

func (s *Server) poolView(ctx context.Context, name string) (api.Pool, error) {
	vs, err := s.poolViews(ctx, name)
	if err != nil {
		return api.Pool{}, err
	}
	if len(vs) == 0 {
		return api.Pool{}, notFound("资源池", name)
	}
	return vs[0], nil
}

// ListPools 列出资源池。
func (s *Server) ListPools(w http.ResponseWriter, r *http.Request) {
	out, err := s.poolViews(r.Context(), "")
	reply(w, r, http.StatusOK, out, err)
}

// GetPool 返回一个资源池。
func (s *Server) GetPool(w http.ResponseWriter, r *http.Request, name string) {
	out, err := s.poolView(r.Context(), name)
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) putPool(ctx context.Context, in api.PoolInput, create bool) (api.Pool, error) {
	obj := "pool/" + in.Name
	auditOf(ctx).object = obj
	if !objectRe.MatchString(in.Name) {
		return api.Pool{}, invalid("资源池%s", objectRule)
	}
	if in.GatewayAddress != "" {
		if u, err := url.Parse(in.GatewayAddress); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return api.Pool{}, invalid("网关地址应为 http:// 或 https:// 开头的地址")
		}
	}
	if err := checkEnv(ctx, s.db, in.Settings); err != nil {
		return api.Pool{}, err
	}
	reason, msg := "PoolCreated", "创建了资源池"
	if create {
		tag, err := s.db.Exec(ctx, `INSERT INTO pools (name, description, settings, gateway_address) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`, in.Name, in.Description, in.Settings, in.GatewayAddress)
		if err != nil {
			return api.Pool{}, err
		}
		if tag.RowsAffected() == 0 {
			return api.Pool{}, conflict("资源池 %s 已存在", in.Name)
		}
	} else {
		if in.Version == 0 {
			return api.Pool{}, invalid("更新时要带上 version")
		}
		old, err := store.One[pool](ctx, s.db, `SELECT * FROM pools WHERE name=$1`, in.Name)
		if err != nil {
			return api.Pool{}, orNotFound(err, "资源池", in.Name)
		}
		tag, err := s.db.Exec(ctx, `UPDATE pools SET version=version+1, description=$3, settings=$4, gateway_address=$5, updated_at=now() WHERE name=$1 AND version=$2`, in.Name, in.Version, in.Description, in.Settings, in.GatewayAddress)
		if err != nil {
			return api.Pool{}, err
		}
		if tag.RowsAffected() == 0 {
			return api.Pool{}, staleVersion("资源池", in.Name)
		}
		reason = "PoolUpdated"
		msg = changeSummary(diffFields(api.PoolInput{Description: old.Description, Settings: old.Settings, GatewayAddress: old.GatewayAddress},
			api.PoolInput{Description: in.Description, Settings: in.Settings, GatewayAddress: in.GatewayAddress}))
		auditOf(ctx).detail = msg
	}
	s.emit(ctx, api.LevelInfo, obj, reason, msg)
	s.wake()
	return s.poolView(ctx, in.Name)
}

// CreatePool 新建资源池。
func (s *Server) CreatePool(w http.ResponseWriter, r *http.Request) {
	var in api.PoolInput
	err := readJSON(w, r, &in)
	var out api.Pool
	if err == nil {
		out, err = s.putPool(r.Context(), in, true)
	}
	reply(w, r, http.StatusCreated, out, err)
}

// UpdatePool 修改资源池的说明、配置和网关地址。
func (s *Server) UpdatePool(w http.ResponseWriter, r *http.Request, name string) {
	var in api.PoolInput
	err := readJSON(w, r, &in)
	var out api.Pool
	if err == nil {
		in.Name = name
		out, err = s.putPool(r.Context(), in, false)
	}
	reply(w, r, http.StatusOK, out, err)
}

// DeletePool 删除没有节点、也没有项目引用的资源池。
func (s *Server) DeletePool(w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	auditOf(ctx).object = "pool/" + name
	err := func() error {
		if name == defaultPool {
			return invalid("默认资源池不能删除")
		}
		return s.locked(ctx, func(tx pgx.Tx) error {
			for _, t := range [][2]string{{"节点", `SELECT coalesce(array_agg(name ORDER BY name), '{}') FROM nodes WHERE pool=$1`}, {"项目", `SELECT coalesce(array_agg(name ORDER BY name), '{}') FROM projects WHERE $1=ANY(pools)`}} {
				var used []string
				if err := tx.QueryRow(ctx, t[1], name).Scan(&used); err != nil {
					return err
				}
				if len(used) > 0 {
					return conflict("%s %s 还在使用这个资源池，请先改掉", t[0], strings.Join(used, "、"))
				}
			}
			tag, err := tx.Exec(ctx, `DELETE FROM pools WHERE name=$1`, name)
			if err == nil && tag.RowsAffected() == 0 {
				return notFound("资源池", name)
			}
			return err
		})
	}()
	if err == nil {
		s.emit(ctx, api.LevelInfo, "pool/"+name, "PoolDeleted", "删除了资源池")
		s.wake()
	}
	noContent(w, r, err)
}

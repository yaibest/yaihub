// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// 节点代理的分批升级，见设计 13“自身升级”：先升级一批，停下等人确认，再逐台升级其余；任何一台失败就停。

// upgradeSettle 是升级后观察多久才算成功。
const upgradeSettle = 10 * time.Second

type nodeUpgrade struct {
	ID        string            `db:"id"`
	Image     string            `db:"image"`
	State     string            `db:"state"`
	Nodes     []api.UpgradeNode `db:"nodes"`
	CreatedBy string            `db:"created_by"`
	CreatedAt time.Time         `db:"created_at"`
	UpdatedAt time.Time         `db:"updated_at"`
}

func (u *nodeUpgrade) view() api.NodeUpgrade {
	return api.NodeUpgrade{Id: u.ID, Image: u.Image, State: api.NodeUpgradeState(u.State), Nodes: u.Nodes, CreatedBy: u.CreatedBy, CreatedAt: u.CreatedAt, UpdatedAt: u.UpdatedAt}
}

const activeUpgrade = `state IN ('canary','waiting','rolling')`

// ListNodeUpgrades 列出最近的分批升级。
func (s *Server) ListNodeUpgrades(w http.ResponseWriter, r *http.Request) {
	us, err := store.Many[nodeUpgrade](r.Context(), s.db, `SELECT * FROM node_upgrades ORDER BY created_at DESC LIMIT 20`)
	out := []api.NodeUpgrade{}
	for i := range us {
		out = append(out, us[i].view())
	}
	reply(w, r, http.StatusOK, out, err)
}

// CreateNodeUpgrade 开始一次分批升级。
func (s *Server) CreateNodeUpgrade(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.NodeUpgrade, error) {
		var in api.NodeUpgradeInput
		if err := readJSON(w, r, &in); err != nil {
			return api.NodeUpgrade{}, err
		}
		ctx := r.Context()
		if in.Image == "" {
			return api.NodeUpgrade{}, invalid("请填写新的节点代理镜像")
		}
		u := nodeUpgrade{ID: wire.ReplicaID(), Image: in.Image, State: "canary", CreatedBy: actor(ctx)}
		auditOf(ctx).object = "node-upgrade/" + u.ID
		err := s.locked(ctx, func(tx pgx.Tx) error {
			var busy bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM node_upgrades WHERE `+activeUpgrade+`)`).Scan(&busy); err != nil {
				return err
			}
			if busy {
				return conflict("已有一次升级在进行，请等它结束或先取消")
			}
			ns, err := store.Many[struct {
				Name  string        `db:"name"`
				State api.NodeState `db:"state"`
			}](ctx, tx, `SELECT name, state FROM nodes ORDER BY name`)
			if err != nil {
				return err
			}
			known := map[string]api.NodeState{}
			var all []string
			for _, n := range ns {
				known[n.Name] = n.State
				all = append(all, n.Name)
			}
			names := in.Nodes
			if len(names) == 0 {
				names = all
			}
			canary := in.Canary
			if len(canary) == 0 && len(names) > 0 {
				canary = names[:1]
			}
			for _, n := range canary {
				if !slices.Contains(names, n) {
					return invalid("先升级的节点 %s 不在要升级的节点里", n)
				}
			}
			for _, first := range []bool{true, false} {
				for _, n := range names {
					if _, ok := known[n]; !ok {
						return notFound("节点", n)
					}
					if slices.Contains(canary, n) == first && !slices.ContainsFunc(u.Nodes, func(x api.UpgradeNode) bool { return x.Node == n }) {
						u.Nodes = append(u.Nodes, api.UpgradeNode{Node: n, Canary: first, State: api.UpgradePending})
					}
				}
			}
			if len(u.Nodes) == 0 {
				return invalid("还没有节点")
			}
			return tx.QueryRow(ctx, `INSERT INTO node_upgrades (id, image, state, nodes, created_by) VALUES ($1,$2,$3,$4,$5) RETURNING created_at, updated_at`, u.ID, u.Image, u.State, u.Nodes, u.CreatedBy).Scan(&u.CreatedAt, &u.UpdatedAt)
		})
		if err != nil {
			return api.NodeUpgrade{}, err
		}
		s.emit(ctx, api.LevelInfo, "node-upgrade/"+u.ID, "NodeUpgradeStarted", fmt.Sprintf("开始分批升级 %d 台节点的节点代理到 %s", len(u.Nodes), u.Image))
		return u.view(), nil
	}()
	reply(w, r, http.StatusCreated, out, err)
}

// NodeUpgradeAction 确认继续，或取消。
func (s *Server) NodeUpgradeAction(w http.ResponseWriter, r *http.Request, id string) {
	out, err := func() (api.NodeUpgrade, error) {
		var in api.NodeUpgradeAction
		if err := readJSON(w, r, &in); err != nil {
			return api.NodeUpgrade{}, err
		}
		ctx := r.Context()
		auditOf(ctx).object, auditOf(ctx).detail = "node-upgrade/"+id, string(in.Action)
		from, to := []string{"waiting"}, "rolling"
		switch in.Action {
		case api.UpgradeContinue:
		case api.UpgradeCancel:
			from, to = []string{"canary", "waiting", "rolling"}, "cancelled"
		default:
			return api.NodeUpgrade{}, invalid("不支持的操作 %q", in.Action)
		}
		u, err := store.One[nodeUpgrade](ctx, s.db, `UPDATE node_upgrades SET state=$2, updated_at=now() WHERE id=$1 AND state=ANY($3) RETURNING *`, id, to, from)
		if errors.Is(err, store.ErrNotFound) {
			return api.NodeUpgrade{}, conflict("这次升级不存在，或现在的状态不能执行这个操作")
		}
		return u.view(), err
	}()
	reply(w, r, http.StatusOK, out, err)
}

// upgradeLoop 推进进行中的分批升级，一次一台。换主之后从数据库里的进度接着做。
func (s *Server) upgradeLoop(ctx context.Context) {
	for {
		if err := s.upgradeStep(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("推进节点升级失败，稍后重试", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *Server) upgradeStep(ctx context.Context) error {
	u, err := store.One[nodeUpgrade](ctx, s.db, `SELECT * FROM node_upgrades WHERE state IN ('canary','rolling') ORDER BY created_at LIMIT 1`)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	i := slices.IndexFunc(u.Nodes, func(n api.UpgradeNode) bool {
		return (n.State == api.UpgradePending || n.State == api.UpgradeRunning) && (n.Canary || u.State == "rolling")
	})
	if i < 0 {
		next, reason, msg := "done", "NodeUpgradeDone", fmt.Sprintf("%d 台节点的节点代理都已升级", len(u.Nodes))
		if u.State == "canary" && slices.ContainsFunc(u.Nodes, func(n api.UpgradeNode) bool { return !n.Canary }) {
			next, reason, msg = "waiting", "NodeUpgradeWaiting", "第一批节点已升级，确认没问题后请继续升级其余节点"
		}
		return s.setUpgrade(ctx, &u, next, api.LevelGood, reason, msg)
	}
	n := &u.Nodes[i]
	n.State, n.Message = api.UpgradeRunning, ""
	if err := s.saveUpgradeNodes(ctx, &u); err != nil {
		return err
	}
	job := s.upgradeJob(u.Image)
	err = s.markBusy(ctx, n.Node, upgradeTitle)
	if err == nil {
		err = s.finishNodeJob(ctx, n.Node, upgradeTitle, func(ctx context.Context, name string) error {
			if err := job(ctx, name); err != nil {
				return err
			}
			// 新版本要能一直连着，才算成功。
			time.Sleep(min(upgradeSettle, 5*s.cfg.Tick))
			if s.nodes.conn(name) == nil {
				return errors.New("升级后的节点代理又断开了")
			}
			return nil
		})
	}
	if ctx.Err() != nil {
		return ctx.Err() // 换主了，由新的主实例接着做
	}
	if err != nil {
		n.State, n.Message = api.UpgradeFailed, err.Error()
		for k := range u.Nodes {
			if u.Nodes[k].State == api.UpgradePending {
				u.Nodes[k].State = api.UpgradeSkipped
			}
		}
		if err := s.saveUpgradeNodes(ctx, &u); err != nil {
			return err
		}
		return s.setUpgrade(ctx, &u, "failed", api.LevelSerious, "NodeUpgradeFailed", fmt.Sprintf("节点 %s 升级失败，其余节点不再升级：%s", n.Node, n.Message))
	}
	n.State = api.UpgradeDone
	return s.saveUpgradeNodes(ctx, &u)
}

func (s *Server) saveUpgradeNodes(ctx context.Context, u *nodeUpgrade) error {
	_, err := s.db.Exec(ctx, `UPDATE node_upgrades SET nodes=$2, updated_at=now() WHERE id=$1`, u.ID, u.Nodes)
	return err
}

// setUpgrade 改状态；期间被取消时不覆盖。
func (s *Server) setUpgrade(ctx context.Context, u *nodeUpgrade, state string, l api.Level, reason, msg string) error {
	tag, err := s.db.Exec(ctx, `UPDATE node_upgrades SET state=$2, updated_at=now() WHERE id=$1 AND state=$3`, u.ID, state, u.State)
	if err == nil && tag.RowsAffected() > 0 {
		s.emit(ctx, l, "node-upgrade/"+u.ID, reason, msg)
	}
	return err
}

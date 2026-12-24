// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/version"
	"github.com/yaibest/yaihub/internal/wire"
)

// nodeRow 比调度用的 Node 多出只用于展示的列。
type nodeRow struct {
	Node
	AgentVersion   string            `db:"agent_version"`
	Images         []api.ImageEntry  `db:"images"`
	Connectivity   []api.CheckResult `db:"connectivity"`
	ConnectivityAt *time.Time        `db:"connectivity_at"`
	Acceptance     []api.CheckResult `db:"acceptance"`
	AcceptanceAt   *time.Time        `db:"acceptance_at"`
	CreatedAt      time.Time         `db:"created_at"`
}

func (s *Server) node(ctx context.Context, q store.Querier, name string) (*Node, error) {
	n, err := store.One[Node](ctx, q, `SELECT * FROM nodes WHERE name=$1`, name)
	if err != nil {
		return nil, orNotFound(err, "节点", name)
	}
	return &n, attachPools(ctx, q, &n)
}

// nodeViews 返回节点；name 为空时返回全部，此时省略体积大的明细。
func (s *Server) nodeViews(ctx context.Context, name string) ([]api.Node, error) {
	rows, err := store.Many[nodeRow](ctx, s.db, `SELECT * FROM nodes WHERE $1='' OR name=$1 ORDER BY name`, name)
	if err != nil {
		return nil, err
	}
	devs, err := store.Many[Device](ctx, s.db, `SELECT * FROM devices WHERE $1='' OR node=$1 ORDER BY node, idx, uuid`, name)
	if err != nil {
		return nil, err
	}
	type holder struct {
		UUID       string `db:"uuid"`
		Deployment string `db:"deployment"`
		Replica    string `db:"id"`
		Project    string `db:"project"`
	}
	hs, err := store.Many[holder](ctx, s.db, `SELECT unnest(m.devices) AS uuid, r.deployment, r.id, p.project FROM members m JOIN replicas r ON r.id=m.replica_id JOIN deployments p ON p.name=r.deployment
		WHERE ($1='' OR m.node=$1) AND r.state<>'waiting' AND NOT (r.state='failed' AND m.node_state='gone')`, name)
	if err != nil {
		return nil, err
	}
	held := map[string]holder{}
	for _, h := range hs {
		held[h.UUID] = h
	}
	var busyNodes []string
	if err := s.db.QueryRow(ctx, `SELECT coalesce(array_agg(DISTINCT m.node), '{}') FROM members m JOIN replicas r ON r.id=m.replica_id WHERE r.state NOT IN ('stopping','failed') OR m.node_state<>'gone'`).Scan(&busyNodes); err != nil {
		return nil, err
	}
	byNode := map[string][]api.Device{}
	for _, d := range devs {
		v := d.Info
		v.Uuid, v.Index, v.Health, v.HealthReason, v.ManualFault, v.Missing = d.UUID, d.Index, d.Health, d.HealthReason, d.ManualFault, d.Missing
		if d.Broken() {
			v.Health = api.DeviceFaulty
		}
		v.Deployment, v.Replica = held[d.UUID].Deployment, held[d.UUID].Replica
		if v.Replica != "" && !sees(ctx, held[d.UUID].Project) {
			v.Deployment, v.Replica, v.Hidden = "", "", true // 只说明卡被占着，不说是谁
		}
		s.metrics.deviceStats(d.Node, &v)
		byNode[d.Node] = append(byNode[d.Node], v)
	}
	out := make([]api.Node, 0, len(rows))
	for i := range rows {
		n := &rows[i]
		v := api.Node{Name: n.Name, Version: n.Version, State: n.State, Pool: n.Pool, Cordoned: n.Cordoned, Draining: n.Draining, Labels: n.Labels,
			DataAddress: n.address(), AgentVersion: n.AgentVersion, LastSeen: deref(s.nodes.lastSeen(n.Name, n.LastSeen)), CreatedAt: n.CreatedAt,
			Devices: nonNil(byNode[n.Name]), Busy: n.Busy, Settings: n.Settings, Inventory: n.Inventory,
			ConnectivityAt: deref(n.ConnectivityAt), AcceptanceAt: deref(n.AcceptanceAt)}
		if n.Maintenance {
			v.State = api.NodeMaintenance
		} else if n.State == api.NodeLost {
			v.MigrateAt = deref(n.MigrateAfter)
		}
		v.Drained = !slices.Contains(busyNodes, n.Name)
		if name != "" {
			v.Images, v.Connectivity, v.Acceptance = n.Images, n.Connectivity, n.Acceptance
			ms, err := s.modelViews(ctx, "")
			if err != nil {
				return nil, err
			}
			for _, m := range ms {
				for _, c := range m.Caches {
					if c.Node == name {
						v.Caches = append(v.Caches, c)
					}
				}
			}
		} else {
			v.Inventory.DeviceLinks = nil
		}
		out = append(out, v)
	}
	return out, nil
}

// address 是网关访问副本用的地址，管理员指定的优先。
func (n *Node) address() string {
	if n.DataOverride != "" {
		return n.DataOverride
	}
	return n.DataAddress
}

func (s *Server) nodeView(ctx context.Context, name string) (api.Node, error) {
	vs, err := s.nodeViews(ctx, name)
	if err != nil {
		return api.Node{}, err
	}
	if len(vs) == 0 {
		return api.Node{}, notFound("节点", name)
	}
	return vs[0], nil
}

// CreateNodeToken 生成一次性加入命令。
func (s *Server) CreateNodeToken(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.NodeToken, error) {
		var in api.NodeTokenInput
		if r.ContentLength != 0 {
			if err := readJSON(w, r, &in); err != nil {
				return api.NodeToken{}, err
			}
		}
		if in.TtlMinutes <= 0 {
			in.TtlMinutes = 60
		}
		if in.TtlMinutes > 7*24*60 {
			return api.NodeToken{}, invalid("加入令牌最长有效 7 天")
		}
		auditOf(r.Context()).object = "node-token"
		t, exp := wire.NewSecret("yn-"), time.Now().Add(time.Duration(in.TtlMinutes)*time.Minute)
		if _, err := s.db.Exec(r.Context(), `INSERT INTO node_tokens (token_hash, created_by, expires_at) VALUES ($1,$2,$3)`, wire.HashKey(t), actor(r.Context()), exp); err != nil {
			return api.NodeToken{}, err
		}
		return api.NodeToken{Token: t, ExpiresAt: exp, Command: s.joinCommand(t)}, nil
	}()
	reply(w, r, http.StatusCreated, out, err)
}

func (s *Server) joinCommand(token string) string {
	image := s.cfg.NodeImage
	if image == "" {
		image = "ghcr.io/yaibest/yaihub-node:" + version.Version
	}
	return strings.Join([]string{
		"docker run -d --name yaihub-node --restart unless-stopped",
		"--network host --pid host --gpus all",
		"--cap-add NET_ADMIN --cpus 4 --memory 4g",
		"--log-opt max-size=50m --log-opt max-file=5",
		"-v /var/run/docker.sock:/var/run/docker.sock",
		"-v /var/lib/yaihub:/var/lib/yaihub",
		"-v /proc:/host/proc:ro -v /sys:/host/sys:ro",
		image + " --server " + s.cfg.PublicURL,
		"--token " + token,
		"--ca-sha256 " + s.ca.Fingerprint(),
	}, " \\\n  ")
}

// ListNodes 列出节点。
func (s *Server) ListNodes(w http.ResponseWriter, r *http.Request) {
	out, err := s.nodeViews(r.Context(), "")
	reply(w, r, http.StatusOK, out, err)
}

// GetNode 返回节点详情。
func (s *Server) GetNode(w http.ResponseWriter, r *http.Request, name string) {
	out, err := s.nodeView(r.Context(), name)
	reply(w, r, http.StatusOK, out, err)
}

// ListDevices 列出节点上的加速卡。
func (s *Server) ListDevices(w http.ResponseWriter, r *http.Request, name string) {
	n, err := s.nodeView(r.Context(), name)
	reply(w, r, http.StatusOK, n.Devices, err)
}

// UpdateNode 修改标签、数据面地址和节点一级的环境配置。
func (s *Server) UpdateNode(w http.ResponseWriter, r *http.Request, name string) {
	out, err := func() (api.Node, error) {
		var in api.NodeInput
		if err := readJSON(w, r, &in); err != nil {
			return api.Node{}, err
		}
		ctx := r.Context()
		auditOf(ctx).object = nodeObj(name)
		old, err := s.node(ctx, s.db, name)
		if err != nil {
			return api.Node{}, err
		}
		if in.DataAddress != "" && net.ParseIP(in.DataAddress) == nil {
			return api.Node{}, invalid("数据面地址应为 IP 地址：%q", in.DataAddress)
		}
		for k := range in.Labels {
			if k == "" || len(k) > 63 || strings.ContainsAny(k, " =,") {
				return api.Node{}, invalid("标签名不合法：%q", k)
			}
		}
		if err := checkEnv(ctx, s.db, in.Settings); err != nil {
			return api.Node{}, err
		}
		if in.Pool == "" {
			in.Pool = old.Pool
		}
		if err := checkNames(ctx, s.db, "资源池", "pools", []string{in.Pool}); err != nil {
			return api.Node{}, err
		}
		// 界面把当前地址原样提交回来时，不算管理员手动指定。
		override := in.DataAddress
		if old.DataOverride == "" && override == old.DataAddress {
			override = ""
		}
		if in.Labels == nil {
			in.Labels = map[string]string{}
		}
		tag, err := s.db.Exec(ctx, `UPDATE nodes SET labels=$3, settings=$4, data_address_override=$5, pool=$6, version=version+1 WHERE name=$1 AND version=$2`, name, in.Version, in.Labels, in.Settings, override, in.Pool)
		if err != nil {
			return api.Node{}, err
		}
		if tag.RowsAffected() == 0 {
			return api.Node{}, staleVersion("节点", name)
		}
		type cmp struct {
			Pool        string            `json:"pool"`
			Labels      map[string]string `json:"labels"`
			DataAddress string            `json:"dataAddress"`
			Settings    api.EnvSettings   `json:"settings"`
		}
		d := changeSummary(diffFields(cmp{old.Pool, old.Labels, old.DataOverride, old.Settings}, cmp{in.Pool, in.Labels, override, in.Settings}))
		auditOf(ctx).detail = d
		s.emit(ctx, api.LevelInfo, nodeObj(name), "NodeUpdated", d)
		s.wake()
		return s.nodeView(ctx, name)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// DeleteNode 移除节点。必须先排空；移除后它的证书立即失效。
func (s *Server) DeleteNode(w http.ResponseWriter, r *http.Request, name string, p api.DeleteNodeParams) {
	ctx := r.Context()
	auditOf(ctx).object = nodeObj(name)
	err := func() error {
		if _, err := s.node(ctx, s.db, name); err != nil {
			return err
		}
		check := func(tx pgx.Tx) error {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(DISTINCT r.id) FROM members m JOIN replicas r ON r.id=m.replica_id WHERE m.node=$1 AND r.state NOT IN ('stopping','failed')`, name).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return conflict("节点上还有 %d 个副本，请先排空", n)
			}
			return nil
		}
		if err := s.locked(ctx, check); err != nil {
			return err
		}
		if s.nodes.conn(name) != nil {
			if _, err := s.nodes.call(ctx, name, wire.CmdLeave, wire.LeaveArgs{CleanCache: p.CleanCache}, 5*time.Minute, nil); err != nil {
				return conflict("节点没有完成清理：%v。请稍后重试，或在节点上停掉节点代理后再移除", err)
			}
		}
		return s.locked(ctx, func(tx pgx.Tx) error {
			if err := check(tx); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `DELETE FROM nodes WHERE name=$1`, name)
			return err
		})
	}()
	if err == nil {
		s.nodes.disconnect(name)
		s.emit(ctx, api.LevelInfo, nodeObj(name), "NodeRemoved", "节点已移除")
		s.wake()
	}
	noContent(w, r, err)
}

// nodeActionRole 是每个操作要求的角色，与设计 13“节点上的操作”一致。
func nodeActionRole(a api.NodeActionAction) api.Role {
	switch a {
	case "connectivity":
		return api.RoleViewer
	case "upgrade":
		return api.RoleAdmin
	}
	return api.RoleOperator
}

// NodeAction 执行节点操作。
func (s *Server) NodeAction(w http.ResponseWriter, r *http.Request, name string) {
	out, err := func() (api.Node, error) {
		var in api.NodeAction
		if err := readJSON(w, r, &in); err != nil {
			return api.Node{}, err
		}
		ctx := r.Context()
		a := auditOf(ctx)
		a.object, a.detail = nodeObj(name), string(in.Action)
		if need := nodeActionRole(in.Action); !allowed(a.user.Role, need) {
			return api.Node{}, forbidden("需要“%s”角色", roleNames[need])
		}
		if err := s.nodeAction(ctx, name, in); err != nil {
			return api.Node{}, err
		}
		s.wake()
		return s.nodeView(ctx, name)
	}()
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) nodeAction(ctx context.Context, name string, in api.NodeAction) error {
	var msg string
	switch in.Action {
	case "connectivity":
		return s.startNodeJob(ctx, name, "连通性检查", s.connectivityJob)
	case "acceptance":
		n, err := s.nodeView(ctx, name)
		if err != nil {
			return err
		}
		if !n.Drained && n.State != api.NodeMaintenance {
			return conflict("验收会占用加速卡，只能在空闲或维护中的节点上运行；请先排空")
		}
		return s.startNodeJob(ctx, name, "节点验收", s.acceptanceJob)
	case "comm_test":
		return s.startCommTest(ctx, name, in.Nodes)
	case "upgrade":
		if in.Image == "" {
			return invalid("请填写新的节点代理镜像")
		}
		return s.startNodeJob(ctx, name, upgradeTitle, s.upgradeJob(in.Image))
	case "clean_orphans":
		return s.startNodeJob(ctx, name, "清理旧容器", func(ctx context.Context, name string) error {
			_, err := s.nodes.call(ctx, name, wire.CmdRemoveOrphans, struct{}{}, 5*time.Minute, nil)
			return err
		})
	}
	err := s.locked(ctx, func(tx pgx.Tx) error {
		n, err := s.node(ctx, tx, name)
		if err != nil {
			return err
		}
		set := func(q string) error {
			_, err := tx.Exec(ctx, `UPDATE nodes SET version=version+1, `+q+` WHERE name=$1`, name)
			return err
		}
		switch in.Action {
		case "cordon":
			msg = "封锁：不再接收新副本"
			return set(`cordoned=true`)
		case "uncordon":
			msg = "结束封锁，恢复接收副本"
			return set(`cordoned=false, draining=false`)
		case "drain":
			msg = "开始排空：副本逐个在别处就绪后再停掉这里的"
			return set(`cordoned=true, draining=true`)
		case "maintenance":
			var left int
			if err := tx.QueryRow(ctx, `SELECT count(DISTINCT r.id) FROM members m JOIN replicas r ON r.id=m.replica_id WHERE m.node=$1 AND r.state NOT IN ('stopping','failed')`, name).Scan(&left); err != nil {
				return err
			}
			if left > 0 {
				return conflict("节点上还有 %d 个副本，请先排空再进入维护", left)
			}
			msg = "进入维护，节点代理暂停调和"
			return set(`cordoned=true, maintenance=true`)
		case "resume":
			msg = "结束维护，恢复接收副本"
			return set(`maintenance=false, cordoned=false, draining=false`)
		case "migrate", "wait":
			if n.State != api.NodeLost {
				return conflict("节点没有失联")
			}
			if in.Action == "migrate" {
				msg = "立即开始迁移失联节点上的副本"
				return set(`migrate_after=now()`)
			}
			if in.Minutes <= 0 || in.Minutes > 24*60 {
				return invalid("minutes 应在 1–1440 之间")
			}
			msg = fmt.Sprintf("再等 %d 分钟才迁移", in.Minutes)
			_, err := tx.Exec(ctx, `UPDATE nodes SET version=version+1, migrate_after=now()+make_interval(mins => $2) WHERE name=$1`, name, in.Minutes)
			return err
		}
		return invalid("不支持的操作 %q", in.Action)
	})
	if err != nil {
		return err
	}
	s.emit(ctx, api.LevelInfo, nodeObj(name), "NodeAction", msg)
	return nil
}

// startNodeJob 在后台执行耗时的节点操作，期间节点标为忙。
func (s *Server) startNodeJob(ctx context.Context, name, title string, job func(context.Context, string) error) error {
	if err := s.markBusy(ctx, name, title); err != nil {
		return err
	}
	bg := context.WithoutCancel(ctx)
	go func() { _ = s.finishNodeJob(bg, name, title, job) }()
	return nil
}

func (s *Server) markBusy(ctx context.Context, name, title string) error {
	if s.nodes.conn(name) == nil {
		if _, err := s.node(ctx, s.db, name); err != nil {
			return err
		}
		return conflict("节点 %s 现在没有连接到控制面", name)
	}
	tag, err := s.db.Exec(ctx, `UPDATE nodes SET busy=$2 WHERE name=$1 AND busy=''`, name, title)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return conflict("节点正在执行另一个操作，请等它结束")
	}
	return nil
}

func (s *Server) finishNodeJob(ctx context.Context, name, title string, job func(context.Context, string) error) error {
	c, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	err := job(c, name)
	bg := context.WithoutCancel(ctx)
	if _, e := s.db.Exec(bg, `UPDATE nodes SET busy='' WHERE name=$1`, name); e != nil {
		slog.Error("清除节点忙标记失败", "node", name, "err", e)
	}
	if err != nil {
		s.emit(bg, api.LevelSerious, nodeObj(name), "NodeJobFailed", title+"失败："+err.Error())
		return err
	}
	s.emit(bg, api.LevelGood, nodeObj(name), "NodeJobDone", title+"已完成")
	return nil
}

const upgradeTitle = "升级节点代理"

// upgradeJob 升级一台节点的节点代理，引擎容器不受影响。
func (s *Server) upgradeJob(image string) func(context.Context, string) error {
	return func(ctx context.Context, name string) error {
		old := s.nodes.conn(name)
		_, err := s.nodes.call(ctx, name, wire.CmdUpgrade, wire.ImageArgs{Image: image}, 30*time.Minute, nil)
		if err != nil && s.nodes.conn(name) != old && s.waitReconnect(ctx, name, old, 2*time.Minute) {
			return nil // 旧节点代理退出时连接会断，新版本连上就算成功
		}
		return err
	}
}

// waitReconnect 等节点用新的连接连上来。
func (s *Server) waitReconnect(ctx context.Context, name string, old *nodeConn, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end) && ctx.Err() == nil; time.Sleep(500 * time.Millisecond) {
		if c := s.nodes.conn(name); c != nil && c != old {
			return true
		}
	}
	return false
}

func (s *Server) connectivityJob(ctx context.Context, name string) error {
	var probes []api.CheckResult
	r, err := s.nodes.call(ctx, name, wire.CmdConnectivity, struct{}{}, 2*time.Minute, func(p *pb.CommandResult) {
		var l wire.ProbeListen
		if json.Unmarshal(p.DataJson, &l) == nil && l.ProbeAddress != "" {
			probes = s.gateways.probe(ctx, l.ProbeAddress)
		}
	})
	if err != nil {
		return err
	}
	var checks []api.CheckResult
	if err := json.Unmarshal(r.DataJson, &checks); err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `UPDATE nodes SET connectivity=$2, connectivity_at=now() WHERE name=$1`, name, store.JSON(append(checks, probes...)))
	return err
}

func (s *Server) acceptanceJob(ctx context.Context, name string) error {
	r, err := s.nodes.call(ctx, name, wire.CmdAcceptance, struct{}{}, 40*time.Minute, func(p *pb.CommandResult) {
		_, _ = s.db.Exec(ctx, `UPDATE nodes SET busy=$2 WHERE name=$1 AND busy<>''`, name, "节点验收："+p.Message)
	})
	if err != nil {
		return err
	}
	var checks []api.CheckResult
	if err := json.Unmarshal(r.DataJson, &checks); err != nil {
		return err
	}
	if _, err = s.db.Exec(ctx, `UPDATE nodes SET acceptance=$2::jsonb || (SELECT coalesce(jsonb_agg(c), '[]') FROM jsonb_array_elements(acceptance) c WHERE c->>'name'=$3), acceptance_at=now() WHERE name=$1`, name, store.JSON(checks), launch.CommTestName); err != nil {
		return err
	}
	var failed []string
	for _, c := range checks {
		if !c.Ok && !c.Skipped {
			failed = append(failed, c.Name)
		}
	}
	if len(failed) > 0 {
		return errors.New("没有通过：" + strings.Join(failed, "、"))
	}
	return nil
}

// DeviceAction 把加速卡标记为故障，或在处理后恢复。
func (s *Server) DeviceAction(w http.ResponseWriter, r *http.Request, name, uuid string) {
	out, err := func() (api.Device, error) {
		var in api.DeviceAction
		if err := readJSON(w, r, &in); err != nil {
			return api.Device{}, err
		}
		ctx := r.Context()
		a := auditOf(ctx)
		a.object, a.detail = nodeObj(name)+"/device/"+uuid, string(in.Action)+" "+in.Reason
		d, err := store.One[Device](ctx, s.db, `SELECT * FROM devices WHERE node=$1 AND uuid=$2`, name, uuid)
		if err != nil {
			return api.Device{}, orNotFound(err, "加速卡", uuid)
		}
		switch in.Action {
		case "fault":
			reason := in.Reason
			if reason == "" {
				reason = "管理员手动标记"
			}
			if _, err = s.db.Exec(ctx, `UPDATE devices SET manual_fault=true, health_reason=$3 WHERE node=$1 AND uuid=$2`, name, uuid, reason); err == nil {
				s.emit(ctx, api.LevelWarn, nodeObj(name), "DeviceMarkedFaulty", fmt.Sprintf("加速卡 %d 被标记为故障：%s", d.Index, reason))
			}
		case "recover":
			if d.Missing {
				return api.Device{}, conflict("节点上仍然检测不到这张卡，不能恢复。请先处理硬件，再重启节点代理")
			}
			if d.Health == api.DeviceFaulty {
				return api.Device{}, conflict("这张卡现在仍报告故障：%s。请先处理硬件", d.Info.HealthReason)
			}
			if _, err = s.db.Exec(ctx, `UPDATE devices SET manual_fault=false, health_reason=coalesce(info->>'healthReason','') WHERE node=$1 AND uuid=$2`, name, uuid); err == nil {
				s.emit(ctx, api.LevelGood, nodeObj(name), "DeviceRecovered", fmt.Sprintf("加速卡 %d 已由管理员恢复，重新参与分配", d.Index))
			}
		default:
			return api.Device{}, invalid("不支持的操作 %q", in.Action)
		}
		if err != nil {
			return api.Device{}, err
		}
		s.wake()
		n, err := s.nodeView(ctx, name)
		for _, x := range n.Devices {
			if x.Uuid == uuid {
				return x, err
			}
		}
		return api.Device{}, err
	}()
	reply(w, r, http.StatusOK, out, err)
}

// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

type model struct {
	ID        string          `db:"id"`
	Source    api.ModelSource `db:"source"`
	Name      string          `db:"name"`
	Revision  string          `db:"revision"`
	Ref       api.ModelRef    `db:"ref"`
	Size      int64           `db:"size_bytes"`
	Files     []api.ModelFile `db:"files"`
	Mirror    string          `db:"mirror"`
	CreatedAt time.Time       `db:"created_at"`
}

type cacheRow struct {
	Node       string         `db:"node"`
	ModelID    string         `db:"model_id"`
	State      api.CacheState `db:"state"`
	Size       int64          `db:"size_bytes"`
	Done       int64          `db:"done_bytes"`
	Speed      int64          `db:"speed"`
	Message    string         `db:"message"`
	LastUsedAt *time.Time     `db:"last_used_at"`
	VerifiedAt *time.Time     `db:"verified_at"`
}

type cacheWant struct {
	Node       string `db:"node"`
	ModelID    string `db:"model_id"`
	Reason     string `db:"reason"` // pin、standby、warm
	Deployment string `db:"deployment"`
}

// modelPlan 是每台节点需要哪些模型，以及现在轮到谁下载。
type modelPlan struct {
	tasks   map[string][]*pb.ModelTask
	pinned  map[string][]string
	standby map[string][]string
}

func (p *modelPlan) fill(node string, m *pb.Manifest) {
	m.Models, m.PinnedModels, m.StandbyModels = p.tasks[node], p.pinned[node], p.standby[node]
}

// planModels 维护热备缓存的归属，并给下载排队：同一个模型同时最多由几台节点下载。
func (s *Server) planModels(ctx context.Context, tx pgx.Tx, w *World) (*modelPlan, error) {
	wants, err := store.Many[cacheWant](ctx, tx, `SELECT node, model_id, reason, deployment FROM cache_wants ORDER BY created_at, node`)
	if err != nil {
		return nil, err
	}
	rows, err := store.Many[cacheRow](ctx, tx, `SELECT * FROM cache_entries`)
	if err != nil {
		return nil, err
	}
	state := map[string]map[string]api.CacheState{}
	for _, r := range rows {
		if state[r.ModelID] == nil {
			state[r.ModelID] = map[string]api.CacheState{}
		}
		state[r.ModelID][r.Node] = r.State
	}
	refs := map[string]api.ModelRef{}
	specs := map[string]*api.DeploymentSpec{} // 模型 → 需要它的部署，下载时用它的环境配置
	need := map[string][]string{}             // 模型 → 按优先顺序排列的节点
	add := func(id, node string) {
		if id != "" && !slices.Contains(need[id], node) {
			need[id] = append(need[id], node)
		}
	}
	running := map[string]map[string]bool{} // 模型 → 运行它的节点
	for _, r := range w.Replicas {
		if r.gone || r.State == api.ReplicaStopping || r.State == api.ReplicaFailed {
			continue
		}
		d := w.deployment(r.Deployment)
		if d == nil || d.Revisions[r.Revision] == nil {
			continue
		}
		v := d.Revisions[r.Revision]
		refs[v.ModelID], specs[v.ModelID] = v.Spec.Model, &v.Spec
		for _, m := range r.Members {
			add(v.ModelID, m.Node)
			if running[v.ModelID] == nil {
				running[v.ModelID] = map[string]bool{}
			}
			running[v.ModelID][m.Node] = true
		}
		for _, a := range v.Spec.Adapters { // 适配器和模型一样下载，不做热备
			id := wire.ModelID(a.Model)
			if id == "" {
				continue
			}
			refs[id], specs[id] = a.Model, &v.Spec
			for _, m := range r.Members {
				add(id, m.Node)
			}
		}
	}
	b := &pgx.Batch{}
	wants = s.planStandby(w, wants, running, state, b)
	plan := &modelPlan{tasks: map[string][]*pb.ModelTask{}, pinned: map[string][]string{}, standby: map[string][]string{}}
	for _, x := range wants {
		if w.Nodes[x.Node] == nil {
			continue
		}
		add(x.ModelID, x.Node)
		if d := w.deployment(x.Deployment); specs[x.ModelID] == nil && d != nil && d.Revisions[d.Revision] != nil {
			specs[x.ModelID] = &d.Revisions[d.Revision].Spec
		}
		switch x.Reason {
		case "pin":
			plan.pinned[x.Node] = append(plan.pinned[x.Node], x.ModelID)
		case "standby":
			plan.standby[x.Node] = append(plan.standby[x.Node], x.ModelID)
		case "warm":
			if state[x.ModelID][x.Node] == api.CacheComplete { // 预热完成，以后按普通缓存清理
				b.Queue(`DELETE FROM cache_wants WHERE node=$1 AND model_id=$2 AND reason='warm'`, x.Node, x.ModelID)
			}
		}
	}
	if b.Len() > 0 {
		if err := tx.SendBatch(ctx, b).Close(); err != nil {
			return nil, err
		}
	}
	var missing []string
	for id := range need {
		if _, ok := refs[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		ms, err := store.Many[model](ctx, tx, `SELECT * FROM models WHERE id=ANY($1)`, missing)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			refs[m.ID] = m.Ref
		}
	}
	limit := w.Settings.MaxParallelDownloads
	if limit <= 0 {
		limit = 2
	}
	for _, id := range catalog.SortedKeys(need) {
		ref, ok := refs[id]
		if !ok {
			continue
		}
		active := 0
		for _, n := range need[id] {
			if st := state[id][n]; st == api.CacheDownloading || st == api.CacheVerifying {
				active++
			}
		}
		for _, n := range need[id] {
			st := state[id][n]
			env, _ := s.effective(w.Nodes[n], specs[id])
			t := &pb.ModelTask{ModelId: id, ModelJson: store.JSON(ref), SettingsJson: store.JSON(env)}
			switch {
			case st == api.CacheComplete || st == api.CacheDownloading || st == api.CacheVerifying:
				t.Go = true
			case w.Nodes[n] == nil || w.Nodes[n].State != api.NodeOnline:
			case active < limit:
				t.Go = true
				active++
			}
			plan.tasks[n] = append(plan.tasks[n], t)
		}
	}
	for n := range plan.tasks {
		slices.SortFunc(plan.tasks[n], func(a, b *pb.ModelTask) int { return cmp.Compare(a.ModelId, b.ModelId) })
	}
	return plan, nil
}

// planStandby 让每个部署在运行副本的节点之外保留若干台有完整缓存的节点。
func (s *Server) planStandby(w *World, wants []cacheWant, running map[string]map[string]bool, state map[string]map[string]api.CacheState, b *pgx.Batch) []cacheWant {
	var keep []cacheWant
	have := map[string][]cacheWant{}
	for _, x := range wants {
		if x.Reason == "standby" {
			have[x.Deployment] = append(have[x.Deployment], x)
		} else {
			keep = append(keep, x)
		}
	}
	drop := func(x cacheWant) {
		b.Queue(`DELETE FROM cache_wants WHERE node=$1 AND model_id=$2 AND reason='standby' AND deployment=$3`, x.Node, x.ModelID, x.Deployment)
	}
	for _, d := range w.Deployments {
		old := have[d.Name]
		delete(have, d.Name)
		v := d.Revisions[d.Revision]
		n := 0
		if v != nil && v.ModelID != "" && !d.Deleting && d.Want > 0 {
			env, _ := s.effective(nil, &v.Spec)
			n = deref(env.StandbyCaches)
			if v.Spec.StandbyCaches != nil {
				n = *v.Spec.StandbyCaches
			}
		}
		chosen := map[string]bool{}
		usable := func(name string) bool {
			nd := w.Nodes[name]
			return nd != nil && nd.State == api.NodeOnline && !nd.Maintenance && !nd.Draining && !running[v.ModelID][name] && matches(nd, v)
		}
		for _, x := range old {
			if n > len(chosen) && x.ModelID == v.ModelID && usable(x.Node) {
				chosen[x.Node] = true
				keep = append(keep, x)
			} else {
				drop(x)
			}
		}
		// 副本重启、重新调度时会有一会儿没有节点在运行：这时不新增，但已有的留着，免得清掉后又重新下载。
		if len(chosen) >= n || len(running[v.ModelID]) == 0 {
			continue
		}
		var cand []string
		for _, name := range catalog.SortedKeys(w.Nodes) {
			// 磁盘快满的节点不新增热备：刚下载完就要清理别的缓存，来回折腾。
			if !chosen[name] && usable(name) && (state[v.ModelID][name] == api.CacheComplete || !s.diskTight(w.Nodes[name])) {
				cand = append(cand, name)
			}
		}
		// 已有缓存的优先，其次剩余空间大的。
		slices.SortStableFunc(cand, func(a, c string) int {
			x, y := state[v.ModelID][a] == api.CacheComplete, state[v.ModelID][c] == api.CacheComplete
			if x != y {
				if x {
					return -1
				}
				return 1
			}
			return cmp.Compare(w.Nodes[c].Inventory.Disk.FreeBytes, w.Nodes[a].Inventory.Disk.FreeBytes)
		})
		for _, name := range cand[:min(len(cand), n-len(chosen))] {
			x := cacheWant{Node: name, ModelID: v.ModelID, Reason: "standby", Deployment: d.Name}
			keep = append(keep, x)
			b.Queue(`INSERT INTO cache_wants (node, model_id, reason, deployment) VALUES ($1,$2,'standby',$3) ON CONFLICT DO NOTHING`, name, v.ModelID, d.Name)
		}
	}
	for _, xs := range have { // 部署已经删除
		for _, x := range xs {
			drop(x)
		}
	}
	return keep
}

// diskTight 表示节点放模型的磁盘已超过高水位。
func (s *Server) diskTight(n *Node) bool {
	env, _ := s.effective(n, nil)
	d := n.Inventory.Disk
	return d.TotalBytes > 0 && (d.TotalBytes-d.FreeBytes)*100 > d.TotalBytes*int64(env.CacheHighWatermark)
}

// matches 判断节点以后能不能运行这个修订：标签满足，且有合适的卡，不管现在是否空闲。
func matches(n *Node, v *Revision) bool {
	req, err := NewRequest(v)
	if err != nil {
		return false
	}
	c := *n
	c.Cordoned = false
	if nodeReject(&c, req) != "" {
		return false
	}
	count := 0
	for _, d := range n.Devices {
		if deviceReject(d, req) == "" {
			count++
		}
	}
	if req.Groups > 1 && req.MultiNode {
		return count >= req.TP // 可以拆成多个成员
	}
	return count >= req.Devices
}

// ---------- 接口 ----------

func (s *Server) modelViews(ctx context.Context, id string) ([]api.ModelVersion, error) {
	ms, err := store.Many[model](ctx, s.db, `SELECT * FROM models WHERE $1='' OR id=$1 ORDER BY created_at DESC`, id)
	if err != nil {
		return nil, err
	}
	rows, err := store.Many[cacheRow](ctx, s.db, `SELECT * FROM cache_entries WHERE $1='' OR model_id=$1 ORDER BY node`, id)
	if err != nil {
		return nil, err
	}
	wants, err := store.Many[cacheWant](ctx, s.db, `SELECT node, model_id, reason, deployment FROM cache_wants WHERE $1='' OR model_id=$1 ORDER BY node`, id)
	if err != nil {
		return nil, err
	}
	w := &World{}
	if err := loadDeployments(ctx, s.db, w, ""); err != nil {
		return nil, err
	}
	var nodes int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM nodes`).Scan(&nodes); err != nil {
		return nil, err
	}
	usedOn := map[string]map[string]bool{}
	users := map[string][]string{}
	standby := map[string]int{}
	for _, d := range w.Deployments {
		if v := d.Revisions[d.Revision]; v != nil && v.ModelID != "" {
			name := d.Name
			if !sees(ctx, d.Project) {
				name = "（其他项目的部署）"
			}
			if !slices.Contains(users[v.ModelID], name) {
				users[v.ModelID] = append(users[v.ModelID], name)
			}
			env, _ := s.effective(nil, &v.Spec)
			n := deref(env.StandbyCaches)
			if v.Spec.StandbyCaches != nil {
				n = *v.Spec.StandbyCaches
			}
			standby[v.ModelID] = max(standby[v.ModelID], n)
		}
	}
	for _, r := range w.Replicas {
		d := w.deployment(r.Deployment)
		if d == nil || d.Revisions[r.Revision] == nil || !r.holdsDevices() {
			continue
		}
		mid := d.Revisions[r.Revision].ModelID
		if usedOn[mid] == nil {
			usedOn[mid] = map[string]bool{}
		}
		for _, m := range r.Members {
			usedOn[mid][m.Node] = true
		}
	}
	reason := map[string]map[string]bool{}
	for _, x := range wants {
		k := x.ModelID + "@" + x.Node
		if reason[k] == nil {
			reason[k] = map[string]bool{}
		}
		reason[k][x.Reason] = true
	}
	caches := map[string][]api.CacheEntry{}
	seen := map[string]bool{}
	entry := func(r cacheRow) api.CacheEntry {
		k := r.ModelID + "@" + r.Node
		seen[k] = true
		e := api.CacheEntry{ModelId: r.ModelID, Node: r.Node, State: r.State, SizeBytes: r.Size, DoneBytes: r.Done, BytesPerSecond: r.Speed, Message: r.Message,
			LastUsedAt: deref(r.LastUsedAt), VerifiedAt: deref(r.VerifiedAt), Pinned: reason[k]["pin"], Use: "idle"}
		switch {
		case usedOn[r.ModelID][r.Node]:
			e.Use = "used"
		case e.Pinned:
			e.Use = "pinned"
		case reason[k]["standby"]:
			e.Use = "standby"
		}
		return e
	}
	for _, r := range rows {
		caches[r.ModelID] = append(caches[r.ModelID], entry(r))
	}
	for _, x := range wants { // 已经安排、节点还没开始的
		if k := x.ModelID + "@" + x.Node; !seen[k] {
			caches[x.ModelID] = append(caches[x.ModelID], entry(cacheRow{Node: x.Node, ModelID: x.ModelID, State: api.CacheQueued}))
		}
	}
	out := make([]api.ModelVersion, 0, len(ms))
	for _, m := range ms {
		v := api.ModelVersion{Id: m.ID, Source: m.Source, Name: m.Name, Revision: m.Revision, SizeBytes: m.Size, Mirror: m.Mirror, CreatedAt: m.CreatedAt,
			Caches: nonNil(caches[m.ID]), UsedBy: users[m.ID]}
		if id != "" {
			v.Files = m.Files
		}
		if len(v.UsedBy) > 0 {
			// 没有别的节点可放时不算缺：单机永远满足不了。
			v.StandbyWanted = min(standby[m.ID], max(nodes-len(usedOn[m.ID]), 0))
			for i := range v.Caches {
				if c := &v.Caches[i]; c.State == api.CacheComplete && c.Use != "used" {
					v.StandbyReady++
				}
			}
			v.StandbyReady = min(v.StandbyReady, v.StandbyWanted)
		}
		for i := range v.Caches {
			v.Caches[i].ModelName = m.Name
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) modelView(ctx context.Context, id string) (api.ModelVersion, error) {
	vs, err := s.modelViews(ctx, id)
	if err != nil || id == "" {
		return api.ModelVersion{}, err
	}
	if len(vs) == 0 {
		return api.ModelVersion{}, notFound("模型", id)
	}
	return vs[0], nil
}

// ListModels 列出模型版本。
func (s *Server) ListModels(w http.ResponseWriter, r *http.Request) {
	out, err := s.modelViews(r.Context(), "")
	reply(w, r, http.StatusOK, out, err)
}

// GetModel 返回模型详情，包括文件清单。
func (s *Server) GetModel(w http.ResponseWriter, r *http.Request, id string) {
	out, err := s.modelView(r.Context(), id)
	reply(w, r, http.StatusOK, out, err)
}

// IdentifyModel 识别模型，只提示。
func (s *Server) IdentifyModel(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.ModelHints, error) {
		var in api.ModelRef
		if err := readJSON(w, r, &in); err != nil {
			return api.ModelHints{}, err
		}
		if err := checkSecret(r.Context(), s.db, in.TokenSecret, api.SecretToken); err != nil {
			return api.ModelHints{}, err
		}
		env, _ := s.effective(nil, nil)
		h := s.identify(r.Context(), in, env, "")
		s.recommend(r.Context(), &h, in)
		world, err := s.loadWorld(r.Context(), s.db)
		if err == nil {
			h.SuggestedDevices = suggestDevices(&h, world)
		}
		return h, err
	}()
	reply(w, r, http.StatusOK, out, err)
}

// AddModel 提前下载到指定节点，或从节点本地目录导入。
func (s *Server) AddModel(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.ModelVersion, error) {
		var in api.ModelAdd
		if err := readJSON(w, r, &in); err != nil {
			return api.ModelVersion{}, err
		}
		ctx := r.Context()
		auditOf(ctx).object = "model/" + in.Model.Id
		for _, n := range in.Nodes {
			if _, err := s.node(ctx, s.db, n); err != nil {
				return api.ModelVersion{}, err
			}
		}
		if len(in.Nodes) == 0 {
			return api.ModelVersion{}, invalid("请选择至少一台节点")
		}
		if in.ImportPath != "" {
			return s.importModel(ctx, in)
		}
		if in.Model.Source != api.SourceHuggingFace && in.Model.Source != api.SourceModelScope {
			return api.ModelVersion{}, invalid("提前下载只支持 huggingface 和 modelscope；本地目录请用导入")
		}
		if err := checkSpec(ctx, s.db, &api.DeploymentSpec{Model: in.Model}, &api.EngineVersionSpec{}); err != nil {
			return api.ModelVersion{}, err
		}
		env, _ := s.effective(nil, nil)
		ref, _, err := s.pinModel(ctx, in.Model, env)
		if err != nil {
			return api.ModelVersion{}, err
		}
		id := wire.ModelID(ref)
		reason := "warm"
		if in.Pin {
			reason = "pin"
		}
		err = s.db.Tx(ctx, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO models (id, source, name, revision, ref) VALUES ($1,$2,$3,$4,$5) ON CONFLICT (id) DO UPDATE SET ref=excluded.ref`, id, ref.Source, ref.Id, ref.Revision, ref); err != nil {
				return err
			}
			for _, n := range in.Nodes {
				if _, err := tx.Exec(ctx, `INSERT INTO cache_wants (node, model_id, reason) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, n, id, reason); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return api.ModelVersion{}, err
		}
		s.emit(ctx, api.LevelInfo, "model/"+ref.Id, "DownloadRequested", fmt.Sprintf("安排下载到 %s", strings.Join(in.Nodes, "、")))
		s.wake()
		return s.modelView(ctx, id)
	}()
	reply(w, r, http.StatusCreated, out, err)
}

func (s *Server) importModel(ctx context.Context, in api.ModelAdd) (api.ModelVersion, error) {
	ref := in.Model
	ref.Source = api.SourceImported
	if ref.Revision == "" {
		ref.Revision = "imported-" + time.Now().UTC().Format("20060102-150405")
	}
	if err := checkSpec(ctx, s.db, &api.DeploymentSpec{Model: ref}, &api.EngineVersionSpec{}); err != nil {
		return api.ModelVersion{}, err
	}
	if !strings.HasPrefix(in.ImportPath, "/") {
		return api.ModelVersion{}, invalid("importPath 应为节点上的绝对路径")
	}
	if in.SharedDir != "" && len(in.Nodes) != 1 {
		return api.ModelVersion{}, invalid("导入到共享目录时只选一台节点，其他节点会直接读取")
	}
	if in.SharedDir != "" && in.Pin {
		return api.ModelVersion{}, invalid("共享目录里的模型不会被清理，不需要固定")
	}
	id := wire.ModelID(ref)
	for _, n := range in.Nodes {
		if s.nodes.conn(n) == nil {
			return api.ModelVersion{}, conflict("节点 %s 现在没有连接，无法导入", n)
		}
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO models (id, source, name, revision, ref) VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, id, ref.Source, ref.Id, ref.Revision, ref); err != nil {
		return api.ModelVersion{}, err
	}
	// 计算几百 GB 文件的校验和可能要很久，放到后台做，结果写成事件和缓存状态。
	bg := context.WithoutCancel(ctx)
	for _, n := range in.Nodes {
		if in.Pin {
			if _, err := s.db.Exec(ctx, `INSERT INTO cache_wants (node, model_id, reason) VALUES ($1,$2,'pin') ON CONFLICT DO NOTHING`, n, id); err != nil {
				return api.ModelVersion{}, err
			}
		}
		go func() {
			_, err := s.nodes.call(bg, n, wire.CmdModelImport, wire.ImportArgs{ModelID: id, Path: in.ImportPath, Ref: ref, SharedDir: in.SharedDir}, 12*time.Hour, nil)
			if err != nil {
				s.emit(bg, api.LevelSerious, "model/"+ref.Id, "ImportFailed", fmt.Sprintf("在 %s 上导入失败：%v", n, err))
				return
			}
			s.emit(bg, api.LevelGood, "model/"+ref.Id, "Imported", fmt.Sprintf("已导入到 %s，版本 %s", strings.TrimSpace(n+" "+in.SharedDir), ref.Revision))
		}()
	}
	return s.modelView(ctx, id)
}

// DeleteModel 删除模型版本和各节点上的缓存。
func (s *Server) DeleteModel(w http.ResponseWriter, r *http.Request, id string) {
	noContent(w, r, func() error {
		ctx := r.Context()
		m, err := s.modelView(ctx, id)
		if err != nil {
			return err
		}
		auditOf(ctx).object = "model/" + m.Name + "@" + m.Revision
		var used []string
		if err := s.db.QueryRow(ctx, `SELECT coalesce(array_agg(DISTINCT v.deployment), '{}') FROM revisions v JOIN deployments d ON d.name=v.deployment
			WHERE v.model_id=$1 AND (v.number=d.revision OR EXISTS (SELECT 1 FROM replicas p WHERE p.deployment=v.deployment AND p.revision=v.number))`, id).Scan(&used); err != nil {
			return err
		}
		if len(used) > 0 && scopeOf(ctx) != nil {
			used = nonNil(m.UsedBy)
		}
		if len(used) > 0 {
			return conflict("模型正被部署 %s 使用，不能删除", strings.Join(used, "、"))
		}
		if _, err := s.db.Exec(ctx, `DELETE FROM cache_wants WHERE model_id=$1`, id); err != nil {
			return err
		}
		if err := s.reconcile(ctx); err != nil { // 先让节点知道不再需要它
			return err
		}
		for _, c := range m.Caches {
			if c.State == api.CacheQueued {
				continue
			}
			if _, err := s.nodes.call(ctx, c.Node, wire.CmdCacheDelete, wire.CacheArgs{ModelID: id}, 2*time.Minute, nil); err != nil {
				return conflict("节点 %s 上的缓存没有删掉：%v。请等节点恢复后再试", c.Node, err)
			}
		}
		if _, err := s.db.Exec(ctx, `DELETE FROM models WHERE id=$1`, id); err != nil {
			return err
		}
		s.emit(ctx, api.LevelInfo, "model/"+m.Name, "ModelDeleted", "删除了版本 "+m.Revision)
		return nil
	}())
}

// CacheAction 固定、取消固定、重新校验、删除或下载某台节点上的缓存。
func (s *Server) CacheAction(w http.ResponseWriter, r *http.Request, id, node string) {
	out, err := func() (api.ModelVersion, error) {
		var in api.CacheAction
		if err := readJSON(w, r, &in); err != nil {
			return api.ModelVersion{}, err
		}
		ctx := r.Context()
		m, err := s.modelView(ctx, id)
		if err != nil {
			return m, err
		}
		if _, err := s.node(ctx, s.db, node); err != nil {
			return m, err
		}
		a := auditOf(ctx)
		a.object, a.detail = "model/"+m.Name+"@"+m.Revision, string(in.Action)+" "+node
		want := func(reason string) error {
			_, err := s.db.Exec(ctx, `INSERT INTO cache_wants (node, model_id, reason) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, node, id, reason)
			return err
		}
		var msg string
		switch in.Action {
		case "pin":
			msg, err = "固定在 "+node, want("pin")
		case "download":
			msg, err = "安排下载到 "+node, want("warm")
		case "unpin":
			msg = "取消固定在 " + node
			_, err = s.db.Exec(ctx, `DELETE FROM cache_wants WHERE node=$1 AND model_id=$2 AND reason='pin'`, node, id)
		case "verify":
			msg = "在 " + node + " 上重新校验"
			bg := context.WithoutCancel(ctx)
			go func() {
				if _, err := s.nodes.call(bg, node, wire.CmdCacheVerify, wire.CacheArgs{ModelID: id}, 12*time.Hour, nil); err != nil {
					s.emit(bg, api.LevelSerious, "model/"+m.Name, "VerifyFailed", fmt.Sprintf("在 %s 上校验没有通过：%v", node, err))
				} else {
					s.emit(bg, api.LevelGood, "model/"+m.Name, "Verified", "在 "+node+" 上校验通过")
				}
			}()
		case "delete":
			i := slices.IndexFunc(m.Caches, func(c api.CacheEntry) bool { return c.Node == node })
			if i >= 0 && m.Caches[i].Use == "used" {
				return m, conflict("%s 上有副本正在使用这份缓存，不能删除", node)
			}
			if i >= 0 && m.Caches[i].Pinned {
				return m, conflict("这份缓存已固定在 %s，请先取消固定", node)
			}
			if _, err = s.db.Exec(ctx, `DELETE FROM cache_wants WHERE node=$1 AND model_id=$2`, node, id); err != nil {
				return m, err
			}
			msg = "删除了 " + node + " 上的缓存"
			_, err = s.nodes.call(ctx, node, wire.CmdCacheDelete, wire.CacheArgs{ModelID: id}, 2*time.Minute, nil)
			if err != nil {
				err = conflict("删除失败：%v", err)
			}
		default:
			return m, invalid("不支持的操作 %q", in.Action)
		}
		if err != nil {
			return m, err
		}
		s.emit(ctx, api.LevelInfo, "model/"+m.Name, "CacheChanged", msg)
		s.wake()
		return s.modelView(ctx, id)
	}()
	reply(w, r, http.StatusOK, out, err)
}

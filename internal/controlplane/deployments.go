// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

var objectRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,61}[a-z0-9])?$`)

const objectRule = "名字只能包含小写字母、数字和 . _ -，以字母或数字开头和结尾，最长 63 个字符"

var (
	envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	pipRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(\[[A-Za-z0-9,._-]+\])?==[A-Za-z0-9][A-Za-z0-9.+!_-]*$`)
	aptRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]*(=[A-Za-z0-9.+:~-]+)?$`)
)

// checkSpec 只校验平台自己需要的字段。引擎参数原样透传，不判断模型是否支持。
func checkSpec(ctx context.Context, q store.Querier, sp *api.DeploymentSpec, ev *api.EngineVersionSpec) error {
	m := &sp.Model
	if !m.Source.Valid() {
		return invalid("model.source 应为 huggingface、modelscope、local 或 imported")
	}
	if m.Id == "" {
		return invalid("请填写 model.id")
	}
	if m.Source == api.SourceLocal {
		if !strings.HasPrefix(m.Id, "/") || strings.Contains(m.Id, "..") {
			return invalid("本地模型的 model.id 应为节点上的绝对路径")
		}
	} else if strings.HasPrefix(m.Id, "/") || strings.Contains(m.Id, "..") || strings.ContainsAny(m.Id, " ?#%\\") {
		return invalid("model.id 应为“组织/仓库”这样的仓库名：%q", m.Id)
	}
	if m.Source == api.SourceImported && m.Revision == "" {
		return invalid("导入的模型要写明 model.revision")
	}
	if _, err := catalog.ResolveLayout(sp.Resources); err != nil {
		return invalid("resources：%v", err)
	}
	if sp.MaxSessions < 0 || sp.MaxSessions > 100_000 {
		return invalid("maxSessions 应在 0–100000 之间，0 表示不限")
	}
	if err := checkAdapters(ctx, q, sp, ev); err != nil {
		return err
	}
	if b := sp.Resources.MemoryBudget; b != "" {
		if l, _ := catalog.ResolveLayout(sp.Resources); l.Devices() > 1 {
			return invalid("填了显存预算就是共享一张卡，不能再用多张卡；请去掉 memoryBudget 或 devices、layout")
		}
		if _, err := catalog.EngineMemory(ev, sp.Resources); err != nil {
			return invalid("resources：%v", err)
		}
	} else if sp.Resources.MemoryOverhead != "" {
		return invalid("resources.memoryOverhead 只在填了 memoryBudget 时有用")
	}
	for k, v := range map[string]string{"resources.memoryBudget": sp.Resources.MemoryBudget, "resources.memory": sp.Resources.Memory, "resources.shmSize": sp.Resources.ShmSize} {
		if v != "" {
			if _, err := catalog.ParseSize(v); err != nil {
				return invalid("%s：%v", k, err)
			}
		}
	}
	if sp.Resources.Cpus < 0 {
		return invalid("resources.cpus 不能是负数")
	}
	for k, v := range map[string]string{"startupTimeout": sp.StartupTimeout, "drainTimeout": sp.DrainTimeout, "stallTimeout": sp.StallTimeout} {
		if v != "" {
			if d, err := time.ParseDuration(v); err != nil || d <= 0 {
				return invalid("%s 应为 30m、90s 这样的时长：%q", k, v)
			}
		}
	}
	if sp.StandbyCaches != nil && *sp.StandbyCaches < 0 {
		return invalid("standbyCaches 不能是负数")
	}
	for k := range sp.Env {
		if !envNameRe.MatchString(k) {
			return invalid("环境变量名不合法：%q", k)
		}
	}
	for k, ref := range sp.EnvSecrets {
		if !envNameRe.MatchString(k) {
			return invalid("环境变量名不合法：%q", k)
		}
		if err := checkSecret(ctx, q, ref, ""); err != nil {
			return err
		}
	}
	for _, p := range sp.Extras.Pip {
		if !pipRe.MatchString(p) {
			return invalid("额外依赖必须写明版本号，例如 einops==0.8.1：%q", p)
		}
	}
	for _, p := range sp.Extras.Apt {
		if !aptRe.MatchString(p) {
			return invalid("系统软件包名不合法：%q", p)
		}
	}
	if err := checkSecret(ctx, q, m.TokenSecret, api.SecretToken); err != nil {
		return err
	}
	if e := sp.Settings; e.ReplicaPorts != "" || e.DistPorts != "" {
		return invalid("端口区间只能在全局、资源池或节点上设置")
	}
	if err := checkEnv(ctx, q, sp.Settings); err != nil {
		return err
	}
	if !sp.TrustRemoteCode && catalog.UsesRemoteCode(ev, sp.Args) {
		return invalid("额外参数里打开了远程代码。这会在容器里执行模型仓库里的代码；确认来源可信后，请设置 trustRemoteCode: true")
	}
	return nil
}

func getEngineVersion(ctx context.Context, q store.Querier, engine, version string) (*engineVersion, error) {
	ev, err := store.One[engineVersion](ctx, q, `SELECT * FROM engine_versions WHERE engine=$1 AND name=$2`, engine, version)
	if err != nil {
		return nil, orNotFound(err, "引擎版本", engine+" "+version)
	}
	return &ev, nil
}

func currentRevision(ctx context.Context, q store.Querier, dep string) (*Deployment, *Revision, error) {
	d, err := store.One[Deployment](ctx, q, `SELECT * FROM deployments WHERE name=$1`, dep)
	if err != nil {
		return nil, nil, orNotFound(err, "部署", dep)
	}
	v, err := store.One[Revision](ctx, q, `SELECT * FROM revisions WHERE deployment=$1 AND number=$2`, dep, d.Revision)
	return &d, &v, err
}

// change 是一次部署修改在写库之前算好的全部内容。
type change struct {
	in       api.DeploymentInput
	old      *Deployment
	oldRev   *Revision
	want     int
	priority int
	warm     int
	inflight int
	auto     *api.Autoscale
	newRev   *Revision // 为空表示不产生新修订
	kind     string
	vision   *bool
	changes  []api.FieldChange
	warnings []string
}

func sameSpec(a, b api.DeploymentSpec) bool { return bytes.Equal(store.JSON(a), store.JSON(b)) }

// planChangeWith 校验输入，算出会改什么。不联网，不写库。fresh 是同一次提交里还没写库的引擎版本。
func (s *Server) planChangeWith(ctx context.Context, fresh map[string]*engineVersion, in api.DeploymentInput) (*change, *engineVersion, error) {
	q := s.db
	if !objectRe.MatchString(in.Name) {
		return nil, nil, invalid("部署%s", objectRule)
	}
	var err error
	ev := fresh[in.Spec.Engine+" "+in.Spec.EngineVersion]
	if ev == nil {
		if ev, err = getEngineVersion(ctx, q, in.Spec.Engine, in.Spec.EngineVersion); err != nil {
			return nil, nil, err
		}
	}
	if err := checkSpec(ctx, q, &in.Spec, &ev.Spec); err != nil {
		return nil, nil, err
	}
	c := &change{in: in, want: 1}
	c.old, c.oldRev, err = currentRevision(ctx, q, in.Name)
	old := ""
	if err == nil {
		old = c.old.Project
	}
	var e *apiError
	if errors.As(err, &e) && e.code == "not_found" {
		c.old, c.oldRev = nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	if c.in.Project, err = resolveProject(ctx, q, in.Project, old); err != nil {
		return nil, nil, err
	}
	if err := checkSecretProject(ctx, q, c.in.Project, &in.Spec); err != nil {
		return nil, nil, err
	}
	if c.old != nil {
		if c.old.Deleting {
			return nil, nil, conflict("部署 %s 正在删除，请等它删完再重新创建", in.Name)
		}
		c.want, c.priority, c.warm, c.inflight, c.auto = c.old.Want, c.old.Priority, c.old.Warm, c.old.MaxInflight, c.old.Autoscale
	}
	if in.Priority != nil {
		c.priority = *in.Priority
	}
	if in.WarmStandby != nil {
		c.warm = *in.WarmStandby
	}
	if in.MaxInflight != nil {
		c.inflight = *in.MaxInflight
	}
	if c.inflight < 0 || c.inflight > maxInflightLimit {
		return nil, nil, invalid("maxInflight 应在 0–%d 之间，0 表示不限", maxInflightLimit)
	}
	if c.warm < 0 || c.warm > 100 {
		return nil, nil, invalid("温备副本数应在 0–100 之间")
	}
	if c.priority < -100 || c.priority > 100 {
		return nil, nil, invalid("优先级应在 -100 到 100 之间")
	}
	if err := s.planAutoscale(ctx, c); err != nil {
		return nil, nil, err
	}
	if c.in.Replicas != nil {
		c.want = *c.in.Replicas
	}
	if c.want < 0 || c.want > maxReplicas {
		return nil, nil, invalid("副本数应在 0–%d 之间", maxReplicas)
	}
	if c.old == nil {
		c.changes = diffFields(struct{}{}, in.Spec)
		c.newRev = &Revision{Number: 1}
	} else {
		if !sameSpec(in.Spec, c.oldRev.Input) && !sameSpec(in.Spec, c.oldRev.Spec) {
			c.changes = diffFields(c.oldRev.Input, in.Spec)
			c.newRev = &Revision{}
		}
		if from, to := autoscaleText(c.old.Autoscale), autoscaleText(c.auto); from != to {
			c.changes = append(c.changes, api.FieldChange{Field: "autoscale", From: from, To: to})
		}
		if c.want != c.old.Want {
			c.changes = append(c.changes, api.FieldChange{Field: "replicas", From: fmt.Sprint(c.old.Want), To: fmt.Sprint(c.want)})
		}
		if c.warm != c.old.Warm {
			c.changes = append(c.changes, api.FieldChange{Field: "warmStandby", From: fmt.Sprint(c.old.Warm), To: fmt.Sprint(c.warm)})
		}
		if c.priority != c.old.Priority {
			c.changes = append(c.changes, api.FieldChange{Field: "priority", From: fmt.Sprint(c.old.Priority), To: fmt.Sprint(c.priority)})
		}
		if c.inflight != c.old.MaxInflight {
			c.changes = append(c.changes, api.FieldChange{Field: "maxInflight", From: fmt.Sprint(c.old.MaxInflight), To: fmt.Sprint(c.inflight)})
		}
	}
	if c.newRev != nil {
		c.newRev.Deployment, c.newRev.Input, c.newRev.Spec, c.newRev.Engine, c.newRev.EngineYAML = in.Name, in.Spec, in.Spec, ev.Spec, ev.YAML
		c.newRev.Image, c.newRev.CreatedBy = ev.Spec.Image, actor(ctx)
		if in.Spec.Image != "" {
			c.newRev.Image = in.Spec.Image
		}
	}
	return c, ev, nil
}

// pin 把模型分支名和镜像标签固定下来。会联网，不能在持锁时调用。
func (s *Server) pin(ctx context.Context, c *change) error {
	if c.newRev == nil {
		return nil
	}
	env, _ := s.effective(nil, &c.in.Spec)
	// 模型没换时沿用原来固定的版本，避免只改一个参数却换了权重。
	if c.oldRev != nil && bytes.Equal(store.JSON(c.oldRev.Input.Model), store.JSON(c.in.Spec.Model)) {
		c.newRev.Spec.Model = c.oldRev.Spec.Model
		c.kind, c.vision = c.old.Kind, c.old.Vision
	} else {
		ref, info, err := s.pinModel(ctx, c.in.Spec.Model, env)
		if err != nil {
			return err
		}
		c.newRev.Spec.Model = ref
		c.kind, c.vision = string(taskTypes[info.Task]), s.seesImages(ctx, ref, env)
	}
	c.newRev.ModelID = wire.ModelID(c.newRev.Spec.Model)
	if err := s.pinAdapters(ctx, c, env); err != nil {
		return err
	}
	if c.oldRev != nil && strings.HasPrefix(c.oldRev.Image, c.newRev.Image+"@") {
		c.newRev.Image = c.oldRev.Image
		return nil
	}
	img, warn := s.pinImage(ctx, c.newRev.Image, env)
	c.newRev.Image = img
	if warn != "" {
		c.warnings = append(c.warnings, warn)
	}
	return nil
}

// commit 写库。expect 大于 0 时检查乐观锁。
func commit(ctx context.Context, tx pgx.Tx, c *change, expect int64) error {
	name := c.in.Name
	if c.newRev != nil && c.newRev.ModelID != "" {
		m := c.newRev.Spec.Model
		if _, err := tx.Exec(ctx, `INSERT INTO models (id, source, name, revision, ref) VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, c.newRev.ModelID, m.Source, m.Id, m.Revision, m); err != nil {
			return err
		}
	}
	if err := commitAdapters(ctx, tx, c); err != nil {
		return err
	}
	if c.old == nil {
		tag, err := tx.Exec(ctx, `INSERT INTO deployments (name, replicas, revision, allow_downtime, kind, priority, warm_standby, project, vision, max_inflight, autoscale) VALUES ($1,$2,1,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT DO NOTHING`, name, c.want, c.in.AllowDowntime, c.kind, c.priority, c.warm, c.in.Project, c.vision, c.inflight, c.auto)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return conflict("部署 %s 已存在", name)
		}
	} else {
		if expect > 0 && expect != c.old.Version {
			return staleVersion("部署", name)
		}
		if len(c.changes) == 0 && c.in.AllowDowntime == c.old.AllowDowntime {
			return nil
		}
		rev := c.old.Revision
		if c.newRev != nil {
			if err := tx.QueryRow(ctx, `SELECT max(number)+1 FROM revisions WHERE deployment=$1`, name).Scan(&rev); err != nil {
				return err
			}
			c.newRev.Number = rev
		} else {
			c.kind, c.vision = c.old.Kind, c.old.Vision
		}
		// 没有写明副本数时按库里现在的数算：自动扩缩可能刚改过。
		least, most := 0, maxReplicas
		if c.in.Replicas != nil {
			least, most = c.want, c.want
		} else if c.auto != nil {
			least, most = c.auto.Min, c.auto.Max
		}
		tag, err := tx.Exec(ctx, `UPDATE deployments SET version=version+1, replicas=greatest($3, least($11, replicas)), revision=$4, allow_downtime=$5, kind=$6, priority=$7, warm_standby=$8, vision=$9, max_inflight=$10, autoscale=$12, updated_at=now() WHERE name=$1 AND version=$2 AND NOT deleting`, name, c.old.Version, least, rev, c.in.AllowDowntime, c.kind, c.priority, c.warm, c.vision, c.inflight, most, c.auto)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return staleVersion("部署", name)
		}
	}
	if v := c.newRev; v != nil {
		_, err := tx.Exec(ctx, `INSERT INTO revisions (deployment, number, spec, input_spec, engine_spec, engine_yaml, image, model_id, created_by) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			name, v.Number, v.Spec, v.Input, v.Engine, v.EngineYAML, v.Image, v.ModelID, v.CreatedBy)
		return err
	}
	return nil
}

// announce 在提交之后写事件和审计。
func (s *Server) announce(ctx context.Context, c *change) {
	obj := depObj(c.in.Name)
	a := auditOf(ctx)
	switch {
	case c.old == nil:
		s.emit(ctx, api.LevelInfo, obj, "Created", fmt.Sprintf("创建了部署，%d 个副本", c.want))
	case c.newRev != nil:
		s.emit(ctx, api.LevelInfo, obj, "Updated", fmt.Sprintf("更新到修订 %d：%s", c.newRev.Number, changeSummary(c.changes)))
	case c.priority != c.old.Priority || c.warm != c.old.Warm || c.inflight != c.old.MaxInflight || autoscaleText(c.auto) != autoscaleText(c.old.Autoscale):
		s.emit(ctx, api.LevelInfo, obj, "Updated", changeSummary(c.changes))
	case c.want != c.old.Want:
		s.emit(ctx, api.LevelInfo, obj, "Scaled", fmt.Sprintf("副本数从 %d 改为 %d", c.old.Want, c.want))
	}
	for _, w := range c.warnings {
		s.emit(ctx, api.LevelWarn, obj, "ImageNotPinned", w)
	}
	if len(c.changes) > 0 && c.old != nil {
		a.detail = changeSummary(c.changes)
	}
	if c.newRev != nil {
		a.revision = c.newRev.Number
	}
}

// checkShared 要求确认：引擎没有限制显存的参数，却要和别人共享一张卡。
func checkShared(c *change, ev *api.EngineVersionSpec) error {
	if c.newRev == nil || c.in.Spec.Resources.MemoryBudget == "" || len(ev.MemoryBudgetArgs) > 0 || c.in.ConfirmShared {
		return nil
	}
	return confirmRequired("引擎版本 %s %s 无法限制显存，和其他副本共享一张卡有风险：它可能占满整张卡，让同卡的副本失败", ev.Engine, ev.Name)
}

func (s *Server) putDeployment(ctx context.Context, in api.DeploymentInput, create bool) (api.Deployment, error) {
	auditOf(ctx).object = depObj(in.Name)
	c, ev, err := s.planChangeWith(ctx, nil, in)
	if err != nil {
		return api.Deployment{}, err
	}
	if err := checkShared(c, &ev.Spec); err != nil {
		return api.Deployment{}, err
	}
	if create && c.old != nil {
		return api.Deployment{}, conflict("部署 %s 已存在；要修改请用更新操作", in.Name)
	}
	if !create && c.old == nil {
		return api.Deployment{}, notFound("部署", in.Name)
	}
	if err := s.pin(ctx, c); err != nil {
		return api.Deployment{}, err
	}
	if err := s.locked(ctx, func(tx pgx.Tx) error { return commit(ctx, tx, c, in.Version) }); err != nil {
		return api.Deployment{}, err
	}
	s.announce(ctx, c)
	s.wake()
	return s.deploymentView(ctx, in.Name)
}

// CreateDeployment 新建部署。
func (s *Server) CreateDeployment(w http.ResponseWriter, r *http.Request) {
	var in api.DeploymentInput
	err := readJSON(w, r, &in)
	var out api.Deployment
	if err == nil {
		out, err = s.putDeployment(r.Context(), in, true)
	}
	reply(w, r, http.StatusCreated, out, err)
}

// UpdateDeployment 修改部署。只改副本数时直接扩缩，不产生新修订。
func (s *Server) UpdateDeployment(w http.ResponseWriter, r *http.Request, name string) {
	var in api.DeploymentInput
	err := readJSON(w, r, &in)
	var out api.Deployment
	if err == nil {
		in.Name = name
		if in.Version == 0 {
			err = invalid("更新时要带上 version")
		} else {
			out, err = s.putDeployment(r.Context(), in, false)
		}
	}
	reply(w, r, http.StatusOK, out, err)
}

// DeleteDeployment 删除部署，副本全部停掉。
func (s *Server) DeleteDeployment(w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	auditOf(ctx).object = depObj(name)
	err := s.locked(ctx, func(tx pgx.Tx) error {
		var svc []string
		if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(name ORDER BY name), '{}') FROM services WHERE spec->'targets' || coalesce(spec->'fallback', '[]') @> jsonb_build_array(jsonb_build_object('deployment', $1::text))`, name).Scan(&svc); err != nil {
			return err
		}
		if len(svc) > 0 {
			return conflict("服务 %s 还在使用这个部署，请先修改或删除服务", strings.Join(svc, "、"))
		}
		tag, err := tx.Exec(ctx, `UPDATE deployments SET deleting=true, version=version+1, updated_at=now() WHERE name=$1`, name)
		if err == nil && tag.RowsAffected() == 0 {
			return notFound("部署", name)
		}
		return err
	})
	if err == nil {
		s.emit(ctx, api.LevelInfo, depObj(name), "Deleted", "删除了部署")
		s.wake()
	}
	noContent(w, r, err)
}

// DeploymentAction 执行停止、启动、扩缩、回滚、重试、确认中断。
func (s *Server) DeploymentAction(w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	auditOf(ctx).object = depObj(name)
	out, err := func() (api.Deployment, error) {
		var in api.DeploymentAction
		if err := readJSON(w, r, &in); err != nil {
			return api.Deployment{}, err
		}
		var reason, msg string
		err := s.locked(ctx, func(tx pgx.Tx) error {
			d, err := store.One[Deployment](ctx, tx, `SELECT * FROM deployments WHERE name=$1 AND NOT deleting`, name)
			if err != nil {
				return orNotFound(err, "部署", name)
			}
			switch in.Action {
			case "stop":
				if d.Stopped {
					return conflict("部署 %s 已经停止了", name)
				}
				reason, msg = "Stopped", "停止了部署"
				_, err = tx.Exec(ctx, `UPDATE deployments SET stopped=true, version=version+1, updated_at=now() WHERE name=$1`, name)
			case "start":
				if !d.Stopped && d.Want > 0 {
					return conflict("部署 %s 没有停止", name)
				}
				reason, msg = "Started", fmt.Sprintf("启动了部署，%d 个副本", max(d.Want, 1))
				_, err = tx.Exec(ctx, `UPDATE deployments SET stopped=false, replicas=greatest(replicas, 1), version=version+1, updated_at=now() WHERE name=$1`, name)
			case "scale":
				if in.Replicas < 0 || in.Replicas > maxReplicas {
					return invalid("副本数应在 0–%d 之间", maxReplicas)
				}
				if d.Autoscale != nil {
					return scaledByPlatform(name)
				}
				reason, msg = "Scaled", fmt.Sprintf("副本数从 %d 改为 %d", d.Want, in.Replicas)
				if d.Stopped {
					msg += "，启动后生效"
				}
				_, err = tx.Exec(ctx, `UPDATE deployments SET replicas=$2, version=version+1, updated_at=now() WHERE name=$1`, name, in.Replicas)
			case "rollback":
				to, err := store.One[Revision](ctx, tx, `SELECT * FROM revisions WHERE deployment=$1 AND number=$2`, name, in.Revision)
				if err != nil {
					return orNotFound(err, "修订", fmt.Sprint(in.Revision))
				}
				if err := checkSecretProject(ctx, tx, d.Project, &to.Input); err != nil { // 部署换过项目时，旧修订的凭据可能留在原来的项目
					return err
				}
				if in.Revision == d.Revision {
					return invalid("部署当前已经是修订 %d", in.Revision)
				}
				auditOf(ctx).revision = in.Revision
				reason, msg = "RolledBack", fmt.Sprintf("从修订 %d 切回修订 %d", d.Revision, in.Revision)
				if _, err := tx.Exec(ctx, `UPDATE deployments SET revision=$2, allow_downtime=$3, version=version+1, updated_at=now() WHERE name=$1`, name, in.Revision, in.AllowDowntime); err != nil {
					return err
				}
			case "retry":
				reason, msg = "Retried", "重新启动失败的副本"
				if _, err = tx.Exec(ctx, `DELETE FROM members m USING replicas r WHERE r.id=m.replica_id AND r.deployment=$1 AND r.state='failed'`, name); err != nil {
					return err
				}
				_, err = tx.Exec(ctx, `UPDATE replicas SET state='waiting', reason='', diagnosis=NULL, generation=generation+1, avoid_devices='{}' WHERE deployment=$1 AND state='failed'`, name)
			case "allowDowntime":
				reason, msg = "DowntimeAllowed", "已确认本次更新可以先停后起，期间服务会中断"
				_, err = tx.Exec(ctx, `UPDATE deployments SET allow_downtime=true, version=version+1, updated_at=now() WHERE name=$1`, name)
			default:
				return invalid("不支持的操作 %q", in.Action)
			}
			return err
		})
		if err != nil {
			return api.Deployment{}, err
		}
		auditOf(ctx).detail = msg
		s.emit(ctx, api.LevelInfo, depObj(name), reason, msg)
		s.wake()
		return s.deploymentView(ctx, name)
	}()
	reply(w, r, http.StatusOK, out, err)
}

// ---------- 查询 ----------

// ListDeployments 列出部署。
func (s *Server) ListDeployments(w http.ResponseWriter, r *http.Request) {
	out, err := func() ([]api.Deployment, error) {
		world := &World{}
		if err := loadDeployments(r.Context(), s.db, world, ""); err != nil {
			return nil, err
		}
		svc, err := s.servicesByDeployment(r.Context())
		if err != nil {
			return nil, err
		}
		out := make([]api.Deployment, 0, len(world.Deployments))
		byDep := world.byDeployment()
		for _, d := range world.Deployments {
			if !sees(r.Context(), d.Project) {
				continue
			}
			out = append(out, s.depView(d, byDep[d.Name], svc[d.Name]))
		}
		return out, nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

// GetDeployment 返回部署详情。
func (s *Server) GetDeployment(w http.ResponseWriter, r *http.Request, name string) {
	out, err := s.deploymentView(r.Context(), name)
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) deploymentView(ctx context.Context, name string) (api.Deployment, error) {
	w := &World{}
	if err := loadDeployments(ctx, s.db, w, name); err != nil {
		return api.Deployment{}, err
	}
	if len(w.Deployments) == 0 {
		return api.Deployment{}, notFound("部署", name)
	}
	svc, err := s.servicesByDeployment(ctx)
	return s.depView(w.Deployments[0], w.Replicas, svc[name]), err
}

func (s *Server) depView(d *Deployment, reps []*Replica, by usedBy) api.Deployment {
	set := scaleSettings{d.Want, d.Warm, d.Autoscale}
	if d.saved != nil {
		set = *d.saved
	}
	out := api.Deployment{Name: d.Name, Project: d.Project, Version: d.Version, Replicas: set.want, Stopped: d.Stopped, Revision: d.Revision, Color: d.Color, Kind: d.Kind, Vision: d.Vision,
		AllowDowntime: d.AllowDowntime, Priority: d.Priority, WarmStandby: set.warm, MaxInflight: d.MaxInflight, Autoscale: set.autoscale, NearLimit: d.NearLimit != "", NearLimitReason: d.NearLimit, Headroom: s.headroomOf(d.Name), ColdStartSeconds: d.ColdStart,
		Services: by.services, FallbackFor: by.fallback, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt}
	if d.Stopped { // 停之前的负载不再算数
		out.NearLimit, out.NearLimitReason, out.Headroom = false, "", nil
	}
	if v := d.Revisions[d.Revision]; v != nil {
		out.Spec = v.Input
	}
	if d.Autoscale != nil {
		out.Autoscaling = s.scaler.status(d.Name)
	}
	n := map[api.ReplicaState]int{}
	from, updated := 0, 0
	for _, r := range reps {
		if !r.active() {
			continue
		}
		if r.Standby && r.State == api.ReplicaRunning {
			out.WarmReady++
		} else {
			n[r.State]++
		}
		if r.Revision != d.Revision {
			from = max(from, r.Revision)
		} else if r.State == api.ReplicaRunning {
			updated++
		}
		if out.Message == "" && r.Reason != "" {
			out.Message = r.title() + "：" + r.Reason
		}
		if r.State == api.ReplicaFailed && r.Diagnosis != nil {
			out.Message = r.title() + "：" + r.Diagnosis.Title
		}
	}
	out.Ready = min(n[api.ReplicaRunning], max(d.Want, n[api.ReplicaRunning]))
	if from > 0 {
		s.blockedMu.RLock()
		out.Rollout = api.Rollout{From: from, To: d.Revision, Updated: min(updated, d.Want), Total: d.Want, Blocked: s.blocked[d.Name]}
		s.blockedMu.RUnlock()
	}
	switch {
	case d.Deleting:
		out.State, out.Message = api.DepStopped, "正在删除"
	case d.Want == 0 && len(reps) == 0:
		out.State = api.DepStopped
	case d.Stopped:
		out.State, out.Message = api.DepStopped, fmt.Sprintf("正在停止：%d 个副本处理完手上的请求就停", len(reps))
	case from > 0:
		out.State = api.DepUpdating
		if out.Rollout.Blocked != "" {
			out.Message = out.Rollout.Blocked
		}
	case out.Ready >= d.Want:
		out.State, out.Message = api.DepRunning, ""
	case out.Ready > 0:
		out.State = api.DepPartial
	case n[api.ReplicaFailed] > 0:
		out.State = api.DepFailed
	case n[api.ReplicaStarting] > 0 || n[api.ReplicaStalled] > 0:
		out.State = api.DepStarting
	case n[api.ReplicaWaiting] > 0:
		out.State = api.DepWaiting
	case n[api.ReplicaLost] > 0:
		out.State = api.DepFailed
	default:
		out.State = api.DepStarting
	}
	return out
}

// ListRevisions 列出修订，新的在前。
func (s *Server) ListRevisions(w http.ResponseWriter, r *http.Request, name string) {
	out, err := func() ([]api.Revision, error) {
		if _, _, err := currentRevision(r.Context(), s.db, name); err != nil {
			return nil, err
		}
		vs, err := store.Many[Revision](r.Context(), s.db, `SELECT * FROM revisions WHERE deployment=$1 ORDER BY number DESC LIMIT 200`, name)
		out := make([]api.Revision, len(vs))
		for i, v := range vs {
			out[i] = api.Revision{Number: v.Number, Spec: v.Spec, Image: v.Image, EngineYaml: v.EngineYAML, CreatedAt: v.CreatedAt, CreatedBy: v.CreatedBy}
		}
		return out, err
	}()
	reply(w, r, http.StatusOK, out, err)
}

// DiffRevisions 对比两个修订。
func (s *Server) DiffRevisions(w http.ResponseWriter, r *http.Request, name string, p api.DiffRevisionsParams) {
	out, err := func() ([]api.FieldChange, error) {
		var v [2]Revision
		for i, n := range []int{p.From, p.To} {
			x, err := store.One[Revision](r.Context(), s.db, `SELECT * FROM revisions WHERE deployment=$1 AND number=$2`, name, n)
			if err != nil {
				return nil, orNotFound(err, "修订", fmt.Sprintf("%s %d", name, n))
			}
			v[i] = x
		}
		type cmp struct {
			Spec   api.DeploymentSpec    `json:"spec"`
			Image  string                `json:"image"`
			Engine api.EngineVersionSpec `json:"engine"`
		}
		return diffFields(cmp{v[0].Spec, v[0].Image, v[0].Engine}, cmp{v[1].Spec, v[1].Image, v[1].Engine}), nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

// ListReplicas 列出副本和成员。
func (s *Server) ListReplicas(w http.ResponseWriter, r *http.Request, name string) {
	out, err := func() ([]api.Replica, error) {
		world := &World{}
		if err := loadDeployments(r.Context(), s.db, world, name); err != nil {
			return nil, err
		}
		if len(world.Deployments) == 0 {
			return nil, notFound("部署", name)
		}
		idx, err := s.deviceIndexes(r.Context())
		if err != nil {
			return nil, err
		}
		inflight, _ := s.gateways.inflight()
		sessions, _ := s.gateways.sessions()
		out := make([]api.Replica, 0, len(world.Replicas))
		for _, x := range world.Replicas {
			out = append(out, s.replicaView(x, idx, inflight, sessions))
		}
		return out, nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) deviceIndexes(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.Query(ctx, `SELECT uuid, idx FROM devices`)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	var u string
	var i int
	_, err = pgx.ForEachRow(rows, []any{&u, &i}, func() error { out[u] = i; return nil })
	return out, err
}

func (s *Server) replicaView(x *Replica, idx map[string]int, inflight, sessions map[string]int) api.Replica {
	out := api.Replica{Id: x.ID, Deployment: x.Deployment, Index: x.Index, Revision: x.Revision, State: x.State, Standby: x.Standby, Reason: x.Reason,
		Inflight: inflight[x.ID], Sessions: sessions[x.ID], CreatedAt: x.CreatedAt, ReadyAt: deref(x.ReadyAt), DrainDeadline: deref(x.DrainDeadline), PlacementReasons: x.PlaceReasons, Members: []api.Member{}}
	out.Diagnosis = deref(x.Diagnosis)
	for _, m := range x.Members {
		v := api.Member{Rank: m.Rank, Node: m.Node, Devices: m.Devices, Phase: api.Phase(m.Phase), Progress: m.Progress, Message: m.Message,
			Attempt: m.Attempt, Port: m.Port, Command: m.Command, ContainerId: m.ContainerID, Metrics: s.metrics.engineStats(x.ID, m.Rank)}
		for _, u := range m.Devices {
			v.DeviceIndexes = append(v.DeviceIndexes, idx[u])
		}
		// 自动重试期间也给出上一次失败的原因。
		if x.Diagnosis == nil && m.Diagnosis != nil && x.State == api.ReplicaStarting {
			out.Diagnosis = *m.Diagnosis
		}
		out.Members = append(out.Members, v)
	}
	return out
}

// RestartReplica 重启一个副本：在原来的卡上重新启动引擎。
func (s *Server) RestartReplica(w http.ResponseWriter, r *http.Request, name, id string) {
	ctx := r.Context()
	auditOf(ctx).object = depObj(name)
	var idx int
	err := s.locked(ctx, func(tx pgx.Tx) error {
		x, err := store.One[Replica](ctx, tx, `SELECT * FROM replicas WHERE deployment=$1 AND id=$2`, name, id)
		if err != nil {
			return orNotFound(err, "副本", id)
		}
		idx = x.Index
		switch x.State {
		case api.ReplicaRunning, api.ReplicaStarting:
			_, err = tx.Exec(ctx, `UPDATE replicas SET generation=generation+1, state='starting', reason='', diagnosis=NULL WHERE id=$1`, id)
		case api.ReplicaFailed:
			if _, err = tx.Exec(ctx, `DELETE FROM members WHERE replica_id=$1`, id); err == nil {
				_, err = tx.Exec(ctx, `UPDATE replicas SET generation=generation+1, state='waiting', reason='', diagnosis=NULL WHERE id=$1`, id)
			}
		default:
			return conflict("副本现在的状态是“%s”，不能重启", x.State)
		}
		return err
	})
	if err == nil {
		s.emit(ctx, api.LevelInfo, depObj(name), "ReplicaRestarted", fmt.Sprintf("重启了副本 %d", idx))
		s.wake()
	}
	noContent(w, r, err)
}

// view 把放置结果换成接口的形状，和占位用的成员。
func (p *Placement) view() (api.PlacementPreview, []*Member) {
	v := api.PlacementPreview{Node: p.Members[0].Node, Reasons: p.Reasons}
	var ms []*Member
	for rank, x := range p.Members {
		m, pm := &Member{Rank: rank, Node: x.Node}, api.PlacementMember{Rank: rank, Node: x.Node}
		for _, d := range x.Devices {
			pm.Devices = append(pm.Devices, d.Index)
			m.Devices = append(m.Devices, d.UUID)
		}
		if rank == 0 {
			v.Devices = pm.Devices
		}
		if len(p.Members) > 1 {
			v.Members = append(v.Members, pm)
		}
		ms = append(ms, m)
	}
	return v, ms
}

// spread 提醒张量并行跨了机器：每一步都要通信，没有 RDMA 会很慢。
func spread(w *World, at []api.PlacementPreview) string {
	msg := "张量并行跨了机器，每一步都要在机器之间通信"
	var slow []string
	for _, p := range at[:min(len(at), 1)] {
		for _, m := range p.Members {
			if n := w.Nodes[m.Node]; n != nil && !slices.ContainsFunc(n.Inventory.Nics, func(c api.Nic) bool { return c.RdmaDevice != "" }) {
				slow = append(slow, n.Name)
			}
		}
	}
	if len(slow) > 0 {
		return msg + "；" + strings.Join(slow, "、") + " 没有 RDMA 网卡，会很慢。可以改成机器内张量并行、机器之间流水线并行"
	}
	return msg + "，要用 RDMA 网络"
}

// fill 假设依次放 want 个副本，返回放下了几个。each 看每一次的结果，返回假就停。会改 w.Replicas。
func fill(w *World, req Request, name string, want int, each func(i int, p *Placement, wait string) bool) int {
	for i := range want {
		p, wait := Place(w, req)
		if each != nil && !each(i, p, wait) || p == nil {
			return i
		}
		_, ms := p.view()
		w.Replicas = append(w.Replicas, &Replica{ID: fmt.Sprint("preview-", i), Deployment: name, Index: i + 1, State: api.ReplicaRunning, Members: ms, budgetKnown: true, budget: req.Budget})
	}
	return want
}

// PreviewDeployment 给出预计放置、等价命令和提示。
func (s *Server) PreviewDeployment(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.DeploymentPreview, error) {
		out := api.DeploymentPreview{Placements: []api.PlacementPreview{}, Hints: []api.Hint{}}
		var in api.DeploymentInput
		if err := readJSON(w, r, &in); err != nil {
			return out, err
		}
		ctx := r.Context()
		if in.Name == "" {
			in.Name = "preview"
		}
		c, ev, err := s.planChangeWith(ctx, nil, in)
		if err != nil {
			return out, err
		}
		l, err := catalog.ResolveLayout(in.Spec.Resources)
		if err != nil {
			return out, invalid("%v", err)
		}
		out.DevicesPerReplica = l.Devices()
		out.RollsOut = c.old != nil && c.newRev != nil
		world, err := s.loadWorld(ctx, s.db)
		if err != nil {
			return out, err
		}
		// 预计的是更新完成后的样子，所以先去掉这个部署现有的副本。
		world.Replicas = slices.DeleteFunc(world.Replicas, func(x *Replica) bool { return x.Deployment == in.Name })
		rev := c.newRev
		if rev == nil {
			rev = c.oldRev
		}
		env, _ := s.effective(nil, &in.Spec)
		out.Model = s.identify(ctx, in.Spec.Model, env, "")
		s.recommend(ctx, &out.Model, in.Spec.Model)
		out.Model.SuggestedDevices = suggestDevices(&out.Model, world)
		if rev.ModelID == "" && out.Model.Revision != "" {
			ref := in.Spec.Model
			ref.Revision = out.Model.Revision
			rev.ModelID = wire.ModelID(ref)
		}
		rev.Project = world.Projects[c.in.Project]
		req, err := NewRequest(rev)
		if err != nil {
			return out, invalid("%v", err)
		}
		node := &Node{Name: "节点", DataAddress: "<节点地址>"}
		fill(world, req, in.Name, min(c.want, 64), func(i int, p *Placement, wait string) bool {
			if p == nil {
				out.Waiting = fmt.Sprintf("第 %d 个副本会等待资源：%s", i+1, wait)
				return false
			}
			v, _ := p.view()
			if i == 0 {
				lead := p.Members[0]
				node = world.Nodes[lead.Node]
				rev = &Revision{Deployment: rev.Deployment, Spec: rev.Spec, Engine: rev.Engine, Image: rev.Image, ModelID: rev.ModelID}
				out.Command, out.Dockerfile, err = s.previewCommand(rev, node, lead.Devices, len(p.Members))
			}
			out.Placements = append(out.Placements, v)
			return err == nil
		})
		if err != nil {
			return out, invalid("%v", err)
		}
		if out.Command == "" {
			if out.Command, out.Dockerfile, err = s.previewCommand(rev, node, nil, 1); err != nil {
				return out, invalid("%v", err)
			}
		}
		if len(out.Placements) > 0 && len(out.Placements[0].Members) > 1 {
			out.Hints = append(out.Hints, api.Hint{Level: api.LevelInfo, Message: fmt.Sprintf("副本由 %d 个成员组成，分布在不同节点。这里显示 0 号成员的命令，其余成员只有编号和角色参数不同", len(out.Placements[0].Members))})
		}
		if l.Nodes > 1 && l.Devices()/l.Nodes < l.TP {
			out.Hints = append(out.Hints, api.Hint{Level: api.LevelWarn, Message: spread(world, out.Placements)})
		}
		if req.Budget > 0 {
			out.Hints = append(out.Hints, api.Hint{Level: api.LevelInfo, Message: "共享一张卡没有硬隔离：同卡的副本超出显存预算时会互相影响。平台会告警，但不会强制停止"})
			if len(ev.Spec.MemoryBudgetArgs) == 0 {
				out.Hints = append(out.Hints, api.Hint{Level: api.LevelWarn, Message: "该引擎无法限制显存，共享有风险；提交时需要确认"})
			}
		}
		out.Hints = append(out.Hints, modelHints(out.Model, &ev.Spec, l, world)...)
		base := append(append([]string{}, ev.Spec.Args...), catalog.LayoutArgList(&ev.Spec)...)
		for _, f := range catalog.OverriddenFlags(base, in.Spec.Args, ev.Spec.Aliases) {
			out.Hints = append(out.Hints, api.Hint{Level: api.LevelWarn, Message: fmt.Sprintf("额外参数 %s 会覆盖平台生成的值", f)})
		}
		if in.Spec.TrustRemoteCode {
			out.Hints = append(out.Hints, api.Hint{Level: api.LevelWarn, Message: "已打开远程代码：容器会执行模型仓库里的代码，请确认来源可信"})
		}
		if out.RollsOut {
			msg := "保存后会滚动更新，所有副本都会重新加载模型"
			if c.old.ColdStart > 0 {
				msg += fmt.Sprintf("；上一次冷启动用了 %.0f 秒", c.old.ColdStart)
			}
			out.Hints = append(out.Hints, api.Hint{Level: api.LevelInfo, Message: msg})
		}
		return out, nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

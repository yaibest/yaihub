// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"
	"go.yaml.in/yaml/v4"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/yamlx"
)

// deploymentDoc 是 YAML 里除规格以外的顶层字段。
type deploymentDoc struct {
	Name     string `json:"name"`
	Project  string `json:"project"`
	Replicas *int   `json:"replicas"`
	Priority *int   `json:"priority"`
	Warm     *int   `json:"warmStandby"`
	Inflight *int   `json:"maxInflight"`
	// Autoscale 和 replicas 写一个。写了 replicas 就是固定个数，会关掉原来的自动扩缩。
	Autoscale *api.Autoscale `json:"autoscale"`
	// ConfirmShared 对应界面上的“确认共享有风险”。
	ConfirmShared bool `json:"confirmShared"`
}

// applyStep 是一份文档对应的动作。
type applyStep struct {
	item    api.ApplyItem
	change  *change
	svc     *api.ServiceInput
	engine  *api.EngineVersionSpec
	preset  *api.PresetInput
	outside *api.ExternalProviderInput
	text    string
}

// Apply 提交声明式 YAML：先算差异，dryRun 时到此为止；否则在一个事务里全部生效。
func (s *Server) Apply(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.ApplyResult, error) {
		out := api.ApplyResult{Items: []api.ApplyItem{}}
		var in api.ApplyInput
		if err := readJSON(w, r, &in); err != nil {
			return out, err
		}
		ctx := r.Context()
		auditOf(ctx).object = "apply"
		docs, err := yamlx.Split([]byte(in.Yaml))
		if err != nil {
			return out, invalid("%v", err)
		}
		if len(docs) == 0 {
			return out, invalid("YAML 里没有内容")
		}
		steps, err := s.planApply(ctx, docs, in)
		if err != nil {
			return out, err
		}
		names := ""
		for _, st := range steps {
			out.Items = append(out.Items, st.item)
			if st.item.Action != "unchanged" {
				names += st.item.Kind + "/" + st.item.Name + " "
			}
		}
		auditOf(ctx).detail = names
		if in.DryRun {
			auditOf(ctx).detail = "只查看差异"
			return out, nil
		}
		for _, st := range steps { // 联网固定版本放在事务外
			if st.change != nil {
				if err := s.pin(ctx, st.change); err != nil {
					return out, err
				}
			}
		}
		err = s.locked(ctx, func(tx pgx.Tx) error {
			for i := range steps {
				st := &steps[i]
				if st.item.Action == "unchanged" {
					continue
				}
				switch {
				case st.engine != nil:
					if err := s.saveEngineVersion(ctx, tx, st.engine, st.text, st.item.Action == "create", 0); err != nil {
						return err
					}
				case st.change != nil:
					if err := commit(ctx, tx, st.change, 0); err != nil {
						return err
					}
				case st.svc != nil:
					if _, err := s.saveService(ctx, tx, *st.svc, st.item.Action == "create"); err != nil {
						return err
					}
				case st.outside != nil:
					var err error
					if st.text, err = s.saveExternal(ctx, tx, st.outside, st.item.Action == "create"); err != nil {
						return err
					}
				case st.preset != nil:
					if _, err := s.savePreset(ctx, tx, *st.preset, st.item.Action == "create"); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil {
			return out, err
		}
		auditOf(ctx).detail = names
		for i := range steps {
			st := &steps[i]
			if st.item.Action == "unchanged" {
				continue
			}
			switch {
			case st.change != nil:
				s.announce(ctx, st.change)
				out.Items[i].Warnings = append(out.Items[i].Warnings, st.change.warnings...)
			case st.svc != nil:
				s.emitService(ctx, st.svc.Name, st.svc.Spec, st.item.Action == "create")
			case st.outside != nil:
				s.emitExternal(ctx, st.outside.Name, st.text, st.item.Action == "create")
			case st.preset != nil:
				s.emitPreset(ctx, st.preset.Name, st.item.Action == "create")
			case st.engine != nil:
				s.emit(ctx, api.LevelInfo, "engine/"+st.engine.Engine+"/"+st.engine.Name, "EngineVersionSaved", "通过 YAML 保存了引擎版本")
			}
		}
		out.Applied = true
		s.wake()
		return out, nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

func (s *Server) planApply(ctx context.Context, docs []*yaml.Node, in api.ApplyInput) ([]applyStep, error) {
	var steps []applyStep
	engines := map[string]*engineVersion{}
	var deps []string
	projects := map[string]string{} // 这次提交的部署在哪个项目
	externals := map[string]*externalProvider{}
	seen := map[string]bool{}
	for _, n := range docs {
		kind := ""
		if k := yamlx.Find(n, "kind"); k != nil {
			kind = k.Value
		}
		var st applyStep
		switch kind {
		case "EngineVersion":
			b, err := yaml.Marshal(n)
			if err != nil {
				return nil, invalid("%v", err)
			}
			ev, err := catalog.ParseEngineVersion(b)
			if err != nil {
				return nil, invalid("%v", err)
			}
			st.engine, st.text = ev, string(b)
			st.item = api.ApplyItem{Kind: kind, Name: ev.Engine + "/" + ev.Name, Action: "create"}
			old, err := getEngineVersion(ctx, s.db, ev.Engine, ev.Name)
			if err == nil {
				st.item.Action = "update"
				if st.item.Changes = diffFields(old.Spec, *ev); len(st.item.Changes) == 0 {
					st.item.Action = "unchanged"
				}
			} else if !isNotFound(err) {
				return nil, err
			}
			engines[ev.Engine+" "+ev.Name] = &engineVersion{Engine: ev.Engine, Name: ev.Name, Spec: *ev, YAML: st.text}
		case "Deployment":
			var d deploymentDoc
			var sp api.DeploymentSpec
			if err := decodeDeployment(n, &d, &sp); err != nil {
				return nil, invalid("%v", err)
			}
			if d.Replicas != nil && d.Autoscale == nil {
				d.Autoscale = &api.Autoscale{}
			}
			c, ev, err := s.planChangeWith(ctx, engines, api.DeploymentInput{Name: d.Name, Project: d.Project, Replicas: d.Replicas, Autoscale: d.Autoscale, Spec: sp, AllowDowntime: in.AllowDowntime, Priority: d.Priority, WarmStandby: d.Warm, MaxInflight: d.Inflight, ConfirmShared: d.ConfirmShared})
			if err != nil {
				return nil, invalid("部署 %s：%v", d.Name, err)
			}
			if err := checkShared(c, &ev.Spec); err != nil {
				if !in.DryRun {
					return nil, err
				}
				st.item.Warnings = append(st.item.Warnings, err.Error()+"。确认后请在 YAML 里写 confirmShared: true")
			}
			st.change = c
			st.item.Kind, st.item.Name, st.item.Action, st.item.Changes = kind, d.Name, "create", c.changes
			if c.old != nil {
				st.item.Action, st.item.RollsOut = "update", c.newRev != nil && c.want > 0
				if len(c.changes) == 0 {
					st.item.Action = "unchanged"
				}
				if st.item.RollsOut && c.want == 1 && !in.AllowDowntime {
					st.item.Warnings = append(st.item.Warnings, "只有 1 个副本：资源够时先启动新副本再停旧的；不够时会停下来等你确认，不会自动中断服务")
				}
			}
			deps = append(deps, d.Name)
			projects[d.Name] = c.in.Project
		case "Service":
			v := api.ServiceInput{}
			var sp api.ServiceSpec
			if err := yamlx.DecodeNode(n, &sp, "kind", "name", "project"); err != nil {
				return nil, invalid("%v", err)
			}
			if x := yamlx.Find(n, "name"); x != nil {
				v.Name = x.Value
			}
			if x := yamlx.Find(n, "project"); x != nil {
				v.Project = x.Value
			}
			v.Spec = sp
			old, err := store.One[service](ctx, s.db, `SELECT * FROM services WHERE name=$1`, v.Name)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			if v.Project, err = resolveProject(ctx, s.db, v.Project, old.Project); err != nil {
				return nil, err
			}
			if err := checkTargetsProject(ctx, s.db, v.Project, &sp, &old.Spec, projects, externals); err != nil {
				return nil, err
			}
			if err := checkService(ctx, s.db, v.Name, &sp, deps...); err != nil {
				return nil, err
			}
			st.svc = &v
			st.item = api.ApplyItem{Kind: kind, Name: v.Name, Action: "create"}
			if old.Name != "" {
				st.item.Action = "update"
				if st.item.Changes = diffFields(old.Spec, sp); len(st.item.Changes) == 0 {
					st.item.Action = "unchanged"
				}
			}
		case "Preset":
			v := api.PresetInput{}
			if err := yamlx.DecodeNode(n, &v.Spec, "kind", "name", "project"); err != nil {
				return nil, invalid("%v", err)
			}
			if x := yamlx.Find(n, "name"); x != nil {
				v.Name = x.Value
			}
			if x := yamlx.Find(n, "project"); x != nil {
				v.Project = x.Value
			}
			if err := s.checkPreset(&v); err != nil {
				return nil, err
			}
			old, err := store.One[preset](ctx, s.db, `SELECT * FROM presets WHERE name=$1`, v.Name)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			if v.Project, err = resolveProject(ctx, s.db, v.Project, old.Project); err != nil {
				return nil, err
			}
			st.preset = &v
			st.item = api.ApplyItem{Kind: kind, Name: v.Name, Action: "create"}
			if old.Name != "" {
				st.item.Action = "update"
				if st.item.Changes = diffFields(old.Spec, v.Spec); len(st.item.Changes) == 0 {
					st.item.Action = "unchanged"
				}
			}
		case "ExternalProvider":
			if u := auditOf(ctx).user; u != nil && u.Role != api.RoleAdmin {
				return nil, forbidden("只有管理员能改外部来源")
			}
			v := api.ExternalProviderInput{}
			if err := yamlx.DecodeNode(n, &v.Spec, "kind", "name"); err != nil {
				return nil, invalid("%v", err)
			}
			if x := yamlx.Find(n, "name"); x != nil {
				v.Name = x.Value
			}
			if err := checkExternal(ctx, s.db, v.Name, &v.Spec); err != nil {
				return nil, err
			}
			old, err := store.One[externalProvider](ctx, s.db, `SELECT * FROM external_providers WHERE name=$1`, v.Name)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			st.outside, externals[v.Name] = &v, &externalProvider{Name: v.Name, Spec: v.Spec}
			st.item = api.ApplyItem{Kind: kind, Name: v.Name, Action: "create"}
			if old.Name != "" {
				st.item.Action = "update"
				if st.item.Changes = diffFields(old.Spec, v.Spec); len(st.item.Changes) == 0 {
					st.item.Action = "unchanged"
				}
			}
		default:
			return nil, invalid("%v", yamlx.Errorf(n, "kind", "应为 Deployment、Service、Preset、EngineVersion 或 ExternalProvider"))
		}
		id := st.item.Kind + "/" + st.item.Name
		if seen[id] {
			return nil, invalid("%s 在 YAML 里出现了两次", id)
		}
		seen[id] = true
		steps = append(steps, st)
	}
	return steps, nil
}

func isNotFound(err error) bool {
	var e *apiError
	return errors.As(err, &e) && e.code == "not_found"
}

// docFields 是部署的 YAML 里不属于规格的顶层字段。
var docFields = []string{"name", "project", "replicas", "priority", "warmStandby", "maxInflight", "autoscale", "confirmShared"}

func decodeDeployment(n *yaml.Node, d *deploymentDoc, sp *api.DeploymentSpec) error {
	if err := yamlx.DecodeNode(n, sp, append([]string{"kind"}, docFields...)...); err != nil {
		return err
	}
	keep := []string{"kind"}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i].Value; !slices.Contains(docFields, k) {
			keep = append(keep, k)
		}
	}
	return yamlx.DecodeNode(n, d, keep...)
}

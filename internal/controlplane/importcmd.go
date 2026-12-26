// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"net/http"
	"strings"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/store"
)

// ImportCommand 把启动命令解析成部署配置。只解析，不执行命令，也不创建部署。
func (s *Server) ImportCommand(w http.ResponseWriter, r *http.Request) {
	out, err := func() (api.ImportedCommand, error) {
		var in api.CommandInput
		if err := readJSON(w, r, &in); err != nil {
			return api.ImportedCommand{}, err
		}
		if len(in.Command) > 64<<10 {
			return api.ImportedCommand{}, invalid("命令太长，最多 64 KB")
		}
		ctx := r.Context()
		all, err := store.Many[engineVersion](ctx, s.db, `SELECT * FROM engine_versions ORDER BY engine, created_at DESC, name DESC`)
		if err != nil {
			return api.ImportedCommand{}, err
		}
		evs := make([]*api.EngineVersionSpec, len(all))
		for i := range all {
			evs[i] = &all[i].Spec
		}
		m, err := catalog.ImportCommand(in.Command, evs)
		if err != nil {
			return api.ImportedCommand{}, invalid("%v", err)
		}
		project, err := resolveProject(ctx, s.db, in.Project, "")
		if err != nil {
			return api.ImportedCommand{}, err
		}
		world, err := s.loadWorld(ctx, s.db)
		if err != nil {
			return api.ImportedCommand{}, err
		}
		m.Layout.Tp = cmp.Or(m.Layout.Tp, 1)
		name, replicas := "", 1
		if objectRe.MatchString(m.Served) { // 原来的模型名调用方正在用，部署和服务都沿用
			name = m.Served
		}
		return api.ImportedCommand{
			Input: api.DeploymentInput{Name: world.freeName(name, strings.TrimRight(m.Model.Id, "/")), Project: project, Replicas: &replicas, Spec: api.DeploymentSpec{
				Model: m.Model, Engine: m.Engine.Engine, EngineVersion: m.Engine.Name, Image: m.Image,
				Resources: api.Resources{Layout: m.Layout}, Args: m.Args, Env: m.Env, TrustRemoteCode: m.Remote,
			}},
			Service: m.Served, Notes: nonNil(m.Notes),
		}, nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

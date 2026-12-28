// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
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
		ctx := r.Context()
		m, err := s.parseCommand(ctx, in.Command)
		if err != nil {
			return api.ImportedCommand{}, err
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

func (s *Server) parseCommand(ctx context.Context, text string) (*catalog.Imported, error) {
	if len(text) > 64<<10 {
		return nil, invalid("命令太长，最多 64 KB")
	}
	evs, err := s.engineSpecs(ctx)
	if err != nil {
		return nil, err
	}
	m, err := catalog.ImportCommand(text, evs)
	if err != nil {
		return nil, invalid("%v", err)
	}
	return m, nil
}

// engineSpecs 是登记的全部引擎版本，同一个引擎新的在前。
func (s *Server) engineSpecs(ctx context.Context) ([]*api.EngineVersionSpec, error) {
	all, err := store.Many[engineVersion](ctx, s.db, `SELECT * FROM engine_versions ORDER BY engine, created_at DESC, name DESC`)
	if err != nil {
		return nil, err
	}
	out := make([]*api.EngineVersionSpec, len(all))
	for i := range all {
		out[i] = &all[i].Spec
	}
	return out, nil
}

func remoteSource(s api.ModelSource) bool {
	return s == api.SourceHuggingFace || s == api.SourceModelScope
}

// readCommand 读推荐时粘贴的内容。是官方配方的网页地址时，只取里面的模型名；是命令时，引擎和模型都按命令来。
func (s *Server) readCommand(ctx context.Context, in *api.RecommendInput) (*catalog.Imported, error) {
	if strings.TrimSpace(in.Command) == "" {
		return nil, nil
	}
	if repo := s.recipeLink(in.Command); repo != "" {
		in.Model.Id, in.Model.Source = repo, cmp.Or(in.Model.Source, api.SourceHuggingFace)
		return nil, nil
	}
	m, err := s.parseCommand(ctx, in.Command)
	if err != nil {
		return nil, err
	}
	secret := in.Model.TokenSecret
	if from := in.Model.Source; remoteSource(from) && remoteSource(m.Model.Source) {
		m.Model.Source = from // 用户选了从哪里下载，就不按命令里的
	}
	in.Model, in.Engine = m.Model, m.Engine.Engine
	in.Model.TokenSecret = secret
	if in.Name == "" && objectRe.MatchString(m.Served) { // 原来的模型名调用方正在用，部署和服务都沿用
		in.Name = m.Served
	}
	if m.Imaged {
		in.EngineVersion = m.Engine.Name // 命令里写了用哪个镜像
	}
	return m, nil
}

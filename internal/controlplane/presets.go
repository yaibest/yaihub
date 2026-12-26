// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
)

type preset struct {
	Name      string         `db:"name"`
	Project   string         `db:"project"`
	Version   int64          `db:"version"`
	Spec      api.PresetSpec `db:"spec"`
	CreatedBy string         `db:"created_by"`
	CreatedAt time.Time      `db:"created_at"`
	UpdatedAt time.Time      `db:"updated_at"`
}

func (p *preset) view() api.Preset {
	return api.Preset{
		Name: p.Name, Project: p.Project, Version: p.Version, CreatedBy: p.CreatedBy, UpdatedAt: p.UpdatedAt,
		Title: cmp.Or(p.Spec.Title, p.Name), Description: p.Spec.Description, Values: p.Spec.Values, Concurrency: cmp.Or(p.Spec.Concurrency, defaultPresetConcurrency),
	}
}

// defaultPresetConcurrency 是没写并发目标时用的值，和内置的“通用对话”一样。
const defaultPresetConcurrency = 4

var paramKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

func (s *Server) builtinPreset(name string) *api.Preset {
	if i := slices.IndexFunc(s.presets, func(p api.Preset) bool { return p.Name == name }); i >= 0 {
		return &s.presets[i]
	}
	return nil
}

// presetIn 找一个能在这个项目里用的预设。
func (s *Server) presetIn(ctx context.Context, name, project string) (api.Preset, error) {
	if p := s.builtinPreset(name); p != nil {
		return *p, nil
	}
	p, err := store.One[preset](ctx, s.db, `SELECT * FROM presets WHERE name=$1 AND project=$2`, name, project)
	if err != nil {
		return api.Preset{}, orNotFound(err, "预设", name)
	}
	return p.view(), nil
}

func (s *Server) checkPreset(in *api.PresetInput) error {
	if !objectRe.MatchString(in.Name) {
		return invalid("预设%s", objectRule)
	}
	if p := s.builtinPreset(in.Name); p != nil {
		return conflict("%s 是内置预设“%s”，不能修改。请换一个名字", in.Name, p.Title)
	}
	sp := &in.Spec
	switch {
	case utf8.RuneCountInString(sp.Title) > 40 || utf8.RuneCountInString(sp.Description) > 200:
		return invalid("预设的标题最多 40 个字，说明最多 200 个字")
	case sp.Concurrency < 0 || sp.Concurrency > 10000:
		return invalid("预设的 concurrency 应在 0–10000 之间，0 表示用默认值")
	case len(sp.Values) == 0:
		return invalid("预设里还没有配置：values 至少要写一项")
	case len(sp.Values) > 50:
		return invalid("预设最多写 50 项配置")
	}
	for k, v := range sp.Values {
		switch {
		case !paramKeyRe.MatchString(k):
			return invalid("values 里的 %q 应为参数表单的 key，例如 context_length，不是引擎的参数名", k)
		case v == "" || len(v) > 200 || strings.ContainsAny(v, "\r\n"):
			return invalid("values 里 %s 的值不能为空、换行或超过 200 个字符", k)
		}
	}
	return nil
}

// savePreset 新建或修改预设。改预设不影响已有的部署。
func (s *Server) savePreset(ctx context.Context, tx pgx.Tx, in api.PresetInput, create bool) (bool, error) {
	if err := s.checkPreset(&in); err != nil {
		return false, err
	}
	old, err := store.One[preset](ctx, tx, `SELECT * FROM presets WHERE name=$1 FOR UPDATE`, in.Name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	exists := err == nil
	project, err := resolveProject(ctx, tx, in.Project, old.Project)
	switch {
	case err != nil:
		return false, err
	case !exists && !create:
		return false, notFound("预设", in.Name)
	case exists && create:
		return false, conflict("预设 %s 已存在", in.Name)
	case exists && in.Version > 0 && in.Version != old.Version:
		return false, staleVersion("预设", in.Name)
	}
	if exists {
		ch := diffFields(old.Spec, in.Spec)
		if len(ch) == 0 {
			return false, nil
		}
		auditOf(ctx).detail = changeSummary(ch)
	}
	_, err = tx.Exec(ctx, `INSERT INTO presets (name, project, spec, created_by) VALUES ($1,$2,$3,$4) ON CONFLICT (name) DO UPDATE SET spec=excluded.spec, version=presets.version+1, updated_at=now()`, in.Name, project, in.Spec, actor(ctx))
	return true, err
}

func (s *Server) emitPreset(ctx context.Context, name string, create bool) {
	verb := "修改了预设，不影响已有的部署"
	if create {
		verb = "新建了预设"
	}
	s.emit(ctx, api.LevelInfo, "preset/"+name, "PresetSaved", verb)
}

func (s *Server) putPreset(ctx context.Context, in api.PresetInput, create bool) (api.Preset, error) {
	auditOf(ctx).object = "preset/" + in.Name
	var changed bool
	if err := s.locked(ctx, func(tx pgx.Tx) (err error) {
		changed, err = s.savePreset(ctx, tx, in, create)
		return err
	}); err != nil {
		return api.Preset{}, err
	}
	if changed {
		s.emitPreset(ctx, in.Name, create)
	}
	p, err := store.One[preset](ctx, s.db, `SELECT * FROM presets WHERE name=$1`, in.Name)
	return p.view(), orNotFound(err, "预设", in.Name)
}

// ListPresets 列出内置的预设，和自己所在项目里的预设。
func (s *Server) ListPresets(w http.ResponseWriter, r *http.Request) {
	ps, err := store.Many[preset](r.Context(), s.db, `SELECT * FROM presets WHERE $1::text[] IS NULL OR project=ANY($1) ORDER BY name`, scopeOf(r.Context()))
	out := slices.Clone(s.presets)
	for i := range ps {
		out = append(out, ps[i].view())
	}
	reply(w, r, http.StatusOK, out, err)
}

// CreatePreset 新建预设。
func (s *Server) CreatePreset(w http.ResponseWriter, r *http.Request) {
	var in api.PresetInput
	err := readJSON(w, r, &in)
	var out api.Preset
	if err == nil {
		out, err = s.putPreset(r.Context(), in, true)
	}
	reply(w, r, http.StatusCreated, out, err)
}

// UpdatePreset 修改预设。
func (s *Server) UpdatePreset(w http.ResponseWriter, r *http.Request, name string) {
	var in api.PresetInput
	err := readJSON(w, r, &in)
	var out api.Preset
	if err == nil {
		in.Name = name
		if in.Version == 0 {
			err = invalid("更新时要带上 version")
		} else {
			out, err = s.putPreset(r.Context(), in, false)
		}
	}
	reply(w, r, http.StatusOK, out, err)
}

// DeletePreset 删除预设，不影响用它填过的部署。
func (s *Server) DeletePreset(w http.ResponseWriter, r *http.Request, name string) {
	auditOf(r.Context()).object = "preset/" + name
	err := func() error {
		if s.builtinPreset(name) != nil {
			return invalid("%s 是内置预设，不能删除", name)
		}
		tag, err := s.db.Exec(r.Context(), `DELETE FROM presets WHERE name=$1`, name)
		if err == nil && tag.RowsAffected() == 0 {
			err = notFound("预设", name)
		}
		return err
	}()
	if err == nil {
		s.emit(r.Context(), api.LevelInfo, "preset/"+name, "PresetDeleted", "删除了预设，不影响已有的部署")
	}
	noContent(w, r, err)
}

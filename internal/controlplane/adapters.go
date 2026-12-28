// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

// 名字会出现在引擎参数和容器目录里，只允许最安全的写法。
var adapterNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// checkAdapters 校验部署里的 LoRA 适配器。
func checkAdapters(ctx context.Context, q store.Querier, sp *api.DeploymentSpec, ev *api.EngineVersionSpec) error {
	if len(sp.Adapters) == 0 {
		return nil
	}
	if ev.Adapters == nil {
		return invalid("引擎版本 %s %s 不支持 LoRA 适配器（没有声明 adapters）", ev.Engine, ev.Name)
	}
	seen := map[string]bool{}
	for _, a := range sp.Adapters {
		if !adapterNameRe.MatchString(a.Name) {
			return invalid("适配器名只能用字母、数字、- 和 _，以字母或数字开头，最长 64 个字符：%q", a.Name)
		}
		if seen[a.Name] {
			return invalid("适配器 %s 重复出现", a.Name)
		}
		seen[a.Name] = true
		// 模型引用的规则和主模型一样。
		if err := checkSpec(ctx, q, &api.DeploymentSpec{Model: a.Model}, &api.EngineVersionSpec{}); err != nil {
			return invalid("适配器 %s：%s", a.Name, err)
		}
	}
	return nil
}

// pinAdapters 固定适配器的版本。没改过的沿用原来的，避免只改一个参数却换了权重。
func (s *Server) pinAdapters(ctx context.Context, c *change, env api.EnvSettings) error {
	pinned := make([]api.Adapter, len(c.in.Spec.Adapters))
	for i, a := range c.in.Spec.Adapters {
		pinned[i] = a
		if c.oldRev != nil {
			same := func(o api.Adapter) bool { return bytes.Equal(store.JSON(o), store.JSON(a)) }
			if j := slices.IndexFunc(c.oldRev.Input.Adapters, same); j >= 0 && j < len(c.oldRev.Spec.Adapters) {
				pinned[i] = c.oldRev.Spec.Adapters[j]
				continue
			}
		}
		ref, _, err := s.pinModel(ctx, a.Model, env)
		if err != nil {
			return err
		}
		pinned[i].Model = ref
	}
	if len(pinned) > 0 {
		c.newRev.Spec.Adapters = pinned
	}
	return nil
}

// commitAdapters 登记适配器的模型，并拒绝去掉还有服务在用的适配器。
func commitAdapters(ctx context.Context, tx pgx.Tx, c *change) error {
	if c.newRev == nil {
		return nil
	}
	names := []string{}
	for _, a := range c.newRev.Spec.Adapters {
		names = append(names, a.Name)
		if id := wire.ModelID(a.Model); id != "" {
			if _, err := tx.Exec(ctx, `INSERT INTO models (id, source, name, revision, ref) VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, id, a.Model.Source, a.Model.Id, a.Model.Revision, a.Model); err != nil {
				return err
			}
		}
		if _, err := catalog.AdapterModel(&c.newRev.Engine, c.in.Name, a.Name); err != nil {
			return invalid("%s", err)
		}
	}
	var used []string
	if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(DISTINCT s.name || ' 用着 ' || (t->>'adapter')), '{}') FROM services s, jsonb_array_elements(s.spec->'targets' || coalesce(s.spec->'fallback', '[]')) t
		WHERE t->>'deployment'=$1 AND coalesce(t->>'adapter','')<>'' AND NOT (t->>'adapter')=ANY($2)`, c.in.Name, names).Scan(&used); err != nil {
		return err
	}
	if len(used) > 0 {
		return conflict("还有服务在用要去掉的适配器：%s。请先修改服务", strings.Join(used, "、"))
	}
	return nil
}

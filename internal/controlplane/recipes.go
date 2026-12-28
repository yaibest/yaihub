// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"net/http"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/recipes"
)

// ListRecipes 列出目录里的模型配方。
func (s *Server) ListRecipes(w http.ResponseWriter, _ *http.Request) {
	all := s.catalog.Load().recipes
	out := make([]api.Recipe, 0, len(all))
	for _, r := range all {
		out = append(out, r.Recipe)
	}
	writeJSON(w, http.StatusOK, out)
}

// builtinRecipe 找内置的配方；现有的只和对话、图片模型有关。
func (s *Server) builtinRecipe(h *api.ModelHints, ref api.ModelRef) *api.Recipe {
	if h.Type != "" && h.Type != "chat" && h.Type != "image" {
		return nil
	}
	return catalog.MatchRecipe(s.catalog.Load().recipes, ref.Id, h.Architecture)
}

// recommend 给识别结果配上配方，只用来预填。这时还不知道用哪种卡，所以只带和模型有关的参数。
func (s *Server) recommend(ctx context.Context, h *api.ModelHints, ref api.ModelRef) {
	builtin := s.builtinRecipe(h, ref)
	if builtin != nil {
		h.Recipe = *builtin
		if builtin.Override {
			return
		}
	}
	matched, profiles, err := s.officialRecipe(ctx, ref.Id)
	if err != nil || len(matched) == 0 {
		return
	}
	r := matched[0]
	ev, err := s.latestEngine(ctx, officialEngine)
	if err != nil || ev == nil {
		return
	}
	l := newLaunchPlan(&ev.Spec, ref.Id)
	l.useOfficial(r, profiles, s.recipesURL(), nil)
	f := l.fit(recipes.Hardware{}, false)
	out := api.Recipe{Name: r.ID, Title: modelTitle(r), Source: "vLLM 官方配方", Engines: []api.RecipeArgs{{Engine: officialEngine, Args: f.args}}}
	if builtin != nil { // 换成别的引擎时，仍用内置的
		for _, e := range builtin.Engines {
			if e.Engine != officialEngine {
				out.Engines = append(out.Engines, e)
			}
		}
	}
	h.Recipe = out
}

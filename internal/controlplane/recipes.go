// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"net/http"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
)

// ListRecipes 列出内置的模型配方。
func (s *Server) ListRecipes(w http.ResponseWriter, _ *http.Request) {
	out := make([]api.Recipe, 0, len(s.recipes))
	for _, r := range s.recipes {
		out = append(out, r.Recipe)
	}
	writeJSON(w, http.StatusOK, out)
}

// recommend 给识别结果配上配方。只用来预填；现有的配方只和对话、图片模型有关。
func (s *Server) recommend(h *api.ModelHints, ref api.ModelRef) {
	if h.Type != "" && h.Type != "chat" && h.Type != "image" {
		return
	}
	if r := catalog.MatchRecipe(s.recipes, ref.Id, h.Architecture); r != nil {
		h.Recipe = *r
	}
}

// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/simnode"
)

// 配方只作为建议返回：预览和部署用的仍是用户自己写的参数，和配方不同也不拦。
func TestRecipeSuggested(t *testing.T) { // 2-F2
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	c.node(simnode.Config{Name: "gpu-01", Devices: 1})
	eventually(t, 5*time.Second, "节点上线", func() bool {
		var ns []api.Node
		a.ok("GET", "/nodes", nil, &ns)
		return len(ns) == 1 && ns[0].State == api.NodeOnline && len(ns[0].Devices) == 1
	})
	var all []api.Recipe
	if a.ok("GET", "/recipes", nil, &all); len(all) < 10 {
		t.Fatalf("只有 %d 条配方", len(all))
	}
	ref := api.ModelRef{Source: api.SourceLocal, Id: "/data/models/Qwen3-8B"}
	var h api.ModelHints
	a.ok("POST", "/models/identify", ref, &h)
	if h.Recipe.Name != "qwen3" || len(h.Recipe.Engines) == 0 || h.Recipe.Source == "" {
		t.Fatalf("识别结果里没有配方：%+v", h)
	}
	spec := localSpec()
	spec.Model, spec.Args = ref, []string{"--reasoning-parser=mine"}
	in := api.DeploymentInput{Name: "q", Replicas: ptr(1), Spec: spec}
	var pv api.DeploymentPreview
	a.ok("POST", "/deployments/preview", in, &pv)
	if !strings.Contains(pv.Command, "--reasoning-parser=mine") || strings.Contains(pv.Command, "hermes") {
		t.Errorf("平台改了用户的参数：%s", pv.Command)
	}
	a.ok("POST", "/deployments", in, nil)
	c.waitState("q", api.DepRunning)
	ref.Id = "/data/models/unknown"
	if a.ok("POST", "/models/identify", ref, &h); h.Recipe.Name != "" {
		t.Errorf("没有配方的模型给出了 %s", h.Recipe.Name)
	}
}

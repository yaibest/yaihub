// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/simnode"
)

// 导入到共享目录：只交给一台节点写，要写的目录原样传过去；之后其他节点也能部署它。
func TestImportToSharedDir(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	got := make(chan wire.ImportArgs, 1)
	c.node(simnode.Config{Name: "gpu-01", Devices: 1, Command: func(typ string, b []byte) (any, error) {
		if typ == wire.CmdModelImport {
			var a wire.ImportArgs
			_ = json.Unmarshal(b, &a)
			got <- a
		}
		return nil, nil
	}})
	c.node(simnode.Config{Name: "gpu-02", Devices: 1})
	eventually(t, 5*time.Second, "节点上线", func() bool {
		var ns []api.Node
		c.admin.ok("GET", "/nodes", nil, &ns)
		return len(ns) == 2 && ns[0].State == api.NodeOnline && ns[1].State == api.NodeOnline
	})
	in := api.ModelAdd{Model: api.ModelRef{Id: "org/x", Revision: "v1"}, Nodes: []string{"gpu-01", "gpu-02"}, ImportPath: "/data/x", SharedDir: "/mnt/share"}
	c.admin.fails(http.StatusBadRequest, "POST", "/models", in)
	in.Nodes = in.Nodes[:1]
	in.Pin = true
	c.admin.fails(http.StatusBadRequest, "POST", "/models", in)
	in.Pin = false
	c.admin.ok("POST", "/models", in, nil)
	select {
	case a := <-got:
		if a.SharedDir != "/mnt/share" || a.Path != "/data/x" || a.ModelID != wire.ModelID(a.Ref) {
			t.Errorf("%+v", a)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("节点没有收到导入指令")
	}
	c.fakeEngine()
	sp := localSpec()
	sp.Model = api.ModelRef{Source: api.SourceImported, Id: "org/x", Revision: "v1"}
	n := 2
	c.admin.ok("POST", "/deployments", api.DeploymentInput{Name: "shared", Replicas: &n, Spec: sp}, nil)
	c.waitState("shared", api.DepRunning)
}

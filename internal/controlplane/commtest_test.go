// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"net/http"
	"slices"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/simnode"
)

func TestCommTest(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	a := c.admin
	view := func(name string) (v api.Node) { a.ok("GET", "/nodes/"+name, nil, &v); return v }
	for i, name := range []string{"gpu-01", "gpu-02"} {
		n := c.node(simnode.Config{Name: name, Devices: 4 - i})
		eventually(t, 5*time.Second, "上线", func() bool { return n.Manifest() != nil })
		a.ok("PUT", "/nodes/"+name, api.NodeInput{Version: view(name).Version, DataAddress: "10.0.0." + string(rune('1'+i))}, nil)
	}
	run := func(nodes ...string) api.NodeAction { return api.NodeAction{Action: "comm_test", Nodes: nodes} }
	a.fails(http.StatusBadRequest, "POST", "/nodes/gpu-01/actions", run())
	a.fails(http.StatusBadRequest, "POST", "/nodes/gpu-01/actions", run("gpu-01"))
	a.fails(http.StatusNotFound, "POST", "/nodes/gpu-01/actions", run("gpu-09"))
	idle := func() {
		t.Helper()
		eventually(t, 5*time.Second, "结束", func() bool { return view("gpu-01").Busy == "" && view("gpu-02").Busy == "" })
	}
	a.ok("POST", "/nodes/gpu-01/actions", run("gpu-02"), nil)
	idle()
	// 单机验收会重写基线，但要保留多机通信这一项；重复测试只留最新一次。
	a.ok("POST", "/nodes/gpu-01/actions", api.NodeAction{Action: "acceptance"}, nil)
	idle()
	a.ok("POST", "/nodes/gpu-02/actions", run("gpu-01"), nil)
	idle()
	for name, want := range map[string]int{"gpu-01": 2, "gpu-02": 1} {
		v := view(name)
		if len(v.Acceptance) != want {
			t.Fatalf("%s 的基线：%+v", name, v.Acceptance)
		}
		r := v.Acceptance[want-1]
		if r.Name != launch.CommTestName || !r.Ok || r.Value != 90 || r.Target != "gpu-02、gpu-01" || r.Message != "2 个节点、每个 3 张卡" {
			t.Fatalf("%s：%+v", name, r)
		}
	}
	c.fakeEngine()
	c.deploy("demo", 1)
	c.waitState("demo", api.DepRunning)
	a.fails(http.StatusConflict, "POST", "/nodes/gpu-01/actions", run("gpu-02"))
}

// 分批升级时有一台失败：停在那里，其余节点不动。
func TestUpgradeStopsOnFailure(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	var nodes []*simnode.Node
	for _, name := range []string{"gpu-01", "gpu-02", "gpu-03"} {
		n := c.node(simnode.Config{Name: name, Devices: 1})
		eventually(t, 5*time.Second, "上线", func() bool { return n.Manifest() != nil })
		nodes = append(nodes, n)
	}
	var u api.NodeUpgrade
	c.admin.ok("POST", "/node-upgrades", api.NodeUpgradeInput{Image: "node:broken"}, &u)
	eventually(t, 15*time.Second, "停下", func() bool {
		var us []api.NodeUpgrade
		c.admin.ok("GET", "/node-upgrades", nil, &us)
		u = us[0]
		return u.State == api.UpgradeStopped
	})
	if u.Nodes[0].State != api.UpgradeFailed || u.Nodes[0].Message == "" || u.Nodes[1].State != api.UpgradeSkipped || u.Nodes[2].State != api.UpgradeSkipped {
		t.Fatalf("%+v", u.Nodes)
	}
	for _, n := range nodes[1:] {
		if slices.Contains(n.Commands(), wire.CmdUpgrade) {
			t.Fatal("失败之后还在升级其他节点")
		}
	}
}

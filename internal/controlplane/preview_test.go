// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"net/http"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/simnode"
)

func TestPreviewAndEnvChecks(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	n := c.node(simnode.Config{Name: "gpu-01", Devices: 1})
	// 连上以后还要等加速卡清单上报，预览才知道显存有多大；机器慢时两者会差一会儿。
	eventually(t, 20*time.Second, "上报加速卡", func() bool {
		var v api.Node
		c.admin.ok("GET", "/nodes/gpu-01", nil, &v)
		return n.Manifest() != nil && v.State == api.NodeOnline && len(v.Devices) == 1
	})
	spec := localSpec()
	spec.Resources = api.Resources{MemoryBudget: "20Gi"}
	var p api.DeploymentPreview
	c.admin.ok("POST", "/deployments/preview", api.DeploymentInput{Name: "a", Spec: spec}, &p)
	if !strings.Contains(p.Command, "--gpu-memory-utilization=0.25") { // 模拟的卡是 80 GiB
		t.Errorf("等价命令里没有显存比例：%s", p.Command)
	}
	spec.Resources.MemoryOverhead = "4Gi"
	c.admin.ok("POST", "/deployments/preview", api.DeploymentInput{Name: "a", Spec: spec}, &p)
	if !strings.Contains(p.Command, "--gpu-memory-utilization=0.20") {
		t.Errorf("额外显存没有从预算里减掉：%s", p.Command)
	}
	for want, r := range map[string]api.Resources{
		"调小额外显存":         {MemoryBudget: "20Gi", MemoryOverhead: "20Gi"},
		"额外显存：容量格式不对":    {MemoryBudget: "20Gi", MemoryOverhead: "-1"},
		"memoryOverhead": {MemoryOverhead: "1Gi"},
		"显存预算至少 256Mi":   {MemoryBudget: "100Mi"},
	} {
		bad := spec
		bad.Resources = r
		if msg := c.admin.fails(http.StatusBadRequest, "POST", "/deployments", api.DeploymentInput{Name: "a", Spec: bad}); !strings.Contains(msg, want) {
			t.Errorf("%s：%s", want, msg)
		}
	}
	var g api.GlobalSettings
	c.admin.ok("GET", "/settings", nil, &g)
	for want, e := range map[string]api.EnvSettings{
		"commInterface": {CommInterface: "eth0; rm"},
		"rdma.devices":  {Rdma: api.RdmaSettings{Devices: []string{"/dev/x"}}},
		"gidIndex":      {Rdma: api.RdmaSettings{GidIndex: ptr(300)}},
		"commTestImage": {CommTestImage: "--privileged x"},
	} {
		g.Env = e
		if msg := c.admin.fails(http.StatusBadRequest, "PUT", "/settings", g); !strings.Contains(msg, want) {
			t.Errorf("%s：%s", want, msg)
		}
	}
	spec.Settings.DistPorts = "25000-26000"
	c.admin.fails(http.StatusBadRequest, "POST", "/deployments", api.DeploymentInput{Name: "a", Spec: spec})
}

// 引擎没有限制显存的参数时，共享一张卡要先确认。
func TestSharedNeedsConfirm(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	c.admin.ok("POST", "/engines/plain/versions", api.EngineVersionInput{Yaml: "kind: EngineVersion\nengine: plain\nname: v1\nimage: 127.0.0.1:1/plain:v1\nargs: [\"{{port}}\"]\nready: { http: /health }\nendpoints: [chat]\ndevices: [nvidia]\n"}, nil)
	in := api.DeploymentInput{Name: "a", Replicas: ptr(0), Spec: localSpec()}
	in.Spec.Resources = api.Resources{MemoryBudget: "8Gi"}
	c.admin.ok("POST", "/deployments", in, nil) // 能限制显存的引擎不用确认
	in.Name, in.Spec.Engine = "b", "plain"
	if msg := c.admin.fails(http.StatusConflict, "POST", "/deployments", in); !strings.Contains(msg, "confirm_required") || !strings.Contains(msg, "无法限制显存") {
		t.Errorf("没有要求确认：%s", msg)
	}
	in.ConfirmShared = true
	c.admin.ok("POST", "/deployments", in, nil)
}

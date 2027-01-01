// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"net/http"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/simnode"
)

// 停止后不留副本，改设置和重新提交都不会让它自己起来；启动后副本数、温备、自动扩缩照原样恢复。
func TestStopAndStart(t *testing.T) { // 2-M5
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	n := c.node(simnode.Config{Name: "gpu-01", Devices: 4, Engines: true})
	c.deploy("demo", 2)
	c.waitState("demo", api.DepRunning)
	d := c.deployment("demo")
	a.ok("PUT", "/deployments/demo", api.DeploymentInput{Name: "demo", Version: d.Version, Spec: d.Spec, WarmStandby: ptr(1), Autoscale: &api.Autoscale{Min: 2, Max: 3, PerReplica: 8}}, nil)
	eventually(t, 15*time.Second, "温备就绪", func() bool { return c.deployment("demo").WarmReady == 1 })
	act := func(action string) {
		t.Helper()
		a.ok("POST", "/deployments/demo/actions", api.DeploymentAction{Action: api.DeploymentActionAction(action)}, nil)
	}

	a.fails(http.StatusConflict, "POST", "/deployments/demo/actions", api.DeploymentAction{Action: "start"})
	c.exec(`UPDATE deployments SET near_limit='排队' WHERE name='demo'`)
	act("stop")
	if s := c.deployment("demo").State; s != api.DepStopped {
		t.Errorf("停止后马上看，状态是 %s", s)
	}
	a.fails(http.StatusConflict, "POST", "/deployments/demo/actions", api.DeploymentAction{Action: "stop"})
	eventually(t, 15*time.Second, "副本全停", func() bool { return len(n.Members()) == 0 && c.deployment("demo").Message == "" })
	d = c.deployment("demo")
	if !d.Stopped || d.Replicas != 2 || d.WarmStandby != 1 || d.Autoscale == nil || d.Autoscale.Max != 3 || d.Ready != 0 || d.NearLimit {
		t.Errorf("设置没有留住：%+v", d)
	}

	a.ok("PUT", "/deployments/demo", api.DeploymentInput{Name: "demo", Version: d.Version, Spec: d.Spec, Priority: ptr(3)}, nil)
	time.Sleep(3 * time.Second)
	if d = c.deployment("demo"); d.State != api.DepStopped || d.Priority != 3 || len(n.Members()) != 0 {
		t.Errorf("改设置不该让它启动：%+v", d)
	}

	act("start")
	eventually(t, 20*time.Second, "照原样恢复", func() bool {
		d := c.deployment("demo")
		return d.State == api.DepRunning && !d.Stopped && d.Ready == 2 && d.WarmReady == 1 && d.Autoscale != nil
	})
}

// 更新到一半时停止，新旧修订的副本都停；副本数是 0 的部署启动时按 1 个。
func TestStopWhileUpdating(t *testing.T) { // 2-M5
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	n := c.node(simnode.Config{Name: "gpu-01", Devices: 2, Engines: true})
	c.deploy("demo", 2)
	c.waitState("demo", api.DepRunning)
	c.exec(`INSERT INTO revisions SELECT (jsonb_populate_record(r, '{"number": 2}')).* FROM revisions r WHERE deployment='demo'`)
	c.exec(`UPDATE deployments SET revision=2 WHERE name='demo'`)
	eventually(t, 10*time.Second, "更新中", func() bool { return c.deployment("demo").Rollout.From == 1 })
	a.ok("POST", "/deployments/demo/actions", api.DeploymentAction{Action: "stop"}, nil)
	eventually(t, 15*time.Second, "副本全停", func() bool { return len(n.Members()) == 0 })
	a.ok("POST", "/deployments/demo/actions", api.DeploymentAction{Action: "scale", Replicas: 0}, nil)
	a.ok("POST", "/deployments/demo/actions", api.DeploymentAction{Action: "start"}, nil)
	eventually(t, 15*time.Second, "启动 1 个", func() bool {
		d := c.deployment("demo")
		return d.State == api.DepRunning && d.Replicas == 1 && d.Ready == 1
	})
}

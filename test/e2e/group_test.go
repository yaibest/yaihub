// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

// 跨节点副本：一台放不下时拆成两个成员；任一成员出问题，整组重来。
func TestGroupReplica(t *testing.T) { // 2-A1、2-A2、2-A3
	a := &app{t: t, name: "group"}
	t.Cleanup(a.remove)
	y := strings.Replace(a.yaml(1, 4, ""), "{ tp: 4 }", "{ tp: 4, pp: 2 }", 1)
	ok(t, "POST", "/apply", api.ApplyInput{Yaml: y}, nil)
	var k api.ApiKeyCreated
	ok(t, "POST", "/api-keys", api.ApiKeyInput{Name: fmt.Sprintf("group-%d", time.Now().UnixNano())}, &k)
	a.key = k.Key
	a.running(90 * time.Second)
	eventually(t, 15*time.Second, "可以经网关调用", func() bool { return a.chat() == nil })
	r := a.replicas()[0]
	if len(r.Members) != 2 || r.Members[0].Node == r.Members[1].Node || len(r.Members[0].Devices) != 4 {
		t.Fatalf("成员：%+v", r.Members)
	}
	for i, m := range r.Members {
		for _, want := range []string{"--nnodes=2", fmt.Sprintf("--node-rank=%d", i), "--master-addr=", "--master-port="} {
			if !strings.Contains(m.Command, want) {
				t.Errorf("成员 %d 的等价命令里没有 %s：%s", i, want, m.Command)
			}
		}
	}
	ids := func() []string { return append(containers(t, "node1", a.name), containers(t, "node2", a.name)...) }
	before := ids()
	if len(before) != 2 {
		t.Fatalf("应有 2 个容器，实际 %d 个", len(before))
	}
	// 只杀 1 号成员，0 号也要一起重来。
	since := time.Now().Add(-time.Second)
	sh(t, r.Members[1].Node, "docker kill $(docker ps -q --filter label=yaihub.deployment=group)")
	eventually(t, 30*time.Second, "整组重启", func() bool { return event(t, "GroupRestart", since) })
	eventually(t, 60*time.Second, "两个成员都换了新容器", func() bool {
		now := ids()
		return len(now) == 2 && !slices.ContainsFunc(now, func(c string) bool { return slices.Contains(before, c) })
	})
	a.running(60 * time.Second)
	eventually(t, 15*time.Second, "重启后可以调用", func() bool { return a.chat() == nil })
}

// 两个小模型共享一张卡，参数里带显存比例；整卡副本不会放上去。
func TestSharedCard(t *testing.T) { // 2-C1
	mk := func(name string) *app {
		a := &app{t: t, name: name}
		t.Cleanup(a.remove)
		y := strings.Replace(a.yaml(1, 1, ""), "{ layout: { tp: 1 } }", "{ memoryBudget: 20Gi }", 1)
		ok(t, "POST", "/apply", api.ApplyInput{Yaml: y}, nil)
		return a
	}
	a, b := mk("share-a"), mk("share-b")
	a.running(90 * time.Second)
	b.running(90 * time.Second)
	x, y := a.replicas()[0].Members[0], b.replicas()[0].Members[0]
	if x.Node != y.Node || !slices.Equal(x.Devices, y.Devices) {
		t.Errorf("应该在同一张卡上：%s %v 和 %s %v", x.Node, x.Devices, y.Node, y.Devices)
	}
	if !strings.Contains(x.Command, "--gpu-memory-utilization=0.25") {
		t.Errorf("没有按显存预算限制引擎：%s", x.Command)
	}
	w := deploy(t, "whole", 1, 1, "")
	if m := w.replicas()[0].Members[0]; slices.Equal(m.Devices, x.Devices) {
		t.Error("整卡副本放到了共享的卡上")
	}
}

// 分批升级：先升一台，等确认，再升其余；引擎不重启。
func TestStagedUpgrade(t *testing.T) { // 2-G3
	a := deploy(t, "staged", 2, 1, "")
	ids := func() []string { return append(containers(t, "node1", a.name), containers(t, "node2", a.name)...) }
	before := ids()
	const image = "ghcr.io/yaibest/yaihub-node-dev:staged"
	for _, n := range []string{"node1", "node2"} {
		sh(t, n, "docker tag ghcr.io/yaibest/yaihub-node-dev:dev "+image)
	}
	var u api.NodeUpgrade
	ok(t, "POST", "/node-upgrades", api.NodeUpgradeInput{Image: image, Canary: []string{"node2"}}, &u)
	state := func() api.NodeUpgradeState {
		var us []api.NodeUpgrade
		ok(t, "GET", "/node-upgrades", nil, &us)
		return us[0].State
	}
	running := func(n string) string { return sh(t, n, "docker inspect -f '{{.Config.Image}}' yaihub-node") }
	a.during(func() {
		eventually(t, 90*time.Second, "第一批升级完，等待确认", func() bool { return state() == api.UpgradeWaiting })
		if running("node2") != image || running("node1") == image {
			t.Errorf("第一批应该只升级 node2：%s、%s", running("node1"), running("node2"))
		}
		ok(t, "POST", "/node-upgrades/"+u.Id+"/actions", api.NodeUpgradeAction{Action: api.UpgradeContinue}, nil)
		eventually(t, 90*time.Second, "全部升级完", func() bool { return state() == api.UpgradeAllDone })
	})
	if running("node1") != image {
		t.Errorf("node1 还是 %s", running("node1"))
	}
	if after := ids(); !slices.Equal(before, after) {
		t.Errorf("引擎容器变了：%v → %v", before, after)
	}
}

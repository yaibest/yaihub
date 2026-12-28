// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

func leading(url string) bool { return term(url) > 0 }

// term 返回这个实例的任期号，不是主时为 0。
func term(url string) (n uint64) {
	resp, err := (&http.Client{Timeout: 2 * time.Second, Transport: hc.Transport}).Get(url + "/healthz/leader")
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		_, _ = fmt.Fscan(resp.Body, &n)
	}
	return n
}

// allOnline 在切换期间接口报错时返回假，不让测试失败。
// allOnline 判断两台节点是不是都连着。控制面刚恢复时，还没重连的节点也显示在线，所以要看心跳。
func allOnline() bool {
	var ns []api.Node
	code, b, err := call("GET", "/nodes", nil)
	return err == nil && code == 200 && json.Unmarshal(b, &ns) == nil && len(ns) == 2 &&
		!slices.ContainsFunc(ns, func(n api.Node) bool { return n.State != api.NodeOnline || time.Since(n.LastSeen) > 12*time.Second })
}

// 停掉主控制面，30 秒内备用接管；再切换数据库。推理全程不中断。对应 G2 关口。
func TestHAFailover(t *testing.T) {
	if os.Getenv("YAIHUB_E2E_HA") == "" {
		t.Skip("需要高可用环境：make ha")
	}
	t.Cleanup(func() { server = first })
	a := deploy(t, "ha", 2, 1, "")
	before := append(containers(t, "node1", a.name), containers(t, "node2", a.name)...)
	if !leading(first) || leading(second) {
		t.Fatal("一开始应该由第一个实例做主")
	}
	// 备实例也能提供管理接口。
	server = second
	a.get()

	a.during(func() {
		compose(t, "kill", "server") // 相当于进程突然没了
		start := time.Now()
		eventually(t, 30*time.Second, "备用接管", func() bool { return leading(second) })
		t.Logf("%s 后接管", time.Since(start).Round(100*time.Millisecond))
		eventually(t, 30*time.Second, "两台节点都连上新的主实例", allOnline)
		t.Logf("%s 后节点全部连上", time.Since(start).Round(100*time.Millisecond))
		three := 3
		d := a.get()
		ok(t, "PUT", "/deployments/"+a.name, api.DeploymentInput{Name: a.name, Version: d.Version, Replicas: &three, Spec: d.Spec}, nil)
		a.running(60 * time.Second)
	})

	compose(t, "up", "-d", "--wait", "server")
	if leading(first) {
		t.Fatal("回来的实例抢走了主")
	}
	server = first
	a.get()

	// 旧主要过一会儿才发现数据库断开，等到新任期才算恢复。
	old := term(second)
	if old == 0 {
		t.Fatal("第二个实例应该还是主")
	}
	a.during(func() {
		compose(t, "stop", "--timeout", "5", "postgres")
		compose(t, "exec", "-T", "-u", "postgres", "postgres2", "pg_ctl", "promote", "-w")
		start := time.Now()
		eventually(t, 60*time.Second, "有实例连上新主库", func() bool { return max(term(first), term(second)) > old })
		eventually(t, 60*time.Second, "节点恢复", allOnline)
		t.Logf("数据库切换后 %s 恢复管理", time.Since(start).Round(100*time.Millisecond))
		two := 2
		d := a.get()
		ok(t, "PUT", "/deployments/"+a.name, api.DeploymentInput{Name: a.name, Version: d.Version, Replicas: &two, Spec: d.Spec}, nil)
		a.running(60 * time.Second)
	})
	after := append(containers(t, "node1", a.name), containers(t, "node2", a.name)...)
	for _, c := range before {
		if !slices.Contains(after, c) {
			t.Errorf("引擎容器 %s 在切换中被停掉了", c[:12])
		}
	}
}

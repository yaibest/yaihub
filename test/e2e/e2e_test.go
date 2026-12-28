// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/test/monitoring"
)

// TestE2EFlow：从 YAML 到推理请求走全链路，再滚动更新、扩缩、换卡。
func TestE2EFlow(t *testing.T) {
	a := deploy(t, "flow", 2, 2, "args: [--max-model-len=4096]")

	t.Run("等价命令与实际容器一致", func(t *testing.T) {
		m := a.replicas()[0].Members[0]
		var c []struct {
			Path   string
			Args   []string
			Config struct {
				Image string
				Env   []string
			}
			HostConfig struct {
				Privileged bool
				ShmSize    int64
				LogConfig  struct{ Config map[string]string }
				Mounts     []struct {
					Target   string
					ReadOnly bool
				}
				Binds []string
			}
		}
		if err := json.Unmarshal([]byte(sh(t, m.Node, "docker inspect "+m.ContainerId)), &c); err != nil {
			t.Fatal(err)
		}
		x := c[0]
		if x.HostConfig.Privileged || x.HostConfig.LogConfig.Config["max-size"] == "" || x.HostConfig.ShmSize == 0 {
			t.Errorf("容器设置不对：%+v", x.HostConfig)
		}
		if !strings.Contains(m.Command, x.Config.Image) {
			t.Errorf("命令里没有实际使用的镜像 %s：\n%s", x.Config.Image, m.Command)
		}
		hidden := 0
		for _, arg := range x.Args {
			if !strings.Contains(m.Command, arg) {
				hidden++ // 只有引擎密钥可以不同
			}
		}
		if hidden != 1 {
			t.Errorf("有 %d 个参数与命令不同，应该只有引擎密钥：\n%v\n%s", hidden, x.Args, m.Command)
		}
	})

	t.Run("绕过网关直连引擎失败", func(t *testing.T) {
		m := a.replicas()[0].Members[0]
		other := map[string]string{"node1": "node2", "node2": "node1"}[m.Node]
		url := fmt.Sprintf("http://%s:%d/health", m.Node, m.Port)
		if out, err := trySh(other, "wget -T 3 -qO- "+url); err == nil {
			t.Errorf("另一台机器直连引擎成功了：%s", out)
		}
		// 从节点本机可以访问，说明上面失败的原因是防火墙而不是服务没起来。
		if out, err := trySh(m.Node, "wget -T 3 -qO- "+url); err != nil {
			t.Errorf("引擎没有在监听：%s", out)
		}
	})

	t.Run("滚动更新不丢请求", func(t *testing.T) {
		a.during(func() {
			ok(t, "POST", "/apply", api.ApplyInput{Yaml: a.yaml(2, 2, "args: [--max-model-len=8192]")}, nil)
			eventually(t, 90*time.Second, "更新到修订 2", func() bool {
				rs := a.replicas()
				return a.get().Revision == 2 && len(rs) == 2 && !slices.ContainsFunc(rs, func(r api.Replica) bool { return r.Revision != 2 || r.State != api.ReplicaRunning })
			})
		})
	})

	t.Run("扩缩", func(t *testing.T) {
		ok(t, "POST", "/deployments/flow/actions", api.DeploymentAction{Action: "scale", Replicas: 4}, nil)
		a.running(60 * time.Second)
		ok(t, "POST", "/deployments/flow/actions", api.DeploymentAction{Action: "scale", Replicas: 5}, nil)
		eventually(t, 10*time.Second, "说明缺什么资源", func() bool {
			return slices.ContainsFunc(a.replicas(), func(r api.Replica) bool { return r.State == api.ReplicaWaiting && strings.Contains(r.Reason, "2 张") })
		})
		ok(t, "POST", "/deployments/flow/actions", api.DeploymentAction{Action: "scale", Replicas: 1}, nil)
		eventually(t, 60*time.Second, "多余的容器停掉", func() bool {
			return len(containers(t, "node1", "flow"))+len(containers(t, "node2", "flow")) == 1
		})
	})
}

// TestE2EPrometheus：指标端点需要令牌，带统一的标签；用同一个令牌做服务发现，列出的节点、网关、控制面都抓得到。
func TestE2EPrometheus(t *testing.T) {
	a := deploy(t, "prom", 1, 1, "")
	m := a.replicas()[0].Members[0]
	if out, err := trySh(m.Node, "wget -qO- http://127.0.0.1:19091/metrics"); err == nil {
		t.Errorf("没有令牌也能读指标：%.200s", out)
	}
	file := filepath.Join(t.TempDir(), "token")
	compose(t, "cp", "server:/var/lib/yaihub-server/metrics.token", file)
	tok, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	scrape := func(address string) string {
		out, _ := trySh(m.Node, "wget -qO- --header 'Authorization: Bearer "+strings.TrimSpace(string(tok))+"' http://"+address+"/metrics")
		return out
	}
	eventually(t, 20*time.Second, "指标带部署名标签", func() bool {
		out := scrape("127.0.0.1:19091")
		return strings.Contains(out, `deployment="prom"`) && strings.Contains(out, "yaihub_device_healthy")
	})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server+"/api/v1/prometheus/targets", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var targets []api.PrometheusTarget
	if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil || resp.StatusCode != http.StatusOK || len(targets) != 4 {
		t.Fatalf("用指标令牌做服务发现：%d %v %+v", resp.StatusCode, err, targets)
	}
	for _, x := range targets {
		want := map[bool]string{x.Labels["node"] != "": "yaihub_device_healthy", x.Labels["gateway"] != "": "yaihub_gateway_connected 1", x.Labels["server"] != "": "yaihub_server_leader 1"}[true]
		if out := scrape(x.Targets[0]); !strings.Contains(out, want) || !strings.Contains(out, "process_resident_memory_bytes ") || !strings.Contains(out, "process_open_fds ") {
			t.Errorf("抓不到 %v 的 %s：%.200s", x, want, out)
		}
	}
}

// TestE2EOverload：在跑着的部署上打开过载保护，不重启副本；一下子来很多请求时，多的马上被拒绝，处理的不变慢，控制台看得出来。
func TestE2EOverload(t *testing.T) { // 2-M1
	const slow = "env: { FAKE_TTFT: \"500ms\", FAKE_TOKENS: \"1\" }"
	a := deploy(t, "overload", 2, 1, slow)
	ids := func() (out []string) {
		for _, r := range a.replicas() {
			out = append(out, r.Members[0].ContainerId)
		}
		slices.Sort(out)
		return out
	}
	old, revision := ids(), a.get().Revision
	ok(t, "POST", "/apply", api.ApplyInput{Yaml: a.yaml(2, 1, slow+"\nmaxInflight: 4")}, nil)
	time.Sleep(2 * time.Second) // 网关收到新配置
	if now := ids(); !slices.Equal(old, now) || a.get().Revision != revision {
		t.Errorf("改上限不该动副本：%v → %v", old, now)
	}

	usage := func() (u api.UsageRow) {
		var rows []api.UsageRow
		ok(t, "GET", "/usage?service=overload&groupBy=service&step=total&since="+url.QueryEscape(time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)), nil, &rows)
		if len(rows) > 0 {
			u = rows[0]
		}
		return u
	}
	before := usage()

	since := time.Now()
	var mu sync.Mutex
	var wg sync.WaitGroup
	var served []time.Duration
	rejected := 0
	for range 40 {
		wg.Go(func() {
			start := time.Now()
			req, _ := http.NewRequest("POST", gateway+"/v1/chat/completions", strings.NewReader(`{"model":"overload","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer "+a.key)
			resp, err := hc.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case resp.StatusCode == 200:
				served = append(served, time.Since(start))
			case resp.StatusCode == 503 && resp.Header.Get("Retry-After") != "" && strings.Contains(string(b), "overloaded"):
				rejected++
			default:
				t.Errorf("%d %s", resp.StatusCode, b)
			}
		})
	}
	wg.Wait()
	slices.Sort(served)
	// 两个副本各处理 4 个，再排 8 个，其余的拒绝。机器忙时，来得晚的会赶上空位，所以留一点余地。
	if len(served) < 16 || len(served) > 20 || len(served)+rejected != 40 {
		t.Fatalf("处理了 %d 个，拒绝了 %d 个，应为 16 和 24", len(served), rejected)
	}
	t.Logf("处理了 %d 个，拒绝了 %d 个；先处理的最多 %v，排队的最多 %v", len(served), rejected, served[7], served[15])
	if served[7] > time.Second {
		t.Errorf("先处理的用了 %v", served[7])
	}

	eventually(t, 15*time.Second, "服务标明正在拒绝请求", func() bool {
		var s api.Service
		ok(t, "GET", "/services/overload", nil, &s)
		return s.OverloadedSince != nil
	})
	eventually(t, 15*time.Second, "用量里分开算", func() bool {
		u := usage()
		return u.Rejected == before.Rejected+int64(rejected) && u.Errors == before.Errors
	})
	// 拒绝用了多久，看网关自己记的：Docker 的端口转发有时要多花 200 毫秒。
	var logs api.RequestList
	eventually(t, 15*time.Second, "每个被拒绝的都有请求记录", func() bool {
		ok(t, "GET", "/requests?service=overload&limit=100&since="+url.QueryEscape(since.UTC().Format(time.RFC3339Nano)), nil, &logs)
		return len(logs.Items) == rejected
	})
	for _, x := range logs.Items {
		if x.Code != "overloaded" || x.LatencyMs > 100 {
			t.Errorf("拒绝用了 %v 毫秒：%+v", x.LatencyMs, x)
		}
	}
}

// TestE2EMonitoring：照安装指南配好 Prometheus，再导入仓库里的看板和告警规则，不改一个字就能用。
func TestE2EMonitoring(t *testing.T) { // 2-K4
	a := deploy(t, "monitor", 1, 1, "maxInflight: 100") // 设了上限才有排队数
	compose(t, "exec", "-T", "server", "/yaihub", "backup", "-o", "/var/lib/yaihub-server/e2e-monitor.tar.gz")
	const assets = "../../deploy/monitoring"
	dir := t.TempDir()
	guide, err := os.ReadFile("../../docs/guide/install.md")
	if err != nil {
		t.Fatal(err)
	}
	_, config, _ := strings.Cut(string(guide), "\n  scrape_configs:")
	config, _, found := strings.Cut(config, "\n  ```")
	if !found {
		t.Fatal("安装指南里没有 Prometheus 的配置")
	}
	config = "global: { scrape_interval: 5s }\nrule_files: [/etc/prometheus/alerts.yaml]\nscrape_configs:" + strings.ReplaceAll(strings.ReplaceAll(config, "\n  ", "\n"), "<控制面地址>", "server")
	rules, err := os.ReadFile(filepath.Join(assets, "alerts.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{"prometheus.yml": []byte(config), "alerts.yaml": rules} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil { // 容器里的 Prometheus 用别的用户读
			t.Fatal(err)
		}
	}
	for from, to := range map[string]string{"metrics.token": "metrics.token", "gateway/ca.crt": "ca.crt"} {
		compose(t, "cp", "server:/var/lib/yaihub-server/"+from, filepath.Join(dir, to))
		if err := os.Chmod(filepath.Join(dir, to), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	name := project + "-prometheus"
	run := func(args ...string) string {
		t.Helper()
		out, err := docker(args...)
		if err != nil {
			t.Fatalf("docker %v：%v\n%s", args, err, out)
		}
		return out
	}
	_, _ = docker("rm", "-f", name)
	t.Cleanup(func() { _, _ = docker("rm", "-f", name) })
	run("create", "--name", name, "--network", project+"_default", "-p", "127.0.0.1::9090", "prom/prometheus:v3.17.0")
	run("cp", dir+"/.", name+":/etc/prometheus/")
	run("start", name)
	base := "http://" + run("port", name, "9090/tcp")
	get := func(path string, data any) error {
		resp, err := hc.Get(base + "/api/v1/" + path)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		x := struct {
			Data  any
			Error string
		}{Data: data}
		if err := json.NewDecoder(resp.Body).Decode(&x); err != nil {
			return err
		}
		if x.Error != "" {
			return errors.New(x.Error)
		}
		return nil
	}
	query := func(expr string) (n int, err error) {
		var x struct{ Result []any }
		err = get("query?query="+url.QueryEscape(expr), &x)
		return len(x.Result), err
	}
	eventually(t, 60*time.Second, "Prometheus 启动", func() bool { _, err := query("1"); return err == nil })
	if err := a.ask(`{"model":"monitor","stream":true,"messages":[{"role":"user","content":"hi"}]}`); err != nil { // 流式的才有首 token 延迟
		t.Fatal(err)
	}

	qs, err := monitoring.Queries(assets)
	if err != nil {
		t.Fatal(err)
	}
	missing := map[string]bool{}
	fill := strings.NewReplacer("$__rate_interval", "1m", "$service", "monitor", "$deployment", ".*", "$node", "node1")
	for _, q := range qs {
		if _, err := query(fill.Replace(q.Expr)); err != nil {
			t.Errorf("%s 的查询有错：%v\n%s", q.From, err, q.Expr)
		}
		for _, m := range monitoring.Metrics(q.Expr) {
			missing[m] = true
		}
	}
	for _, m := range []string{ // 这套环境里没有的，由单元测试检查
		"yaihub_member_device_memory_bytes",                        // 假设备插件不报每个副本占的显存
		"yaihub_gateway_certificate_expiry_timestamp_seconds",      // 网关没有用证书
		"yaihub_server_push_backlog", "yaihub_server_ship_backlog", // 没有配置推送和外送
	} {
		delete(missing, m)
	}
	for end := time.Now().Add(90 * time.Second); len(missing) > 0 && time.Now().Before(end); time.Sleep(time.Second) {
		for m := range missing {
			if n, err := query(m); err == nil && n > 0 {
				delete(missing, m)
			}
		}
	}
	if len(missing) > 0 {
		t.Errorf("看板和规则用到、却抓不到的指标：%v", slices.Sorted(maps.Keys(missing)))
	}

	type rule struct{ Name, State, Health, LastError string }
	var evaluated []rule
	eventually(t, 60*time.Second, "每条规则都算过一次", func() bool {
		var x struct{ Groups []struct{ Rules []rule } }
		err := get("rules", &x)
		evaluated = nil
		for _, g := range x.Groups {
			evaluated = append(evaluated, g.Rules...)
		}
		return err == nil && len(evaluated) > 0 && !slices.ContainsFunc(evaluated, func(r rule) bool { return r.Health == "unknown" })
	})
	for _, r := range evaluated {
		if r.Health != "ok" || r.State == "firing" {
			t.Errorf("%s：%s %s %s。一切正常时不该有错，也不该告警", r.Name, r.Health, r.State, r.LastError)
		}
	}
}

// TestE2EAgentUpgrade：升级节点代理不重启引擎；新版本起不来时留在旧版本。
func TestE2EAgentUpgrade(t *testing.T) {
	a := deploy(t, "upgrade", 2, 1, "")
	before := append(containers(t, "node1", "upgrade"), containers(t, "node2", "upgrade")...)
	image := sh(t, "node1", "docker inspect -f '{{.Config.Image}}' yaihub-node")
	sh(t, "node1", "docker tag "+image+" ghcr.io/yaibest/yaihub-node:next")
	sh(t, "node1", "printf 'FROM "+image+"\\nRUN printf \"#!/bin/sh\\\\nexit 1\\\\n\" > /usr/local/bin/yaihub-node\\n' | docker build -q -t ghcr.io/yaibest/yaihub-node:broken -")
	upgrade := func(img, reason string) {
		start := time.Now().Add(-time.Second)
		a.during(func() {
			ok(t, "POST", "/nodes/node1/actions", api.NodeAction{Action: "upgrade", Image: img}, nil)
			eventually(t, 150*time.Second, "事件 "+reason, func() bool { return event(t, reason, start) })
			eventually(t, 30*time.Second, "节点在线", func() bool {
				var n api.Node
				ok(t, "GET", "/nodes/node1", nil, &n)
				return n.State == api.NodeOnline
			})
		})
	}
	upgrade("ghcr.io/yaibest/yaihub-node:next", "AgentUpgraded")
	if got := sh(t, "node1", "docker inspect -f '{{.Config.Image}}' yaihub-node"); got != "ghcr.io/yaibest/yaihub-node:next" {
		t.Errorf("升级后的镜像是 %s", got)
	}
	upgrade("ghcr.io/yaibest/yaihub-node:broken", "NodeJobFailed")
	if got := sh(t, "node1", "docker inspect -f '{{.Config.Image}}' yaihub-node"); got != "ghcr.io/yaibest/yaihub-node:next" {
		t.Errorf("回退后的镜像是 %s", got)
	}
	if after := append(containers(t, "node1", "upgrade"), containers(t, "node2", "upgrade")...); !slices.Equal(before, after) {
		t.Errorf("引擎容器被重启了：%v → %v", before, after)
	}
}

// TestE2EBackupRestore：恢复到较早的备份后，备份之后才启动的副本不会被误停，推理不中断。
func TestE2EBackupRestore(t *testing.T) {
	a := deploy(t, "backup", 1, 1, "")
	const file = "/var/lib/yaihub-server/e2e-backup.tar.gz"
	compose(t, "exec", "-T", "server", "/yaihub", "backup", "-o", file)
	b := deploy(t, "later", 1, 1, "") // 备份里没有它
	later := append(containers(t, "node1", "later"), containers(t, "node2", "later")...)
	if len(later) != 1 {
		t.Fatalf("later 应该有 1 个容器：%v", later)
	}
	compose(t, "stop", "server")
	compose(t, "run", "--rm", "-T", "--no-deps", "server", "restore", "--force", file)
	a.during(func() {
		compose(t, "up", "-d", "--wait", "server")
		if err := login(); err != nil { // 恢复后原来的登录全部失效
			t.Fatal(err)
		}
		eventually(t, 60*time.Second, "两个节点重新连上", func() bool {
			var ns []api.Node
			code, body, err := call("GET", "/nodes", nil)
			return err == nil && code == 200 && json.Unmarshal(body, &ns) == nil && len(ns) == 2 && ns[0].State == api.NodeOnline && ns[1].State == api.NodeOnline
		})
		time.Sleep(10 * time.Second) // 给它犯错的时间
	})
	if now := append(containers(t, "node1", "later"), containers(t, "node2", "later")...); !slices.Equal(now, later) {
		t.Errorf("备份之后启动的副本被停掉了：%v → %v", later, now)
	}
	a.running(30 * time.Second)
	// 管理员确认后才清理没有归属的容器。
	for _, n := range []string{"node1", "node2"} {
		if code, body, err := call("POST", "/nodes/"+n+"/actions", api.NodeAction{Action: "clean_orphans"}); err != nil || code >= 300 {
			t.Logf("清理 %s：%d %s %v", n, code, body, err)
		}
	}
	eventually(t, 30*time.Second, "没有归属的容器清理掉", func() bool {
		return len(containers(t, "node1", "later"))+len(containers(t, "node2", "later")) == 0
	})
	_ = b
}

// TestE2EConsole：控制台随控制面一起提供。
func TestE2EConsole(t *testing.T) {
	resp, err := hc.Get(server + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("控制台没有提供：%d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

// TestE2ESecrets：引擎把凭据打印到日志里，平台的任何地方都不能出现明文；轮换后新启动的副本用新值。
func TestE2ESecrets(t *testing.T) {
	const leaked, v1, v2 = "sk-leaked-0123456789abcdef", "tok-first-0123456789", "tok-second-0123456789"
	ok(t, "PUT", "/secrets/e2e-leak", api.SecretInput{Type: api.SecretOpaque, Value: leaked}, nil)
	ok(t, "PUT", "/secrets/e2e-token", api.SecretInput{Type: api.SecretOpaque, Value: v1}, nil)
	good := deploy(t, "rotate", 1, 1, "envSecrets: { APP_TOKEN: e2e-token }")
	bad := &app{t: t, name: "leaky"}
	t.Cleanup(bad.remove)
	one := 1
	// 假引擎不认识 FAKE_FAIL 的值时，会把它原样打印出来并退出。
	ok(t, "POST", "/deployments", api.DeploymentInput{Name: "leaky", Replicas: &one, Spec: api.DeploymentSpec{Model: api.ModelRef{Source: api.SourceLocal, Id: "/data/models/demo"},
		Engine: "fake", EngineVersion: "v1", DrainTimeout: "1s", EnvSecrets: map[string]string{"FAKE_FAIL": "e2e-leak"}}}, nil)
	eventually(t, 90*time.Second, "副本失败并带上日志", func() bool {
		rs := bad.replicas()
		return len(rs) == 1 && len(rs[0].Diagnosis.Log) > 0
	})
	env := func() string {
		m := good.replicas()[0].Members[0]
		return sh(t, m.Node, "docker inspect -f '{{json .Config}}' "+m.ContainerId)
	}
	first := env()
	if !strings.Contains(first, v1) {
		t.Fatal("引擎没有拿到凭据的值")
	}
	key := ""
	for _, f := range strings.Split(first, "\"") {
		if k, ok := strings.CutPrefix(f, "--api-key="); ok {
			key = k
		}
	}
	if key == "" {
		t.Fatal("没有找到引擎密钥")
	}
	ok(t, "PUT", "/secrets/e2e-token", api.SecretInput{Type: api.SecretOpaque, Value: v2}, nil)
	if !strings.Contains(env(), v1) {
		t.Error("轮换凭据不应该重启正在运行的副本")
	}
	ok(t, "POST", "/deployments/rotate/actions", api.DeploymentAction{Action: "scale", Replicas: 0}, nil)
	eventually(t, 30*time.Second, "旧副本停掉", func() bool { return len(good.replicas()) == 0 })
	ok(t, "POST", "/deployments/rotate/actions", api.DeploymentAction{Action: "scale", Replicas: 1}, nil)
	eventually(t, 60*time.Second, "新副本使用新值", func() bool {
		rs := good.replicas()
		return len(rs) == 1 && rs[0].State == api.ReplicaRunning && rs[0].Members[0].ContainerId != "" && strings.Contains(env(), v2)
	})

	texts := map[string]string{
		"数据库":   compose(t, "exec", "-T", "postgres", "pg_dump", "-U", "yaihub", "yaihub"),
		"控制面日志": compose(t, "logs", "--no-log-prefix", "server"),
		"网关日志":  compose(t, "logs", "--no-log-prefix", "gateway"),
		"节点1日志": sh(t, "node1", "docker logs yaihub-node 2>&1"),
		"节点2日志": sh(t, "node2", "docker logs yaihub-node 2>&1"),
		"引擎日志":  logs(t, "leaky") + logs(t, "rotate"),
	}
	for _, p := range []string{"/settings", "/secrets", "/api-keys", "/events?limit=1000", "/audit-logs?limit=1000", "/nodes", "/nodes/node1", "/nodes/node2", "/deployments", "/services", "/models",
		"/deployments/leaky", "/deployments/leaky/replicas", "/deployments/leaky/revisions", "/deployments/rotate", "/deployments/rotate/replicas", "/deployments/rotate/revisions", "/nodes/node1/effective-config", "/overview"} {
		code, b, err := call("GET", p, nil)
		if err != nil || code != 200 {
			t.Errorf("GET %s：%d %v", p, code, err)
		}
		texts["接口 "+p] = string(b)
	}
	for where, text := range texts {
		for name, v := range map[string]string{"泄露测试凭据": leaked, "旧凭据": v1, "新凭据": v2, "引擎密钥": key} {
			if i := strings.Index(text, v); i >= 0 {
				t.Errorf("%s里出现了%s：…%s…", where, name, text[max(0, i-60):i])
			}
		}
	}
	if !strings.Contains(texts["引擎日志"], "FAKE_FAIL 不认识") {
		t.Errorf("没有读到引擎日志，扫描没有意义：%s", texts["引擎日志"])
	}
}

// logs 读部署的引擎日志。
func logs(t *testing.T, name string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "wss"+strings.TrimPrefix(server, "https")+"/api/v1/deployments/"+name+"/logs?tail=500", &websocket.DialOptions{HTTPClient: hc, Subprotocols: []string{"yaihub", "bearer." + token}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	var b strings.Builder
	for {
		_, m, err := c.Read(ctx)
		if err != nil {
			return b.String()
		}
		b.Write(m)
	}
}

// 连通性检查：由真实网关反向访问节点，结果和节点自己测的列在一起。
func TestE2EConnectivity(t *testing.T) { // 1A-L2
	start := time.Now()
	ok(t, "POST", "/nodes/node1/actions", api.NodeAction{Action: "connectivity"}, nil)
	var n api.Node
	eventually(t, 2*time.Minute, "检查完成", func() bool {
		ok(t, "GET", "/nodes/node1", nil, &n)
		return n.ConnectivityAt.After(start)
	})
	got := map[string]api.CheckResult{}
	for _, c := range n.Connectivity {
		got[c.Name] = c
	}
	for _, name := range []string{"网关 → 本节点", "控制面"} {
		if c := got[name]; !c.Ok || c.Target == "" || c.Value <= 0 {
			t.Errorf("%s：%+v", name, c)
		}
	}
	for _, name := range []string{"时间同步", "镜像仓库", "模型源 Hugging Face", "模型源 ModelScope", "同资源池的其他节点"} {
		if _, ok := got[name]; !ok {
			t.Errorf("没有检查 %s：%+v", name, n.Connectivity)
		}
	}
}

// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// 端到端测试：用 compose.yaml 起整套系统，节点代理和引擎都在 docker:dind 里。
//
//	make images && make e2e      # 主流程
//	make images && make faults   # 故障注入
//
// YAIHUB_E2E_KEEP=1 时测试完不清理环境，YAIHUB_E2E_REUSE=1 时直接用留下的环境，方便排查。
package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

const password = "yaihub-dev-1"

// 默认的项目名和端口；要和别的环境同时跑时用环境变量换开。
var (
	project     = env("YAIHUB_E2E_PROJECT", "yaihub-e2e")
	serverPort  = env("YAIHUB_E2E_SERVER_PORT", "28180")
	gatewayPort = env("YAIHUB_E2E_GATEWAY_PORT", "28100")
	subnet      = env("YAIHUB_E2E_SUBNET", "10.213.78")
	cards       = env("YAIHUB_E2E_CARDS", "4") // 每个节点模拟几张卡
	first       = "https://127.0.0.1:" + serverPort
	second      = "https://127.0.0.1:28181" // 只有高可用环境里有
	gateway     = "http://127.0.0.1:" + gatewayPort
)

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

var (
	server = first // 当前访问的控制面实例
	token  string
	hc     = &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} // 测试环境的自签名证书
)

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	if os.Getenv("YAIHUB_E2E_HA") != "" { // 叠加第二个控制面和数据库备库
		_ = os.Setenv("COMPOSE_FILE", "compose.yaml:compose.ha.yaml")
		_ = os.Setenv("SERVER2_PORT", "28181")
	}
	envs := append(os.Environ(), "PROJECT="+project, "SERVER_PORT="+serverPort, "GATEWAY_PORT="+gatewayPort, "SUBNET="+subnet, "GPUS="+cards)
	script := func(arg string) error {
		c := exec.Command("./env.sh", arg)
		c.Env = envs
		out, err := c.CombinedOutput()
		if err != nil {
			fmt.Fprintf(os.Stderr, "env.sh %s：%v\n%s\n", arg, err, out)
		}
		return err
	}
	if os.Getenv("YAIHUB_E2E_REUSE") != "" { // 直接用上一次留下的环境
		if err := login(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return m.Run()
	}
	_ = script("down") // 上一次没清理干净的环境
	if os.Getenv("YAIHUB_E2E_KEEP") == "" {
		defer func() { _ = script("down") }()
	}
	if script("up") != nil {
		return 1
	}
	if err := setup(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

func login() error {
	var r api.LoginResult
	if code, b, err := call("POST", "/login", map[string]string{"username": "admin", "password": password}); err != nil || code != 200 {
		return fmt.Errorf("登录失败：%d %s %w", code, b, err)
	} else if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	token = r.Token
	return nil
}

func setup() error {
	if err := login(); err != nil {
		return err
	}
	b, err := os.ReadFile("../fake-engine/engine.yaml")
	if err != nil {
		return err
	}
	if code, b, err := call("POST", "/engines/fake/versions", api.EngineVersionInput{Yaml: string(b)}); err != nil || code >= 300 {
		return fmt.Errorf("添加引擎失败：%d %s %w", code, b, err)
	}
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		var ns []api.Node
		if _, b, err := call("GET", "/nodes", nil); err == nil && json.Unmarshal(b, &ns) == nil && len(ns) == 2 &&
			!slices.ContainsFunc(ns, func(n api.Node) bool { return n.State != api.NodeOnline || strconv.Itoa(len(n.Devices)) != cards }) {
			return nil
		}
	}
	return fmt.Errorf("节点没有全部上线")
}

func call(method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, server+"/api/v1"+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

func ok(t *testing.T, method, path string, body, out any) {
	t.Helper()
	code, b, err := call(method, path, body)
	if err != nil || code >= 300 {
		t.Fatalf("%s %s：%d %s %v", method, path, code, b, err)
	}
	if out != nil {
		reflect.ValueOf(out).Elem().SetZero()
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s %s：%v", method, path, err)
		}
	}
}

func eventually(t *testing.T, d time.Duration, what string, f func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !f() {
		if time.Since(start) > d {
			t.Fatalf("%s 内没有等到：%s", d, what)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return time.Since(start)
}

// docker 执行本机的 docker 命令，只操作本项目的容器。
func docker(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func compose(t *testing.T, args ...string) string {
	t.Helper()
	c := exec.Command("docker", append([]string{"compose", "-p", project}, args...)...)
	c.Env = append(os.Environ(), "SERVER_PORT="+serverPort, "GATEWAY_PORT="+gatewayPort, "SUBNET="+subnet)
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("docker compose %v：%v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func trySh(node, script string) (string, error) {
	return docker("exec", project+"-"+node+"-1", "sh", "-c", script)
}

func sh(t *testing.T, node, script string) string {
	t.Helper()
	out, err := trySh(node, script)
	if err != nil {
		t.Fatalf("%s：%s：%v\n%s", node, script, err, out)
	}
	return out
}

// gpus 改写节点上假设备插件的配置，下一次采集立即生效。
func gpus(t *testing.T, node, extra string) {
	t.Helper()
	sh(t, node, `echo '{"vendor":"fake","count":`+cards+extra+`}' > /var/lib/yaihub/fake.tmp && mv /var/lib/yaihub/fake.tmp /var/lib/yaihub/fake.json`)
}

type app struct {
	t    *testing.T
	name string
	key  string
}

// deploy 用 YAML 部署一个模型和同名服务，等到可以经网关调用。测试结束时删除。
func deploy(t *testing.T, name string, replicas, tp int, extra string) *app {
	t.Helper()
	a := &app{t: t, name: name}
	t.Cleanup(a.remove)
	ok(t, "POST", "/apply", api.ApplyInput{Yaml: a.yaml(replicas, tp, extra)}, nil)
	var k api.ApiKeyCreated
	ok(t, "POST", "/api-keys", api.ApiKeyInput{Name: fmt.Sprintf("%s-%d", name, time.Now().UnixNano())}, &k)
	a.key = k.Key
	a.running(90 * time.Second)
	eventually(t, 15*time.Second, "可以经网关调用", func() bool { return a.chat() == nil })
	return a
}

func (a *app) yaml(replicas, tp int, extra string) string {
	return fmt.Sprintf(`kind: Deployment
name: %s
model: { source: local, id: /data/models/demo }
engine: fake
engineVersion: v1
replicas: %d
drainTimeout: 5s
resources: { layout: { tp: %d } }
%s
---
kind: Service
name: %s
targets: [{ deployment: %s, weight: 100 }]
`, a.name, replicas, tp, extra, a.name, a.name)
}

func (a *app) get() (d api.Deployment) {
	a.t.Helper()
	ok(a.t, "GET", "/deployments/"+a.name, nil, &d)
	return d
}

func (a *app) replicas() (rs []api.Replica) {
	a.t.Helper()
	ok(a.t, "GET", "/deployments/"+a.name+"/replicas", nil, &rs)
	return rs
}

func (a *app) running(d time.Duration) {
	a.t.Helper()
	end := time.Now().Add(d)
	for {
		x := a.get()
		if x.State == api.DepRunning && x.Ready == x.Replicas {
			return
		}
		if time.Now().After(end) {
			b, _ := json.MarshalIndent(a.replicas(), "", " ")
			a.t.Fatalf("%s 没有就绪：%s %s\n%s", a.name, x.State, x.Message, b)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (a *app) remove() {
	if a.t.Failed() {
		a.scene()
	}
	for i := range 150 {
		if i%20 == 0 { // 赶上切换时会失败，隔一会儿再提交一次
			_, _, _ = call("DELETE", "/services/"+a.name, nil)
			_, _, _ = call("DELETE", "/deployments/"+a.name, nil)
		}
		if code, _, _ := call("GET", "/deployments/"+a.name, nil); code == 404 {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	a.t.Errorf("%s 没有删掉", a.name)
	a.scene()
}

// scene 把现场写进测试日志。
func (a *app) scene() {
	b, _ := json.MarshalIndent(a.replicas(), "", " ")
	a.t.Logf("副本：\n%s", b)
	for _, n := range []string{"node1", "node2"} {
		out, _ := trySh(n, "docker ps -a --format '{{.Names}} {{.Status}}'; docker logs --tail 60 yaihub-node; free -m; "+
			"for c in $(docker ps -aq --filter label=yaihub.deployment="+a.name+"); do docker inspect -f '{{.Name}} 退出码 {{.State.ExitCode}}，内存不够被杀 {{.State.OOMKilled}}' $c; docker logs --tail 80 $c; done 2>&1")
		a.t.Logf("%s 现场：\n%s", n, out)
	}
	for _, c := range []string{"server", "server2"} {
		if out, err := docker("logs", "--tail", "60", project+"-"+c+"-1"); err == nil {
			a.t.Logf("%s 日志：\n%s", c, out)
		}
	}
}

// chat 发一个请求，返回值为空表示成功。
func (a *app) chat() error {
	return a.ask(`{"model":"` + a.name + `","messages":[{"role":"user","content":"hi"}]}`)
}

func (a *app) ask(body string) error {
	_, err := a.send(body)
	return err
}

// who 发一个请求，返回由哪个部署处理。
func (a *app) who() (string, error) {
	return a.send(`{"model":"` + a.name + `","messages":[{"role":"user","content":"hi"}]}`)
}

func (a *app) send(body string) (string, error) {
	req, _ := http.NewRequest("POST", gateway+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+a.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("%d %s", resp.StatusCode, b)
	}
	return resp.Header.Get("X-Yaihub-Target"), err
}

// during 在 f 执行期间持续发请求，返回总数；有一个失败就算测试失败。
func (a *app) during(f func()) {
	a.t.Helper()
	total, bad := a.traffic(f)
	if bad > 0 || total == 0 {
		a.t.Errorf("期间 %d/%d 个请求失败", bad, total)
	} else {
		a.t.Logf("期间 %d 个请求全部成功", total)
	}
}

func (a *app) traffic(f func()) (total, bad int64) {
	a.t.Helper()
	var n, e atomic.Int64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			n.Add(1)
			if err := a.chat(); err != nil && e.Add(1) <= 5 {
				a.t.Logf("%s 请求失败：%v", time.Now().Format("15:04:05.000"), err)
			}
		}
	}()
	defer func() { close(stop); <-done; total, bad = n.Load(), e.Load() }()
	f()
	return total, bad
}

// containers 返回节点上某个部署的引擎容器 ID。
func containers(t *testing.T, node, deployment string) []string {
	t.Helper()
	// Docker 刚重启时查询会失败，当作还没有容器。
	return strings.Fields(sh(t, node, "docker ps -q --no-trunc --filter label=yaihub.deployment="+deployment+" || true"))
}

func event(t *testing.T, reason string, since time.Time) bool {
	t.Helper()
	var es []api.Event
	ok(t, "GET", "/events?limit=500", nil, &es)
	return slices.ContainsFunc(es, func(e api.Event) bool { return e.Reason == reason && e.Time.After(since) })
}

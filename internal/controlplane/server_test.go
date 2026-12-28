// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/backup"
	"github.com/yaibest/yaihub/internal/gateway"
	"github.com/yaibest/yaihub/internal/testdb"
	"github.com/yaibest/yaihub/test/simnode"
)

const testPassword = "test-password-1"

// cluster 是一套真实的控制面和网关，加上模拟节点。
type cluster struct {
	t     testing.TB
	s     *Server
	dir   string
	addr  string
	admin *client
	gw    string
	extra func(*gateway.Config) // 启动网关前再改一改
}

type client struct {
	t     testing.TB
	base  string
	token string
	http  *http.Client
}

// setAside 占一个系统不会随手分给别人的端口：先放掉、过一会儿再监听，中间不会被测试里的连接拿走。
func setAside() (ln net.Listener, err error) {
	for range 100 {
		if ln, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", 12000+rand.N(8000))); err == nil {
			break
		}
	}
	return ln, err
}

func newCluster(t testing.TB, edit func(*Config)) *cluster {
	t.Helper()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if os.Getenv("YAIHUB_TEST_LOG") != "" {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &cluster{t: t, dir: t.TempDir(), addr: ln.Addr().String()}
	gln, err := setAside()
	if err != nil {
		t.Fatal(err)
	}
	c.gw = "http://" + gln.Addr().String()
	_ = gln.Close()
	cfg := Config{DataDir: c.dir, DatabaseURL: testdb.URL(t), PublicURL: "https://" + c.addr, GatewayURL: c.gw, Tick: 100 * time.Millisecond, ReconnectGrace: 2 * time.Second}
	if edit != nil {
		edit(&cfg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if c.s, err = New(ctx, cfg); err != nil {
		cancel()
		t.Fatal(err)
	}
	tc, err := c.s.tlsConfig()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.s.Serve(ctx, ln, tc) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		c.s.Close()
	})
	p, err := ResetPassword(ctx, c.s.db, AdminUser)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "成为主控制面", func() bool { return c.s.term() != nil })
	c.admin = c.login(AdminUser, p)
	return c
}

// program 给服务账号建一个令牌，返回用这个令牌的客户端。
func (c *cluster) program(name string) *client {
	c.t.Helper()
	var k api.ServiceTokenCreated
	c.admin.ok("POST", "/service-accounts/"+name+"/tokens", api.ServiceTokenInput{Days: 30}, &k)
	x := *c.admin
	x.token = k.Token
	return &x
}

// login 登录，并完成首次修改密码。
func (c *cluster) login(name, password string) *client {
	c.t.Helper()
	x := &client{t: c.t, base: "https://" + c.addr + "/api/v1", http: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}}
	var r api.LoginResult
	x.ok("POST", "/login", map[string]string{"username": name, "password": password}, &r)
	x.token = r.Token
	if r.MustChangePassword {
		if code, _ := x.do("GET", "/nodes", nil); code != http.StatusForbidden {
			c.t.Fatalf("没改密码就能访问其他接口：%d", code)
		}
		x.ok("POST", "/me/password", api.PasswordChange{OldPassword: password, NewPassword: testPassword}, nil)
	}
	return x
}

func (x *client) do(method, path string, body any) (int, []byte) {
	x.t.Helper()
	var rd io.Reader
	if raw, ok := body.([]byte); ok { // 原样上传的文件
		rd = bytes.NewReader(raw)
	} else if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, x.base+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if x.token != "" {
		req.Header.Set("Authorization", "Bearer "+x.token)
	}
	resp, err := x.http.Do(req)
	if err != nil {
		x.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (x *client) ok(method, path string, body, out any) {
	x.t.Helper()
	code, b := x.do(method, path, body)
	if code >= 300 {
		x.t.Fatalf("%s %s：%d %s", method, path, code, b)
	}
	if out != nil {
		reflect.ValueOf(out).Elem().SetZero() // 省略的字段不能留着上一次的值
		if err := json.Unmarshal(b, out); err != nil {
			x.t.Fatalf("%s %s：%v %s", method, path, err, b)
		}
	}
}

func (x *client) fails(want int, method, path string, body any) string {
	x.t.Helper()
	code, b := x.do(method, path, body)
	if code != want {
		x.t.Fatalf("%s %s：期望 %d，得到 %d %s", method, path, want, code, b)
	}
	return string(b)
}

func eventually(t testing.TB, d time.Duration, what string, fn func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for !fn() {
		if time.Now().After(end) {
			t.Fatalf("等了 %s 仍未满足：%s", d, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (c *cluster) startGateway() {
	c.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		cfg := gateway.Config{ID: "gw-1", Listen: strings.TrimPrefix(c.gw, "http://"), Server: "https://" + c.addr,
			CAFile: filepath.Join(c.dir, "gateway", "ca.crt"), TokenFile: filepath.Join(c.dir, "gateway", "token"), DataDir: c.t.TempDir(), OnListen: func(net.Addr) { close(ready) }}
		if c.extra != nil {
			c.extra(&cfg)
		}
		done <- gateway.Run(ctx, cfg)
	}()
	select {
	case <-ready:
	case err := <-done:
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			c.t.Error(err)
		}
	})
}

func (c *cluster) node(cfg simnode.Config) *simnode.Node {
	c.t.Helper()
	var tok api.NodeToken
	c.admin.ok("POST", "/node-tokens", nil, &tok)
	cfg.Server, cfg.Fingerprint, cfg.Token = c.addr, c.s.ca.Fingerprint(), tok.Token
	cfg.Heartbeat = min(3*time.Second, c.s.cfg.LostAfter*5/14) // 判失联的时间调短时，心跳按真实的比例跟着变密
	n, err := simnode.Join(context.Background(), cfg)
	if err != nil {
		c.t.Fatal(err)
	}
	n.Start()
	c.t.Cleanup(n.Kill)
	return n
}

// fakeEngine 注册假引擎。镜像地址指向连不上的仓库，摘要改由模拟节点解析，测试不联网。
func (c *cluster) fakeEngine() {
	c.t.Helper()
	b, err := os.ReadFile("../../test/fake-engine/engine.yaml")
	if err != nil {
		c.t.Fatal(err)
	}
	c.admin.ok("POST", "/engines/fake/versions", api.EngineVersionInput{Yaml: strings.Replace(string(b), "ghcr.io/yaibest/yaihub-fake-engine:dev", "127.0.0.1:1/fake-engine:v1", 1)}, nil)
}

func localSpec() api.DeploymentSpec {
	return api.DeploymentSpec{Model: api.ModelRef{Source: api.SourceLocal, Id: "/data/models/demo"}, Engine: "fake", EngineVersion: "v1", DrainTimeout: "3s"}
}

func ptr[T any](v T) *T { return &v }

func (c *cluster) deploy(name string, n int) {
	c.t.Helper()
	c.admin.ok("POST", "/deployments", api.DeploymentInput{Name: name, Replicas: ptr(n), Spec: localSpec()}, nil)
}

func (c *cluster) deployment(name string) (d api.Deployment) {
	c.t.Helper()
	c.admin.ok("GET", "/deployments/"+name, nil, &d)
	return d
}

func (c *cluster) replicas(name string) (rs []api.Replica) {
	c.t.Helper()
	c.admin.ok("GET", "/deployments/"+name+"/replicas", nil, &rs)
	return rs
}

func (c *cluster) waitState(name string, st api.DeploymentState) {
	c.t.Helper()
	end := time.Now().Add(15 * time.Second)
	for {
		d := c.deployment(name)
		if d.State == st {
			return
		}
		if time.Now().After(end) {
			c.t.Fatalf("部署 %s 是 %s（%s），等不到 %s；副本 %+v", name, d.State, d.Message, st, c.replicas(name))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (c *cluster) chat(key, model string) (int, string) {
	req, _ := http.NewRequest("POST", c.gw+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

const demoYAML = `kind: Deployment
name: demo
model: { source: local, id: /data/models/demo }
engine: fake
engineVersion: v1
replicas: 2
drainTimeout: 3s
resources: { layout: { tp: 2 } }
args: [--max-model-len=4096]
---
kind: Service
name: qwen
targets:
  - deployment: demo
    weight: 100
`

func TestEndToEnd(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	c.startGateway()
	a := c.admin
	a.ok("PUT", "/secrets/hf", api.SecretInput{Type: api.SecretToken, Value: "hf_supersecretvalue"}, nil)
	n := c.node(simnode.Config{Name: "gpu-01", Devices: 8, Engines: true, Metrics: true})
	eventually(t, 5*time.Second, "节点上线并上报 8 张卡", func() bool {
		var v api.Node
		a.ok("GET", "/nodes/gpu-01", nil, &v)
		return len(v.Devices) == 8 && v.State == api.NodeOnline
	})

	// 只看差异时不落库。
	var ar api.ApplyResult
	a.ok("POST", "/apply", api.ApplyInput{Yaml: demoYAML, DryRun: true}, &ar)
	if ar.Applied || len(ar.Items) != 2 || ar.Items[0].Action != "create" {
		t.Fatalf("差异不对：%+v", ar)
	}
	a.fails(http.StatusNotFound, "GET", "/deployments/demo", nil)
	a.ok("POST", "/apply", api.ApplyInput{Yaml: demoYAML}, &ar)
	c.waitState("demo", api.DepRunning)

	// 预览的命令与实际规格一致。
	var pv api.DeploymentPreview
	a.ok("POST", "/deployments/preview", api.DeploymentInput{Name: "other", Replicas: ptr(1), Spec: localSpec()}, &pv)
	if len(pv.Placements) != 1 || !strings.Contains(pv.Command, "docker run") || !strings.Contains(pv.Command, "/data/models/demo") {
		t.Fatalf("预览不对：%+v", pv)
	}

	// 通过网关调用。
	var key api.ApiKeyCreated
	a.ok("POST", "/api-keys", api.ApiKeyInput{Name: "app", Services: []string{"qwen"}}, &key)
	eventually(t, 5*time.Second, "网关可以调用", func() bool { code, _ := c.chat(key.Key, "qwen"); return code == 200 })
	if code, _ := c.chat("wrong", "qwen"); code != 401 {
		t.Fatalf("错误密钥返回 %d", code)
	}

	// 同一份 YAML 再提交一次：没有变化，不产生新修订。
	a.ok("POST", "/apply", api.ApplyInput{Yaml: demoYAML}, &ar)
	for _, i := range ar.Items {
		if i.Action != "unchanged" {
			t.Fatalf("重复提交产生了变化：%+v", i)
		}
	}

	// 滚动更新期间持续有请求，不能出错。
	var bad, total atomic.Int64
	stop := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			select {
			case <-stop:
				return
			default:
			}
			code, body := c.chat(key.Key, "qwen")
			total.Add(1)
			if code != 200 {
				bad.Add(1)
				t.Logf("更新期间请求失败：%d %s", code, body)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	before := map[string]bool{}
	for _, r := range c.replicas("demo") {
		before[r.Id] = true
	}
	a.ok("POST", "/apply", api.ApplyInput{Yaml: strings.Replace(demoYAML, "4096", "8192", 1)}, &ar)
	if !ar.Items[0].RollsOut || len(ar.Items[0].Changes) == 0 {
		t.Fatalf("应该提示会滚动更新：%+v", ar.Items[0])
	}
	eventually(t, 15*time.Second, "更新完成", func() bool {
		d := c.deployment("demo")
		rs := c.replicas("demo")
		return d.State == api.DepRunning && d.Revision == 2 && len(rs) == 2 && !slices.ContainsFunc(rs, func(r api.Replica) bool { return before[r.Id] || r.Revision != 2 })
	})
	close(stop)
	<-finished
	if bad.Load() > 0 || total.Load() == 0 {
		t.Fatalf("滚动更新期间 %d/%d 个请求失败", bad.Load(), total.Load())
	}

	// 回滚：切回修订 1，走同样的滚动更新。
	a.ok("POST", "/deployments/demo/actions", api.DeploymentAction{Action: "rollback", Revision: 1}, nil)
	eventually(t, 15*time.Second, "回滚完成", func() bool {
		d := c.deployment("demo")
		return d.State == api.DepRunning && d.Revision == 1 && !slices.ContainsFunc(c.replicas("demo"), func(r api.Replica) bool { return r.Revision != 1 })
	})

	// 指标、用量、总览。
	eventually(t, 10*time.Second, "用量入库", func() bool {
		var us []api.UsageRow
		a.ok("GET", "/usage?service=qwen", nil, &us)
		return len(us) > 0 && us[0].KeyName == "app" && us[0].Requests > 0 && us[0].OutputTokens > 0
	})
	eventually(t, 10*time.Second, "指标可查", func() bool {
		var ms []api.MetricSeries
		a.ok("GET", "/nodes/gpu-01/metrics", nil, &ms)
		return slices.ContainsFunc(ms, func(m api.MetricSeries) bool { return m.Name == "device_utilization" && len(m.Points) > 0 })
	})
	var ov api.Overview
	a.ok("GET", "/overview", nil, &ov)
	if ov.Devices != 8 || ov.Nodes["online"] != 1 {
		t.Fatalf("总览不对：%+v", ov)
	}

	// 日志。
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "wss://"+c.addr+"/api/v1/deployments/demo/logs?tail=10", &websocket.DialOptions{HTTPClient: a.http, Subprotocols: []string{"yaihub", "bearer." + a.token}})
	if err != nil {
		t.Fatal(err)
	}
	_, msg, err := ws.Read(ctx)
	if err != nil || !strings.Contains(string(msg), "模拟日志") {
		t.Fatalf("日志不对：%s %v", msg, err)
	}
	_ = ws.CloseNow()

	// 审计：每次修改都有记录，且不能改、不能删。
	var logs []api.AuditLog
	a.ok("GET", "/audit-logs?limit=500", nil, &logs)
	if !slices.ContainsFunc(logs, func(l api.AuditLog) bool { return l.Action == "POST /apply" && l.Actor == AdminUser && l.Status == 200 }) {
		t.Fatalf("没有审计记录：%+v", logs)
	}
	// 分页：每页接得上，总数在响应头里；筛选条件同样作用于总数。
	page := func(query string) (ids []int64, count int) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, "GET", "https://"+c.addr+"/api/v1/audit-logs?"+query, nil)
		req.Header.Set("Authorization", "Bearer "+a.token)
		res, err := a.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var got []api.AuditLog
		if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		for _, l := range got {
			ids = append(ids, l.Id)
		}
		count, _ = strconv.Atoi(res.Header.Get("X-Total-Count"))
		return ids, count
	}
	all, logTotal := page("limit=500")
	if logTotal != len(all) || logTotal < 4 {
		t.Fatalf("总数不对：%d，实际 %d", logTotal, len(all))
	}
	first, n1 := page("limit=2")
	second, n2 := page("limit=2&offset=2")
	if !slices.Equal(append(first, second...), all[:4]) || n1 != logTotal || n2 != logTotal {
		t.Fatalf("分页不对：%v %v，总数 %d %d", first, second, n1, n2)
	}
	if ids, n := page("limit=2&offset=100000"); len(ids) != 0 || n != logTotal {
		t.Fatalf("超出范围的页：%v，总数 %d", ids, n)
	}
	if ids, n := page("actor=nobody"); len(ids) != 0 || n != 0 {
		t.Fatalf("筛选后的总数：%v，%d", ids, n)
	}
	for _, q := range []string{`DELETE FROM audit_logs`, `UPDATE audit_logs SET actor='x'`} {
		if _, err := c.s.db.Exec(ctx, q); err == nil {
			t.Fatalf("审计日志可以被修改：%s", q)
		}
	}

	// 删除：服务还在用时拒绝。
	a.fails(http.StatusConflict, "DELETE", "/deployments/demo", nil)
	a.ok("DELETE", "/services/qwen", nil, nil)
	a.ok("DELETE", "/deployments/demo", nil, nil)
	eventually(t, 15*time.Second, "部署删除，容器停掉", func() bool {
		code, _ := a.do("GET", "/deployments/demo", nil)
		return code == 404 && len(n.Members()) == 0
	})
	c.noLeaks("hf_supersecretvalue", key.Key, c.s.gatewayToken)
}

// noLeaks 扫描整个数据库和主要接口，凭据的明文不能出现。
func (c *cluster) noLeaks(secrets ...string) {
	c.t.Helper()
	ctx := context.Background()
	rows, err := c.s.db.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname='public'`)
	if err != nil {
		c.t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		tables = append(tables, n)
	}
	rows.Close()
	check := func(where, text string) {
		for _, s := range secrets {
			if strings.Contains(text, s) {
				c.t.Errorf("%s 里出现了凭据明文 %s…", where, s[:6])
			}
		}
	}
	for _, n := range tables {
		var dump string
		if err := c.s.db.QueryRow(ctx, `SELECT coalesce(string_agg(x::text, E'\n'),'') FROM "`+n+`" x`).Scan(&dump); err != nil {
			c.t.Fatal(err)
		}
		check("表 "+n, dump)
	}
	for _, p := range []string{"/settings", "/secrets", "/api-keys", "/events?limit=1000", "/audit-logs?limit=1000", "/nodes", "/deployments", "/services"} {
		_, b := c.admin.do("GET", p, nil)
		check(p, string(b))
	}
}

var opRe = regexp.MustCompile(`(?m)^  (/\S*):$|^    (get|post|put|delete):`)

// TestPermissions 逐个接口核对：都声明了权限；没登录 401；角色不够 403。
// Prometheus 用抓取指标的令牌做服务发现，不用人的账号；这个令牌不能访问别的接口。
func TestPrometheusDiscovery(t *testing.T) {
	t.Parallel()
	c := newCluster(t, func(cfg *Config) { cfg.MetricsListen = "127.0.0.1:0" })
	c.node(simnode.Config{Name: "gpu-01", Devices: 1})
	c.gatewayAt("gw-1", c.addr)
	b, err := os.ReadFile(filepath.Join(c.dir, "metrics.token"))
	if err != nil {
		t.Fatal(err)
	}
	p := *c.admin
	p.token = strings.TrimSpace(string(b))
	at := map[string]string{} // 节点、网关、控制面各一个
	eventually(t, 5*time.Second, "列出节点、网关、控制面的指标地址", func() bool {
		var ts []api.PrometheusTarget
		p.ok("GET", "/prometheus/targets", nil, &ts)
		clear(at)
		for _, x := range ts {
			for k, v := range x.Labels {
				at[k+"="+v] = strings.Join(x.Targets, ",")
			}
		}
		return len(ts) == 3 && at["node=gpu-01"] == "127.0.0.1:19091" && at["gateway=gw-1"] != "" && at["server=127.0.0.1"] != ""
	})
	scrape := func(address, token string) (int, string) {
		req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://"+address+"/metrics", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	c.admin.ok("PUT", "/settings", func() (g api.GlobalSettings) { // 2-K3：积压要看得出是 0
		c.admin.ok("GET", "/settings", nil, &g)
		g.Channels = []api.Channel{{Name: "ops", Type: api.ChannelWebhook, Url: "http://127.0.0.1:1"}}
		g.LogSinks = []api.LogSink{{Name: "loki", Type: api.SinkLoki, Address: "http://127.0.0.1:1", Requests: true}}
		return g
	}(), nil)
	if _, out := scrape(at["server=127.0.0.1"], p.token); strings.Contains(out, "\nyaihub_server_backup_timestamp_seconds") {
		t.Error("从来没有备份过时，不该有备份时间")
	}
	if err := backup.Done(t.Context(), c.s.db); err != nil {
		t.Fatal(err)
	}
	for who, want := range map[string][]string{
		"gateway=gw-1":     {"yaihub_gateway_connected 1", "yaihub_gateway_snapshot_timestamp_seconds 1", "yaihub_gateway_waiting_requests 0", "go_goroutines "},
		"server=127.0.0.1": {"yaihub_server_leader 1", "yaihub_server_database_up 1", "yaihub_server_database_seconds ", "yaihub_server_snapshot_timestamp_seconds 1", `yaihub_server_node_online{node="gpu-01"} 1`, "yaihub_server_gateways_online 1", `yaihub_server_push_backlog{channel="ops"} 0`, `yaihub_server_ship_backlog{sink="loki",stream="requests"} 0`, "yaihub_server_reconcile_seconds_count ", "yaihub_server_backup_timestamp_seconds 1", `yaihub_server_certificate_expiry_timestamp_seconds{certificate="ca"} `, "go_goroutines "},
	} {
		if code, _ := scrape(at[who], "ym-wrong"); code != http.StatusUnauthorized {
			t.Errorf("%s：令牌不对应当拒绝，得到 %d", who, code)
		}
		eventually(t, 10*time.Second, who+" 的指标都有", func() bool {
			_, out := scrape(at[who], p.token)
			for _, x := range want {
				if !strings.Contains(out, "\n"+x) {
					return false
				}
			}
			return true
		})
	}
	if code, b := p.do("GET", "/nodes", nil); code != http.StatusUnauthorized {
		t.Errorf("指标令牌不应当能访问别的接口：%d %s", code, b)
	}
	p.token = "ym-wrong"
	if code, b := p.do("GET", "/prometheus/targets", nil); code != http.StatusUnauthorized {
		t.Errorf("令牌不对应当拒绝：%d %s", code, b)
	}
}

func TestPermissions(t *testing.T) {
	t.Parallel()
	spec, err := os.ReadFile("../../api/openapi/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	paths := string(spec[:bytes.Index(spec, []byte("\ncomponents:"))])
	var ops, tried []string
	path := ""
	for _, m := range opRe.FindAllStringSubmatch(paths, -1) {
		if m[1] != "" {
			path = m[1]
		} else {
			ops = append(ops, strings.ToUpper(m[2])+" "+path)
		}
	}
	if len(ops) < 60 {
		t.Fatalf("只解析出 %d 个接口", len(ops))
	}
	c := newCluster(t, nil)
	type caller struct {
		*client
		who     string
		role    api.Role
		manages bool // 是项目管理员
	}
	users := []caller{{c.admin, "管理员", api.RoleAdmin, false}}
	for _, r := range []api.Role{api.RoleOperator, api.RoleViewer, api.RoleUser} {
		for _, manages := range []bool{false, true} { // 2-L1
			name := fmt.Sprintf("%s-%t", r, manages)
			c.admin.ok("POST", "/users", api.UserInput{Name: name, Role: r, Password: "initial-password"}, nil)
			c.admin.ok("PUT", "/projects/default/members/"+name, api.ProjectMemberInput{Admin: manages}, nil)
			users = append(users, caller{c.login(name, "initial-password"), name, r, manages})
		}
		if r == api.RoleUser {
			continue // 服务账号没有这个角色
		}
		in := api.ServiceAccountInput{Name: "admin-" + string(r), Role: r, Projects: []string{defaultProject}, AdminProjects: []string{defaultProject}}
		c.admin.ok("POST", "/service-accounts", in, nil)
		users = append(users, caller{c.program(in.Name), "服务账号 " + in.Name, r, true})
		for scope, in := range map[string]api.ServiceAccountInput{"一个项目": {Projects: []string{defaultProject}}, "全部项目": {AllProjects: true}} { // 2-K5
			in.Name, in.Role = fmt.Sprintf("ci-%s-%t", r, in.AllProjects), r
			c.admin.ok("POST", "/service-accounts", in, nil)
			users = append(users, caller{c.program(in.Name), "服务账号 " + string(r) + " " + scope, r, false})
		}
	}
	anon := *c.admin
	anon.token = ""
	param := regexp.MustCompile(`\{[^}]+\}`)
	for _, op := range ops {
		need, ok := permissions[op]
		if !ok {
			t.Errorf("%s 没有声明权限", op)
			continue
		}
		if need == "" || op == "POST /logout" || op == "GET /deployments/{name}/logs" || op == "GET /deployments/{name}/revisions/diff" || op == "POST /nodes/{name}/actions" { // 参数不对时先返回 400；节点操作按具体动作判断
			continue
		}
		tried = append(tried, op)
		method, p, _ := strings.Cut(op, " ")
		p = param.ReplaceAllString(p, "none")
		if code, _ := anon.do(method, p, map[string]any{}); code != 401 {
			t.Errorf("%s：没登录得到 %d", op, code)
		}
		for _, x := range users {
			code, b := x.do(method, p, map[string]any{})
			if denied := code == 403 && strings.Contains(string(b), "需要“"); denied == (allowed(x.role, need) || x.manages && projectAdminCan[op]) {
				t.Errorf("%s：%s 得到 %d %s，需要的角色是 %s", op, x.who, code, b, need)
			}
			if code >= 500 {
				t.Errorf("%s：空请求导致 %d %s", op, code, b)
			}
		}
	}
	// 每个修改接口都要留下审计记录，被拒绝的也要。
	rows, err := c.s.db.Query(context.Background(), `SELECT DISTINCT action FROM audit_logs`)
	if err != nil {
		t.Fatal(err)
	}
	logged, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range tried {
		if !strings.HasPrefix(op, "GET ") && !slices.Contains(logged, op) {
			t.Errorf("%s 没有审计记录", op)
		}
	}
	for op := range permissions {
		if op != "/playground/" && !slices.Contains(ops, op) {
			t.Errorf("权限表里的 %s 不在接口规范里", op)
		}
	}
}

func TestJoinRules(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	n := c.node(simnode.Config{Name: "gpu-01", Devices: 1})
	eventually(t, 5*time.Second, "上线", func() bool { // 收到清单时，数据库里的状态可能还没改成在线
		var v api.Node
		c.admin.ok("GET", "/nodes/gpu-01", nil, &v)
		return n.Manifest() != nil && v.State == api.NodeOnline
	})
	join := func(name, token, fp string) error {
		_, err := simnode.Join(context.Background(), simnode.Config{Server: c.addr, Fingerprint: fp, Token: token, Name: name})
		return err
	}
	fp := c.s.ca.Fingerprint()
	tok := func() string {
		var x api.NodeToken
		c.admin.ok("POST", "/node-tokens", nil, &x)
		return x.Token
	}
	want := func(err error, text string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), text) {
			t.Errorf("期望包含“%s”，得到 %v", text, err)
		}
	}
	want(join("gpu-02", "yn-wrong", fp), "不正确")
	want(join("gpu-02", tok(), strings.Repeat("0", 64)), "指纹")
	want(join("gpu-01", tok(), fp), "在线节点")
	used := tok()
	if err := join("gpu-02", used, fp); err != nil {
		t.Fatal(err)
	}
	want(join("gpu-03", used, fp), "已经用过")
	old := tok()
	if _, err := c.s.db.Exec(context.Background(), `UPDATE node_tokens SET expires_at=now()-interval '1 minute' WHERE used_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	want(join("gpu-04", old, fp), "过期")

	// 加入时指定的端口区间写进节点配置；写错时不加入，令牌也不作废。
	ports := func(tok, r, d string) error {
		_, err := simnode.Join(context.Background(), simnode.Config{Server: c.addr, Fingerprint: fp, Token: tok, Name: "gpu-05", ReplicaPorts: r, DistPorts: d})
		return err
	}
	x := tok()
	want(ports(x, "21000", ""), "replicaPorts")
	if err := ports(x, "21000-22999", "23000-25999"); err != nil {
		t.Fatal(err)
	}
	var v api.Node
	c.admin.ok("GET", "/nodes/gpu-05", nil, &v)
	if v.Settings.ReplicaPorts != "21000-22999" || v.Settings.DistPorts != "23000-25999" {
		t.Errorf("节点配置里的端口区间：%+v", v.Settings)
	}

	// 移除后证书立即作废，连接断开，不能再连上。
	c.admin.ok("DELETE", "/nodes/gpu-01", nil, nil)
	eventually(t, 5*time.Second, "连接断开", func() bool { return c.s.nodes.conn("gpu-01") == nil })
	time.Sleep(500 * time.Millisecond)
	if c.s.nodes.conn("gpu-01") != nil {
		t.Fatal("移除后还能连接")
	}
}

// 平台外占用从节点上报到调度：先等第一次上报，再避开被占的卡。
func TestOtherMemory(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	c.node(simnode.Config{Name: "gpu-01", Devices: 2, Engines: true, Metrics: true, OtherMemory: map[int]int64{0: 20 << 30}})
	c.admin.ok("POST", "/apply", api.ApplyInput{Yaml: "kind: Deployment\nname: demo\nmodel: { source: local, id: /data/x }\nengine: fake\nengineVersion: v1\nresources: { devices: 1 }\n"}, nil)
	eventually(t, 20*time.Second, "副本运行", func() bool {
		var rs []api.Replica
		c.admin.ok("GET", "/deployments/demo/replicas", nil, &rs)
		return len(rs) == 1 && rs[0].State == api.ReplicaRunning
	})
	var v api.Node
	c.admin.ok("GET", "/nodes/gpu-01", nil, &v)
	if v.Devices[0].OtherMemoryBytes != 20<<30 || v.Devices[0].Deployment != "" || v.Devices[1].Deployment != "demo" {
		t.Errorf("应避开被占的卡：%+v", v.Devices)
	}
	if v.Devices[0].Utilization == nil {
		t.Error("空闲的卡利用率是 0，不能当成没有数据")
	}
}

func TestNodeLossMigratesReplicas(t *testing.T) {
	t.Parallel()
	c := newCluster(t, func(x *Config) { x.LostAfter = 2 * time.Second })
	c.fakeEngine()
	c.startGateway()
	a := c.admin
	var g api.GlobalSettings
	a.ok("GET", "/settings", nil, &g)
	g.MigrateAfterSeconds = 2
	a.ok("PUT", "/settings", g, nil)
	nodes := map[string]*simnode.Node{}
	for _, name := range []string{"gpu-01", "gpu-02", "gpu-03"} {
		nodes[name] = c.node(simnode.Config{Name: name, Devices: 2, Engines: true})
	}
	eventually(t, 5*time.Second, "三台节点上线", func() bool { return len(c.s.nodes.online()) == 3 })
	spec := localSpec()
	spec.Resources.Devices = 2
	a.ok("POST", "/deployments", api.DeploymentInput{Name: "demo", Replicas: ptr(2), Spec: spec}, nil)
	c.waitState("demo", api.DepRunning)
	a.ok("POST", "/services", api.ServiceInput{Name: "svc", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "demo", Weight: 100}}}}, nil)
	var key api.ApiKeyCreated
	a.ok("POST", "/api-keys", api.ApiKeyInput{Name: "k"}, &key)
	eventually(t, 5*time.Second, "可以调用", func() bool { code, _ := c.chat(key.Key, "svc"); return code == 200 })
	dead := c.replicas("demo")[0].Members[0].Node
	nodes[dead].Kill()
	time.Sleep(200 * time.Millisecond) // 让网关发现空闲连接已断开；正好在断开的瞬间发出的请求可能已执行，按设计不重发
	// 引擎已经没了：网关自己换到另一个副本，调用方看不到错误。
	for range 20 {
		if code, b := c.chat(key.Key, "svc"); code != 200 {
			t.Fatalf("节点断电后请求失败：%d %s", code, b)
		}
	}
	eventually(t, 15*time.Second, "副本迁到别的节点", func() bool {
		rs := c.replicas("demo")
		up := 0
		for _, r := range rs {
			if r.State == api.ReplicaRunning && r.Members[0].Node != dead {
				up++
			}
		}
		return up == 2
	})
	var es []api.Event
	a.ok("GET", "/events?limit=200", nil, &es)
	if !slices.ContainsFunc(es, func(e api.Event) bool { return e.Object == nodeObj(dead) && e.Level == api.LevelSerious }) {
		t.Fatalf("没有节点失联事件：%+v", es)
	}
}

func TestFailureShowsDiagnosisAndKeepsOldReplicas(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	n := c.node(simnode.Config{Name: "gpu-01", Devices: 4})
	c.deploy("demo", 1)
	c.waitState("demo", api.DepRunning)
	old := c.replicas("demo")[0].Id
	n.Fail("demo", &api.Diagnosis{Code: "oom", Title: "显存不足", Advice: "增加卡数", Suggestion: api.Suggestion{Label: "把卡数翻倍", DevicesFactor: 2}, Log: []string{"CUDA out of memory"}})
	d := c.deployment("demo")
	spec := d.Spec
	spec.Args = []string{"--max-model-len=99999"}
	c.admin.ok("PUT", "/deployments/demo", api.DeploymentInput{Name: "demo", Version: d.Version, Spec: spec}, nil)
	eventually(t, 10*time.Second, "新修订失败并给出诊断", func() bool {
		return slices.ContainsFunc(c.replicas("demo"), func(r api.Replica) bool {
			return r.Revision == 2 && r.State == api.ReplicaFailed && r.Diagnosis.Code == "oom" && r.Diagnosis.Suggestion.DevicesFactor == 2
		})
	})
	if !slices.ContainsFunc(c.replicas("demo"), func(r api.Replica) bool { return r.Id == old && r.State == api.ReplicaRunning }) {
		t.Fatal("新修订失败时旧副本被停掉了")
	}
	if d := c.deployment("demo"); d.Ready != 1 || d.Rollout.Blocked == "" {
		t.Fatalf("应该停下更新并说明原因：%+v", d)
	}
	n.Fail("demo", nil)
	c.admin.ok("POST", "/deployments/demo/actions", api.DeploymentAction{Action: "rollback", Revision: 1}, nil)
	c.waitState("demo", api.DepRunning)
	if !slices.ContainsFunc(c.replicas("demo"), func(r api.Replica) bool { return r.Id == old }) {
		t.Fatal("回滚到仍在运行的修订时，不应该重启旧副本")
	}
}

func TestOptimisticLock(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	c.deploy("demo", 0)
	d := c.deployment("demo")
	in := api.DeploymentInput{Name: "demo", Version: d.Version, Replicas: ptr(0), Spec: d.Spec}
	in.Spec.Args = []string{"--a=1"}
	c.admin.ok("PUT", "/deployments/demo", in, nil)
	in.Spec.Args = []string{"--b=1"}
	c.admin.fails(http.StatusConflict, "PUT", "/deployments/demo", in)
}

func TestDrainAndMaintenance(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	n1 := c.node(simnode.Config{Name: "gpu-01", Devices: 1})
	eventually(t, 5*time.Second, "上线", func() bool { return n1.Manifest() != nil })
	c.deploy("demo", 1)
	c.waitState("demo", api.DepRunning)
	a.fails(http.StatusConflict, "DELETE", "/nodes/gpu-01", nil)
	n2 := c.node(simnode.Config{Name: "gpu-02", Devices: 1})
	eventually(t, 5*time.Second, "上线", func() bool { return n2.Manifest() != nil })
	a.ok("POST", "/nodes/gpu-01/actions", api.NodeAction{Action: "drain"}, nil)
	eventually(t, 15*time.Second, "排空完成", func() bool {
		var v api.Node
		a.ok("GET", "/nodes/gpu-01", nil, &v)
		return v.Drained && len(n1.Members()) == 0 && c.deployment("demo").State == api.DepRunning
	})
	a.ok("DELETE", "/nodes/gpu-01", nil, nil)
	a.fails(http.StatusConflict, "POST", "/nodes/gpu-02/actions", api.NodeAction{Action: "maintenance"})
	a.ok("POST", "/deployments/demo/actions", api.DeploymentAction{Action: "scale", Replicas: 0}, nil)
	eventually(t, 5*time.Second, "缩到 0", func() bool { return len(n2.Members()) == 0 })
	a.ok("POST", "/nodes/gpu-02/actions", api.NodeAction{Action: "maintenance"}, nil)
	eventually(t, 5*time.Second, "清单标记维护", func() bool { return n2.Manifest().Maintenance })
	a.ok("POST", "/deployments/demo/actions", api.DeploymentAction{Action: "scale", Replicas: 1}, nil)
	c.waitState("demo", api.DepWaiting)
	a.ok("POST", "/nodes/gpu-02/actions", api.NodeAction{Action: "resume"}, nil)
	a.ok("POST", "/nodes/gpu-02/actions", api.NodeAction{Action: "uncordon"}, nil)
	c.waitState("demo", api.DepRunning)
}

func TestDeviceFault(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	n := c.node(simnode.Config{Name: "gpu-01", Devices: 2})
	c.deploy("demo", 1)
	c.waitState("demo", api.DepRunning)
	var v api.Node
	c.admin.ok("GET", "/nodes/gpu-01", nil, &v)
	i := slices.IndexFunc(v.Devices, func(d api.Device) bool { return d.Replica != "" })
	n.SetDevice(i, api.DeviceFaulty, "Xid 79")
	eventually(t, 15*time.Second, "换到另一张卡", func() bool {
		rs := c.replicas("demo")
		return len(rs) == 1 && rs[0].State == api.ReplicaRunning && rs[0].Members[0].Devices[0] == v.Devices[1-i].Uuid
	})
	n.SetDevice(i, api.DeviceHealthy, "")
	time.Sleep(300 * time.Millisecond)
	c.admin.ok("GET", "/nodes/gpu-01", nil, &v)
	if !v.Devices[i].ManualFault {
		t.Fatal("故障标记被自动清除了")
	}
	c.admin.ok("POST", "/nodes/gpu-01/devices/"+v.Devices[i].Uuid+"/actions", api.DeviceAction{Action: "recover"}, nil)
	c.admin.ok("GET", "/nodes/gpu-01", nil, &v)
	if v.Devices[i].ManualFault {
		t.Fatal("手动恢复没有生效")
	}
}

func TestNearLimitAndWebhook(t *testing.T) {
	t.Parallel()
	got := make(chan string, 64)
	hook := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer hook" {
			w.WriteHeader(401)
			return
		}
		got <- string(b)
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = hook.Serve(ln) }()
	defer func() { _ = hook.Close() }()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	a.ok("PUT", "/secrets/hook", api.SecretInput{Type: api.SecretOpaque, Value: "Bearer hook"}, nil)
	var g api.GlobalSettings
	a.ok("GET", "/settings", nil, &g)
	g.Channels = []api.Channel{{Name: "hook", Type: api.ChannelWebhook, Url: "http://" + ln.Addr().String(), MinLevel: api.LevelWarn, HeaderSecret: "hook"}}
	a.ok("PUT", "/settings", g, nil)
	c.node(simnode.Config{Name: "gpu-01", Devices: 1})
	c.deploy("demo", 1)
	c.waitState("demo", api.DepRunning)
	id := c.replicas("demo")[0].Id
	// 直接写入两分钟的历史样本，不等真实时间。
	now := time.Now()
	for i := 120; i >= 0; i -= 5 {
		c.s.metrics.ingest("gpu-01", waitingSample(id, now.Add(-time.Duration(i)*time.Second), 3))
	}
	eventually(t, 10*time.Second, "标记接近上限", func() bool { return c.deployment("demo").NearLimit })
	for deadline := time.After(10 * time.Second); ; {
		select {
		case b := <-got:
			if strings.Contains(b, "NearLimit") {
				return
			}
		case <-deadline:
			t.Fatal("没有收到推送")
		}
	}
}

func TestModelDownloadStagger(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	hub := fakeHub(t)
	c.fakeEngine()
	a := c.admin
	var g api.GlobalSettings
	a.ok("GET", "/settings", nil, &g)
	g.Env.Huggingface.Endpoint = hub
	a.ok("PUT", "/settings", g, nil)
	var nodes []*simnode.Node
	for i := range 4 {
		nodes = append(nodes, c.node(simnode.Config{Name: fmt.Sprintf("gpu-%02d", i+1), Devices: 1, Download: time.Second}))
	}
	eventually(t, 5*time.Second, "上线", func() bool { return len(c.s.nodes.online()) == 4 })
	spec := localSpec()
	spec.Model = api.ModelRef{Source: api.SourceHuggingFace, Id: "org/demo"}
	a.ok("POST", "/deployments", api.DeploymentInput{Name: "demo", Replicas: ptr(4), Spec: spec}, nil)
	if r := c.deployment("demo").Spec.Model.Revision; r != "" && r != "main" {
		t.Fatalf("返回给用户的规格应该是用户写的，得到修订 %q", r)
	}
	most := 0
	eventually(t, 15*time.Second, "全部就绪", func() bool {
		var ms []api.ModelVersion
		a.ok("GET", "/models", nil, &ms)
		n := 0
		for _, m := range ms {
			if m.Revision != strings.Repeat("a", 40) {
				t.Fatalf("模型版本没有固定：%+v", m)
			}
			for _, e := range m.Caches {
				if e.State == api.CacheDownloading {
					n++
				}
			}
		}
		most = max(most, n)
		return c.deployment("demo").State == api.DepRunning
	})
	if most > 2 {
		t.Fatalf("同一模型同时有 %d 台在下载，默认上限是 2", most)
	}
	_ = nodes
}

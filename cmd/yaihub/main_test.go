// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/gateway"
	"github.com/yaibest/yaihub/internal/testdb"
	"github.com/yaibest/yaihub/test/simnode"
)

// cli 运行一条命令，返回标准输出。
func cli(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, stdin = w, bufio.NewReader(strings.NewReader(input))
	out := make(chan string)
	go func() { b, _ := io.ReadAll(r); out <- string(b) }()
	err = dispatch(context.Background(), args)
	_ = w.Close()
	os.Stdout = old
	return <-out, err
}

func must(t *testing.T, input string, args ...string) string {
	t.Helper()
	out, err := cli(t, input, args...)
	if err != nil {
		t.Fatalf("yaihub %s：%v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

// start 用命令行启动控制面，返回停止函数。
func start(t *testing.T, addr, db, dir string) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- dispatch(ctx, []string{"server", "--listen", addr, "--public-url", "https://" + addr, "--database", db, "--data", dir})
	}()
	// 端口打开后还要一小会儿才选出主控制面，在那之前管理接口返回 503。
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	for begin := time.Now(); ; {
		resp, err := hc.Get("https://" + addr + "/api/v1/nodes")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusServiceUnavailable {
				break
			}
		}
		if time.Since(begin) > time.Minute {
			t.Fatal("控制面没有启动")
		}
		time.Sleep(100 * time.Millisecond)
	}
	return func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

// TestCLI 走一遍文档里的命令：登录、加节点、apply、查看、分流、备份、恢复。
func TestCLI(t *testing.T) {
	db, dir, addr := testdb.URL(t), t.TempDir(), freePort(t)
	t.Setenv("YAIHUB_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	stop := start(t, addr, db, dir)
	out := must(t, "", "reset-password", "--database", db)
	pass := regexp.MustCompile(`临时密码：(\S+)`).FindStringSubmatch(out)[1]
	if _, err := cli(t, "n\n", "login", "https://"+addr); err == nil {
		t.Fatal("没有确认指纹就继续了")
	}
	must(t, "y\n"+pass+"\nnew-password-1\nnew-password-1\n", "login", "https://"+addr)

	join := must(t, "", "node", "add")
	tok := regexp.MustCompile(`--token (\S+)`).FindStringSubmatch(join)[1]
	fp := regexp.MustCompile(`--ca-sha256 (\S+)`).FindStringSubmatch(join)[1]
	n, err := simnode.Join(context.Background(), simnode.Config{Server: addr, Fingerprint: fp, Token: tok, Name: "gpu-01", Devices: 4})
	if err != nil {
		t.Fatal(err)
	}
	n.Start()
	defer n.Kill()
	wait := func(want string, args ...string) {
		t.Helper()
		for i := 0; ; i++ {
			out := must(t, "", args...)
			if strings.Contains(out, want) {
				return
			}
			if i > 60 {
				t.Fatalf("yaihub %s 里等不到 %q：\n%s", strings.Join(args, " "), want, out)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	wait("4 × Fake 80GB", "node", "ls")

	engine, err := os.ReadFile("../../test/fake-engine/engine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	yaml := strings.Replace(string(engine), "ghcr.io/yaibest/yaihub-fake-engine:dev", "127.0.0.1:1/fake:v1", 1) + `
---
kind: Deployment
name: demo
model: { source: local, id: /data/demo }
engine: fake
engineVersion: v1
replicas: 1
---
kind: Service
name: qwen
targets: [{ deployment: demo, weight: 100 }]
`
	f := filepath.Join(t.TempDir(), "a.yaml")
	if err := os.WriteFile(f, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := cli(t, "n\n", "apply", "-f", f); err == nil || !strings.Contains(out, "Deployment demo：新建") {
		t.Fatalf("应该先显示差异再询问：%v\n%s", err, out)
	}
	must(t, "y\n", "apply", "-f", f)
	wait("1/1", "deploy", "ls")
	if out := must(t, "", "apply", "-f", f); strings.Contains(out, "修改") {
		t.Fatalf("重复提交显示有变化：\n%s", out)
	}
	if out := must(t, "", "deploy", "logs", "demo"); !strings.Contains(out, "模拟日志") {
		t.Fatalf("日志不对：%s", out)
	}
	t.Run("流水线", func(t *testing.T) { pipeline(t, yaml, addr, fp) })
	must(t, "", "deploy", "scale", "demo", "2")
	wait("2/2", "deploy", "ls")
	must(t, "", "service", "split", "qwen", "demo=50")
	wait("demo=50", "service", "ls")
	spare := filepath.Join(t.TempDir(), "spare.yaml")
	if err := os.WriteFile(spare, []byte("kind: Deployment\nname: spare\nmodel: { source: local, id: /data/demo }\nengine: fake\nengineVersion: v1\nreplicas: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	must(t, "", "apply", "--yes", "-f", spare)
	if out := must(t, "", "service", "fallback", "qwen", "spare"); !strings.Contains(out, "按顺序试：spare") {
		t.Fatalf("没有设上备用目标：%s", out)
	}
	if out := must(t, "", "service", "ls"); !strings.Contains(out, "demo=50，备用 spare") {
		t.Fatalf("列表里看不到备用目标：\n%s", out)
	}
	if _, err := cli(t, "", "service", "fallback", "qwen", "spare:lora"); err == nil || !strings.Contains(err.Error(), "没有适配器 lora") {
		t.Fatalf("应说明没有这个适配器：%v", err)
	}
	if out := must(t, "", "service", "fallback", "qwen", "--none"); !strings.Contains(out, "没有备用目标") {
		t.Fatalf("没有去掉备用目标：%s", out)
	}
	must(t, "", "deploy", "rm", "spare")
	t.Run("外部来源", externalCommands)
	if out := must(t, "", "service", "price", "qwen"); !strings.Contains(out, "没有填单价") {
		t.Fatalf("还没有单价：%s", out)
	}
	must(t, "", "service", "price", "qwen", "--input", "2", "--cached-input", "0.5", "--output", "8")
	if out := must(t, "", "service", "price", "qwen"); !strings.Contains(out, "输入 2，命中缓存的输入 0.5，输出 8") {
		t.Fatalf("看不到单价：%s", out)
	}
	must(t, "", "service", "price", "qwen", "--none")
	must(t, "secret-value\n", "secret", "set", "tok")
	key := must(t, "", "key", "create", "app", "--services", "qwen", "--end-users", "hash")
	if !strings.HasPrefix(key, "sk-") && len(key) < 20 {
		t.Fatalf("没有返回密钥：%q", key)
	}
	must(t, "", "key", "create", "small", "--usage-quota", "day:requests=20")
	if out := must(t, "", "key", "ls"); !strings.Contains(out, "今天 请求 0/20") {
		t.Fatalf("看不到额度：\n%s", out)
	}
	if out := must(t, "", "quota"); !strings.Contains(out, "没有设额度") {
		t.Fatalf("应用密钥的额度不算在自己头上：\n%s", out)
	}
	must(t, "", "key", "create", "me", "--mine", "--usage-quota", "month:requests=30")
	if out := must(t, "", "quota"); !strings.Contains(out, "这个月 请求 0/30") {
		t.Fatalf("看不到自己的额度：\n%s", out)
	}
	if _, err := cli(t, "", "gateway", "rm", "none"); err == nil || !strings.Contains(err.Error(), "none") {
		t.Fatalf("没有这个网关时应说明：%v", err)
	}
	must(t, "", "project", "create", "asr", "--quota", "2", "--rpm", "60", "--ipm", "30")
	if _, err := cli(t, "", "project", "set", "asr", "--usage-quota", "tokens=5"); err == nil || !strings.Contains(err.Error(), "month:") {
		t.Fatalf("应说明额度怎么写：%v", err)
	}
	must(t, "", "project", "set", "asr", "--usage-quota", "month:tokens=5000,images=9,cost=12.5", "--person-quota", "day:requests=7")
	must(t, "", "project", "set", "asr", "--description", "语音组")
	wait("0 / 2", "project", "ls")
	if out := must(t, "", "project", "ls"); !strings.Contains(out, "语音组") || !strings.Contains(out, "这个月 token 0/5000 图片 0/9") {
		t.Fatalf("没写的选项应保持不变：\n%s", out)
	}
	must(t, "v\n", "secret", "set", "tok2", "--project", "asr")
	if _, err := cli(t, "", "project", "move", "asr", "--deployments", "demo"); err == nil || !strings.Contains(err.Error(), "一起移动") {
		t.Fatalf("服务还指向它，不该能单独移走：%v", err)
	}
	must(t, "", "project", "move", "asr", "--deployments", "demo", "--services", "qwen", "--secrets", "tok")
	wait("asr", "deploy", "ls")
	must(t, "", "pool", "create", "online", "--gateway-address", "https://online.test")
	must(t, "", "project", "set", "asr", "--pools", "online")
	must(t, "", "node", "pool", "gpu-01", "online")
	wait("2 / 4", "pool", "ls")
	must(t, "", "project", "set", "asr", "--pools", "")
	wait("全部", "project", "ls")
	if out := must(t, "", "deploy", "stop", "demo"); !strings.Contains(out, "yaihub deploy start demo") {
		t.Fatalf("应说明怎么恢复：%s", out)
	}
	wait("0/2", "deploy", "ls")
	must(t, "", "deploy", "start", "demo")
	wait("2/2", "deploy", "ls")
	if _, err := cli(t, "", "login", "https://"+addr, "--sso", "--ca-sha256", fp); err == nil || !strings.Contains(err.Error(), "没有启用单点登录") {
		t.Fatalf("没有启用单点登录时应说明：%v", err)
	}
	must(t, "", "node", "check", "gpu-01")
	if _, err := cli(t, "", "node", "accept", "gpu-01"); err == nil || !strings.Contains(err.Error(), "排空") {
		t.Fatalf("有副本的节点不应该能验收：%v", err)
	}
	must(t, "", "events", "--object", "deployment/demo")
	failedRequest(t, addr, dir)

	// 备份；换一个数据库和目录恢复；用原来的密码登录，节点自己连回来。
	b, private := filepath.Join(t.TempDir(), "b.tar.gz.age"), filepath.Join(t.TempDir(), "backup.key")
	must(t, "", "backup", "key", "-o", private) // 2-K6
	if _, err := cli(t, "", "backup", "key", "-o", private); err == nil {
		t.Fatal("覆盖了已有的私钥")
	}
	text, err := os.ReadFile(private)
	if err != nil {
		t.Fatal(err)
	}
	public := regexp.MustCompile(`age1\w+`).FindString(string(text))
	if _, err := cli(t, "", "backup", "--database", db, "--data", dir, "-o", b, "--public-key", "age1x"); err == nil {
		t.Fatal("接受了写错的公钥")
	}
	must(t, "", "backup", "--database", db, "--data", dir, "-o", b, "--public-key", public)
	stop()
	db2, dir2 := testdb.URL(t), filepath.Join(t.TempDir(), "restored")
	if _, err := cli(t, "", "restore", "--database", db2, "--data", dir2, b); err == nil || !strings.Contains(err.Error(), "--key") {
		t.Fatalf("加密的备份没有私钥时应说明：%v", err)
	}
	must(t, "", "restore", "--database", db2, "--data", dir2, "--key", private, "--drill", b)
	stop = start(t, addr, db2, dir2)
	defer stop()
	must(t, "new-password-1\n", "login", "https://"+addr, "--ca-sha256", fp)
	wait("2/2", "deploy", "ls")
	wait("在线", "node", "ls")
}

// externalCommands 建、放行、用在服务上、收回、删除一遍。
func externalCommands(t *testing.T) { // 2-L7
	has := func(out string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Fatalf("应当有 %q：\n%s", w, out)
			}
		}
	}
	must(t, "sk-vendor\n", "secret", "set", "vendor")
	if _, err := cli(t, "", "external", "set", "ark", "--url", "http://ark.example", "--secret", "vendor", "--models", "a"); err == nil || !strings.Contains(err.Error(), "只支持 https") {
		t.Fatal(err)
	}
	has(must(t, "", "external", "set", "ark", "--url", "https://ark.example/v3", "--secret", "vendor", "--models", "qwen:7b,b", "--limit", "tokens=1000,cost=2.5"), "还没有放行任何项目")
	if _, err := cli(t, "", "service", "fallback", "qwen", "external/ark:qwen:7b"); err == nil || !strings.Contains(err.Error(), "没有放行项目 default") {
		t.Fatal(err)
	}
	has(must(t, "", "external", "allow", "ark", "default"), "放行的项目：default")
	has(must(t, "", "service", "fallback", "qwen", "external/ark:qwen:7b", "--on-overload"), "按顺序试：external/ark:qwen:7b（忙时也用）")
	has(must(t, "", "service", "fallback", "qwen", "external/ark:qwen:7b"), "（忙时也用）")
	if out := must(t, "", "service", "fallback", "qwen", "external/ark:qwen:7b", "--on-overload=false"); strings.Contains(out, "忙时也用") {
		t.Fatal(out)
	}
	must(t, "", "service", "split", "qwen", "demo=50", "external/ark:b=5")
	has(must(t, "", "service", "ls"), "demo=50 external/ark:b=5，备用 external/ark:qwen:7b")
	has(must(t, "", "external", "set", "ark", "--limit", "requests=9"), "放行的项目：default")
	has(must(t, "", "external", "ls"), "https://ark.example/v3", "qwen:7b,b", "default", "qwen", "没发现问题", "这个月 请求 0/9")
	if _, err := cli(t, "", "external", "rm", "ark"); err == nil || !strings.Contains(err.Error(), "还在用外部来源 ark") {
		t.Fatal(err)
	}
	has(must(t, "", "external", "deny", "ark", "default"), "还没有放行任何项目")
	must(t, "", "service", "fallback", "qwen", "--none")
	must(t, "", "service", "split", "qwen", "demo=50")
	must(t, "", "external", "rm", "ark")
	if _, err := cli(t, "", "external", "deny", "ark", "default"); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatal(err)
	}
}

func TestCommandLine(t *testing.T) {
	for _, c := range []struct {
		in   []string
		want string
	}{
		{[]string{"vllm serve a/b -tp 2"}, "vllm serve a/b -tp 2"},
		{[]string{"vllm", "serve", "a/b", "--x={\"a\": 1}", "it's", ""}, `vllm serve a/b '--x={"a": 1}' 'it'\''s' ''`},
	} {
		if got := commandLine(c.in); got != c.want {
			t.Errorf("得到 %s，应为 %s", got, c.want)
		}
	}
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	yes := fs.Bool("yes", false, "")
	if pos, err := parse(fs, []string{"a", "--yes", "--", "vllm", "--yes=no", "--", "-x"}, 1, -1); err != nil || !*yes || !slices.Equal(pos, []string{"a", "vllm", "--yes=no", "--", "-x"}) {
		t.Fatalf("“--”后面应原样留着：%q %v", pos, err)
	}
}

// pipeline 像发布流水线那样，没有登录，只靠环境变量反复 apply；中间连续换两次令牌，一次都不能失败。
func pipeline(t *testing.T, yaml, addr, fp string) { // 2-K5
	t.Helper()
	admin, err := loadSession()
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path string, in, out any) {
		t.Helper()
		if err := admin.call(t.Context(), method, path, in, out); err != nil {
			t.Fatal(err)
		}
	}
	call("POST", "/service-accounts", api.ServiceAccountInput{Name: "ci", Role: api.RoleOperator, Projects: []string{"default"}}, nil)
	t.Setenv("YAIHUB_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	if _, err := cli(t, "", "deploy", "ls"); err == nil || !strings.Contains(err.Error(), "YAIHUB_TOKEN") {
		t.Fatalf("没有登录时应说明流水线怎么用：%v", err)
	}
	t.Setenv("YAIHUB_SERVER", "https://"+addr)
	t.Setenv("YAIHUB_CA_SHA256", fp)
	files := []string{filepath.Join(t.TempDir(), "a.yaml"), filepath.Join(t.TempDir(), "b.yaml")}
	for i, w := range []string{"weight: 100", "weight: 60"} { // 轮流提交，每次都真的有改动
		if err := os.WriteFile(files[i], []byte(strings.Replace(yaml, "weight: 100", w, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stdout := os.Stdout
	defer func() { os.Stdout = stdout }()
	if os.Stdout, err = os.OpenFile(os.DevNull, os.O_WRONLY, 0); err != nil { // 每次的差异不用看
		t.Fatal(err)
	}
	var runs atomic.Int64
	apply := func() {
		if err := dispatch(t.Context(), []string{"apply", "--yes", "-f", files[runs.Load()%2]}); err != nil {
			t.Errorf("第 %d 次 apply：%v", runs.Load()+1, err)
		}
		runs.Add(1)
	}
	var old string
	stop, done := make(chan struct{}), make(chan struct{})
	for i := range 3 { // 第一次是设置，后面两次是更换
		var k api.ServiceTokenCreated
		call("POST", "/service-accounts/ci/tokens", api.ServiceTokenInput{Days: 90}, &k)
		t.Setenv("YAIHUB_TOKEN", k.Token)
		if i == 0 {
			go func() {
				defer close(done)
				for {
					select {
					case <-stop:
						return
					default:
						apply()
					}
				}
			}()
		}
		for n := runs.Load(); runs.Load() < n+3; time.Sleep(10 * time.Millisecond) { // 等用旧令牌的那一次结束，再用新的跑两次
			if t.Failed() {
				break
			}
		}
		if old != "" {
			call("DELETE", "/service-accounts/ci/tokens/"+old, nil, nil)
		}
		old = k.Id
	}
	for n := runs.Load(); runs.Load() < n+2 && !t.Failed(); time.Sleep(10 * time.Millisecond) {
	}
	close(stop)
	<-done
	t.Logf("apply %d 次，换了两次令牌", runs.Load())
	var logs []api.AuditLog
	call("GET", "/audit-logs?actor=ci", nil, &logs)
	if len(logs) < 5 {
		t.Errorf("审计日志里应当有服务账号的每一次修改：%d 条", len(logs))
	}
}

// failedRequest 经网关发两个会失败的请求，再用命令行查出来。
func failedRequest(t *testing.T, addr, dir string) { // 2-K2
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	ready, done := make(chan string, 1), make(chan error, 1)
	go func() {
		done <- gateway.Run(ctx, gateway.Config{ID: "gw-cli", AccessLog: io.Discard, Listen: "127.0.0.1:0", Server: "https://" + addr, CAFile: filepath.Join(dir, "gateway", "ca.crt"), TokenFile: filepath.Join(dir, "gateway", "token"),
			DataDir: t.TempDir(), OnListen: func(a net.Addr) { ready <- a.String() }})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	at := <-ready
	key := strings.TrimSpace(must(t, "", "key", "create", "cli-key"))
	ask := func(id, key string) int {
		req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+at+"/v1/chat/completions", strings.NewReader(`{"model":"nope","messages":[]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Request-Id", id)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	eventually(t, func() bool { return ask("cli-1", key) == 404 }, "网关认得新密钥")
	ask("cli-2", "wrong")
	if out := must(t, "", "gateway", "ls"); !strings.Contains(out, "gw-cli") || !strings.Contains(out, "在线") {
		t.Fatalf("网关列表不对：\n%s", out)
	}
	eventually(t, func() bool {
		out, err := cli(t, "", "requests", "cli-1")
		return err == nil && strings.Contains(out, "404 model_not_found") && strings.Contains(out, "cli-key") && strings.Contains(out, "gw-cli") && strings.Contains(out, "停在这一步")
	}, "按编号查到失败的请求")
	eventually(t, func() bool {
		return strings.Contains(must(t, "", "requests", "--kind", "failed", "--since", "1h"), "cli-2")
	}, "列出失败的请求")
	if out := must(t, "", "requests", "--kind", "slow"); strings.Contains(out, "cli-") {
		t.Fatalf("没有慢的请求：\n%s", out)
	}
	if _, err := cli(t, "", "requests", "none"); err == nil || !strings.Contains(err.Error(), "没有找到") {
		t.Fatal(err)
	}
}

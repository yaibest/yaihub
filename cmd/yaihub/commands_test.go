// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	catalogdata "github.com/yaibest/yaihub/catalog"
	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/recipes"
	"github.com/yaibest/yaihub/internal/testdb"
	"github.com/yaibest/yaihub/test/simnode"
)

// testCluster 启动控制面和两台模拟节点，登录好。
func testCluster(t *testing.T) {
	t.Helper()
	db, dir, addr := testdb.URL(t), t.TempDir(), freePort(t)
	t.Setenv("YAIHUB_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Cleanup(start(t, addr, db, dir))
	pass := regexp.MustCompile(`临时密码：(\S+)`).FindStringSubmatch(must(t, "", "reset-password", "--database", db))[1]
	eventually(t, func() bool {
		_, err := cli(t, "y\n"+pass+"\nnew-password-1\nnew-password-1\n", "login", "https://"+addr)
		return err == nil
	}, "登录")
	join := must(t, "", "node", "add")
	tok := regexp.MustCompile(`--token (\S+)`).FindStringSubmatch(join)[1]
	fp := regexp.MustCompile(`--ca-sha256 (\S+)`).FindStringSubmatch(join)[1]
	for _, name := range []string{"gpu-01", "gpu-02"} {
		if name == "gpu-02" {
			tok = regexp.MustCompile(`--token (\S+)`).FindStringSubmatch(must(t, "", "node", "add"))[1]
		}
		n, err := simnode.Join(context.Background(), simnode.Config{Server: addr, Fingerprint: fp, Token: tok, Name: name, Devices: 2, Card: &api.Device{Vendor: "nvidia", Model: "NVIDIA A100-SXM4-80GB", MemoryBytes: 80 << 30, ComputeCapability: "8.0"}})
		if err != nil {
			t.Fatal(err)
		}
		n.Start()
		t.Cleanup(n.Kill)
	}
}

// waitFor 反复执行一条命令，直到输出里出现 want。
func waitFor(t *testing.T, want string, args ...string) string {
	t.Helper()
	var out string
	eventually(t, func() bool { out = must(t, "", args...); return strings.Contains(out, want) }, "yaihub "+strings.Join(args, " ")+" 里出现 "+want)
	return out
}

// TestEveryCommand 把其余命令各执行一遍，并检查没有漏掉任何命令。
func TestEveryCommand(t *testing.T) {
	testCluster(t)
	wait := func(want string, args ...string) string { t.Helper(); return waitFor(t, want, args...) }
	// line 返回含有 key 的那一行的第一列。
	line := func(out, key string) string {
		t.Helper()
		for l := range strings.Lines(out) {
			if strings.Contains(l, key) {
				return strings.Fields(l)[0]
			}
		}
		t.Fatalf("没有 %q：\n%s", key, out)
		return ""
	}
	wait("gpu-02", "node", "ls")

	engine, err := os.ReadFile("../../test/fake-engine/engine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "a.yaml")
	write := func(env string) {
		t.Helper()
		if err := os.WriteFile(f, []byte(strings.Replace(string(engine), "ghcr.io/yaibest/yaihub-fake-engine:dev", "127.0.0.1:1/fake:v1", 1)+`
---
kind: Deployment
name: demo
model: { source: local, id: /data/demo }
engine: fake
engineVersion: v1
replicas: 1
drainTimeout: 1s # 模拟节点一直报告有 1 个在途请求
env: { X: "`+env+`" }
---
kind: Service
name: qwen
targets: [{ deployment: demo, weight: 100 }]
`), 0o600); err != nil {
			t.Fatal(err)
		}
		must(t, "", "apply", "-f", f, "--yes")
	}
	write("1")
	wait("1/1", "deploy", "ls")
	write("2")
	wait("2  ", "deploy", "get", "demo")
	must(t, "", "deploy", "rollback", "demo", "--to", "1")
	var out string
	defer func() {
		if t.Failed() {
			t.Log(out)
		}
	}()
	eventually(t, func() bool { // 等回滚完成，只剩一个副本
		out = must(t, "", "deploy", "get", "demo")
		return strings.Count(out, "\n") == 2 && strings.Contains(out, "running")
	}, "回滚完成")
	must(t, "", "deploy", "restart", "demo", line(must(t, "", "deploy", "get", "demo"), "running"))
	wait("重启了副本", "events", "--object", "deployment/demo")
	wait("running", "deploy", "get", "demo")
	must(t, "", "deploy", "retry", "demo")
	wait("qwen", "service", "ls")

	// 过载保护：看、改、改回默认。
	if out := must(t, "", "deploy", "limit", "demo"); !strings.Contains(out, "不限") || !strings.Contains(out, "没有建议值") {
		t.Error(out)
	}
	if out := must(t, "", "deploy", "limit", "demo", "32"); !strings.Contains(out, "同时处理 32 个") {
		t.Error(out)
	}
	if out := must(t, "", "deploy", "limit", "demo", "0"); !strings.Contains(out, "不限") {
		t.Error(out)
	}
	// 自动扩缩：看、打开、改一项其他不变、关。
	if out := must(t, "", "deploy", "autoscale", "demo"); !strings.Contains(out, "没有打开") {
		t.Error(out)
	}
	for _, args := range [][]string{{"--min", "1"}, {"--max", "3", "--schedule", "8:00"}, {"--max", "3", "--schedule", "0 8 * *=2"}, {"--min", "4", "--max", "3"}} {
		if out, err := cli(t, "", append([]string{"deploy", "autoscale", "demo"}, args...)...); err == nil {
			t.Errorf("%v 应该报错：%s", args, out)
		}
	}
	if out := must(t, "", "deploy", "autoscale", "demo", "--max", "3", "--per-replica", "16", "--schedule", "0 8 * * 1-5=1", "--schedule", "0 20 * * *=1"); !strings.Contains(out, "自动，1–3 个") || !strings.Contains(out, "0 8 * * 1-5 起最少 1 个") {
		t.Error(out)
	}
	wait("（自动 1–3）", "deploy", "ls")
	wait("每个副本处理 11.2 个，需要 1 个副本", "deploy", "autoscale", "demo")
	if out := must(t, "", "deploy", "autoscale", "demo", "--max", "4", "--schedule", "none"); !strings.Contains(out, "自动，1–4 个") || strings.Contains(out, "起最少") {
		t.Error(out)
	}
	if _, err := cli(t, "", "deploy", "scale", "demo", "2"); err == nil || !strings.Contains(err.Error(), "自动扩缩") {
		t.Errorf("自动扩缩时不能手动改副本数：%v", err)
	}
	if out := must(t, "", "deploy", "autoscale", "demo", "--off"); !strings.Contains(out, "没有打开，固定 1 个副本") {
		t.Error(out)
	}
	if out := must(t, "", "service", "routing", "qwen"); !strings.Contains(out, "最少在途请求") || !strings.Contains(out, "没有命中缓存") {
		t.Error(out)
	}
	if out := must(t, "", "service", "routing", "qwen", "prefix"); !strings.Contains(out, "按前缀") {
		t.Error(out)
	}
	if _, err := cli(t, "", "service", "routing", "qwen", "random"); err == nil {
		t.Error("不认识的方式应当报错")
	}
	must(t, "", "service", "routing", "qwen", "least_inflight")
	if out := must(t, "", "service", "queue", "qwen"); !strings.Contains(out, "一样多") || !strings.Contains(out, "10s") {
		t.Error(out)
	}
	if out := must(t, "", "service", "queue", "qwen", "--max", "5", "--timeout", "30s"); !strings.Contains(out, "5 个") || !strings.Contains(out, "30s") {
		t.Error(out)
	}
	if out := must(t, "", "service", "queue", "qwen", "--max", "0"); !strings.Contains(out, "不排队") {
		t.Error(out)
	}
	if out := must(t, "", "service", "queue", "qwen", "--default"); !strings.Contains(out, "一样多") {
		t.Error(out)
	}
	must(t, "", "key", "create", "batch", "--priority", "low")
	if out := must(t, "", "key", "ls"); !strings.Contains(out, "低") {
		t.Error(out)
	}

	must(t, "", "key", "create", "app")
	must(t, "", "key", "revoke", line(must(t, "", "key", "ls"), "app"))
	wait("已吊销", "key", "ls")
	must(t, "", "key", "create", "laptop", "--mine", "--days", "3")
	if out := must(t, "", "key", "ls", "--mine"); !strings.Contains(out, "个人") || strings.Contains(out, "app") {
		t.Errorf("--mine 应只列出自己的个人密钥：\n%s", out)
	}
	laptop := line(must(t, "", "key", "ls"), "laptop")
	if got, want := must(t, "", "key", "renew", laptop, "--days", "30"), time.Now().AddDate(0, 0, 30).Format(time.DateOnly); !strings.Contains(got, want) {
		t.Errorf("续期后有效期是 %q，应到 %s", got, want)
	}
	must(t, "", "key", "revoke", laptop, "--mine")
	for _, args := range [][]string{{"--mine", "--owner", "bo"}, {"--days", "3"}, {"--mine", "--end-users", "hash"}, {"--end-users", "md5"}, {"--mine", "--priority", "low"}, {"--priority", "top"}} {
		if _, err := cli(t, "", append([]string{"key", "create", "x"}, args...)...); err == nil {
			t.Errorf("key create x %v 应该报错", args)
		}
	}
	must(t, "v\n", "secret", "set", "tok")
	wait("tok", "secret", "ls")

	must(t, "", "model", "import", "/data/x", "--name", "org/x", "--node", "gpu-01", "--revision", "v7")
	must(t, "", "model", "import", "/data/x", "--name", "org/shared", "--node", "gpu-01", "--revision", "v8", "--shared-dir", "/mnt/share")
	must(t, "", "model", "rm", line(wait("v7", "model", "ls"), "org/x"))
	_, _ = cli(t, "", "model", "add", "org/y", "--nodes", "gpu-01") // 需要外网，只确认参数能解析、错误会返回
	if _, err := cli(t, "", "model", "add", "org/y"); err == nil {
		t.Fatal("没写节点应该报错")
	}

	if _, err := cli(t, "", "deploy", "rm", "demo"); err == nil || !strings.Contains(err.Error(), "qwen") {
		t.Fatalf("还有服务指向它，不该能删：%v", err)
	}
	must(t, "", "deploy", "copy", "demo", "demo-2")
	wait("demo-2", "deploy", "ls")
	if _, err := cli(t, "", "deploy", "copy", "demo", "demo-2"); err == nil {
		t.Fatal("名字已被占用，应该报错")
	}
	must(t, "", "deploy", "rm", "demo-2")
	hub := fakeHub(t)
	c, err := loadSession()
	if err != nil {
		t.Fatal(err)
	}
	var g api.GlobalSettings
	if err := c.call(context.Background(), "GET", "/settings", nil, &g); err != nil {
		t.Fatal(err)
	}
	g.Env.Modelscope.Endpoint, g.Env.Huggingface.Endpoint = hub, hub
	if err := c.call(context.Background(), "PUT", "/settings", g, nil); err != nil {
		t.Fatal(err)
	}
	if out := must(t, "", "hub", "search", "small", "--type", "chat"); !strings.Contains(out, "org/small") || !strings.Contains(out, "一张卡放得下") {
		t.Fatalf("搜索结果不对：\n%s", out)
	}
	args := []string{"deploy", "recommend", "org/small", "--source", "huggingface", "--engine", "fake"}
	if out := must(t, "", args...); !strings.Contains(out, "balanced") || !strings.Contains(out, "省资源") {
		t.Fatalf("推荐不对：\n%s", out)
	}
	// 整条命令直接部署：“--”后面的参数不当成 yaihub 的；会加载别的代码的参数，要另外加 --trust。
	run := []string{"deploy", "run", "--yes", "--source", "huggingface", "--replicas", "2", "--", "vllm", "serve", "org/small", "--served-model-name", "chat", "-tp", "8", "--tool-parser-plugin", "my parser.py"}
	if _, err := cli(t, "", run...); err == nil || !strings.Contains(err.Error(), "--trust") {
		t.Fatalf("没有信任就部署了：%v", err)
	}
	must(t, "", slices.Insert(slices.Clone(run), 2, "--trust")...)
	if out := must(t, "", "deploy", "ls"); line(out, "org/small") != "chat" && line(out, "chat") != "chat" {
		t.Fatalf("部署名应沿用命令里的对外模型名：\n%s", out)
	}
	if out := must(t, "", "service", "ls"); !strings.Contains(out, "chat") {
		t.Fatalf("没有创建服务：\n%s", out)
	}
	var made api.Deployment
	if err := c.call(context.Background(), "GET", "/deployments/chat", nil, &made); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(made.Spec.Args, "--tool-parser-plugin=my parser.py") || made.Replicas != 2 || made.Spec.Resources.Layout.Tp > 2 || made.Spec.TrustRemoteCode {
		t.Fatalf("部署不对：%+v", made)
	}
	must(t, "", "service", "rm", "chat")
	must(t, "", "deploy", "rm", "chat")
	// 从命令导入，输出的 YAML 能直接 apply。
	if err := os.WriteFile(f, []byte("docker run --gpus all -v /data:/data vllm/vllm-openai:v0.35.0 --model /data/m --max-model-len 8192"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := must(t, "", "deploy", "import", "-f", f); !strings.Contains(out, "--max-model-len=8192") || !strings.Contains(out, "engineVersion: v0.35.0") {
		t.Fatalf("导入命令不对：\n%s", out)
	} else if err := os.WriteFile(f, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	must(t, "", "apply", "-f", f, "--yes")
	must(t, "", "deploy", "rm", "m")
	// 自己存的预设：YAML 提交、列出、用来推荐、删除。
	if err := os.WriteFile(f, []byte("kind: Preset\nname: support\ntitle: 客服\nvalues: { context_length: \"16384\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	must(t, "", "apply", "-f", f, "--yes")
	if out := must(t, "", "preset", "ls"); !strings.Contains(out, "general") || !strings.Contains(line(out, "客服"), "support") {
		t.Fatalf("预设列表不对：\n%s", out)
	}
	if out := must(t, "", append(args, "--preset", "support", "--project", "default")...); !strings.Contains(out, "16384") {
		t.Fatalf("没有按自己存的预设推荐：\n%s", out)
	}
	must(t, "", "preset", "rm", "support")
	// 输出的 YAML 能直接 apply。
	if err := os.WriteFile(f, []byte(must(t, "", append(args, "--tier", "balanced")...)), 0o600); err != nil {
		t.Fatal(err)
	}
	must(t, "", "apply", "-f", f, "--yes")
	wait("small", "deploy", "ls")
	must(t, "", "deploy", "rm", "small")

	must(t, "", "service", "rm", "qwen")
	must(t, "", "deploy", "rm", "demo")
	must(t, "", "node", "cordon", "gpu-01")
	wait("已封锁", "node", "ls")
	must(t, "", "node", "uncordon", "gpu-01")
	eventually(t, func() bool { return !strings.Contains(must(t, "", "deploy", "ls"), "demo") }, "部署删掉")
	must(t, "", "node", "drain", "gpu-01")
	must(t, "", "node", "maintenance", "gpu-01")
	wait("维护中", "node", "ls")
	must(t, "", "node", "resume", "gpu-01")
	must(t, "", "node", "accept", "gpu-01")
	must(t, "", "node", "clean-orphans", "gpu-01")
	if _, err := cli(t, "", "node", "comm-test", "gpu-01", "gpu-02"); err == nil || !strings.Contains(err.Error(), "地址") {
		t.Fatalf("两台模拟节点地址相同，应说明：%v", err)
	}
	must(t, "", "project", "create", "tmp")
	must(t, "", "project", "rm", "tmp")
	must(t, "", "pool", "create", "tmp")
	must(t, "", "pool", "rm", "tmp")
	must(t, "", "node", "rm", "gpu-02")
	eventually(t, func() bool { return !strings.Contains(must(t, "", "node", "ls"), "gpu-02") }, "节点移除")

	must(t, "new-password-1\nnew-password-2\nnew-password-2\n", "passwd")
	must(t, "", "logout")
	if _, err := cli(t, "", "node", "ls"); err == nil {
		t.Fatal("退出后还能访问")
	}
}

// TestNodeUpgradeCommands 单独一个测试：每一步要等节点重新连上，共约 45 秒，分开后能和别的同时跑。
func TestNodeUpgradeCommands(t *testing.T) {
	testCluster(t)
	waitFor(t, "gpu-02", "node", "ls")
	must(t, "", "node", "upgrade", "gpu-01", "--image", "x:v2")
	must(t, "", "node", "upgrade-all", "x:v3", "--canary", "gpu-01")
	upgrade := func(st api.NodeUpgradeState) (id string) {
		t.Helper()
		eventually(t, func() bool {
			c, err := loadSession()
			if err != nil {
				t.Fatal(err)
			}
			var us []api.NodeUpgrade
			if err := c.call(context.Background(), "GET", "/node-upgrades", nil, &us); err != nil {
				t.Fatal(err)
			}
			id = us[0].Id
			return us[0].State == st
		}, "升级到 "+string(st))
		return id
	}
	must(t, "", "node", "upgrade-continue", upgrade(api.UpgradeWaiting))
	upgrade(api.UpgradeAllDone)
	waitFor(t, "已升级", "node", "upgrades")
	must(t, "", "node", "upgrade-all", "x:v4", "--canary", "gpu-02")
	must(t, "", "node", "upgrade-cancel", upgrade(api.UpgradeWaiting))
}

// fakeHub 是假的模型仓库：一个 2 GiB 的模型。
func fakeHub(t *testing.T) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/openapi/v1/models":
			_, _ = fmt.Fprint(w, `{"success":true,"data":{"total_count":1,"models":[{"id":"org/small","tasks":["text-generation"],"file_size":2147483648}]}}`)
		case strings.HasSuffix(r.URL.Path, "/config.json"):
			_, _ = fmt.Fprint(w, `{"architectures":["LlamaForCausalLM"],"num_hidden_layers":2,"num_attention_heads":4,"hidden_size":64}`)
		case strings.HasPrefix(r.URL.Path, "/api/models/org/small"):
			_, _ = fmt.Fprintf(w, `{"sha":%q,"pipeline_tag":"text-generation","siblings":[{"rfilename":"model.safetensors","size":2147483648}]}`, strings.Repeat("a", 40))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func eventually(t *testing.T, ok func() bool, what string) {
	t.Helper()
	for range 100 {
		if ok() {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("等不到：%s", what)
}

// 目录：一处打包签名，另一处用文件或远程地址更新。
func TestCatalogCommands(t *testing.T) { // 2-J1
	testCluster(t)
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	if err := os.CopyFS(at("catalog"), os.DirFS("../../catalog")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(at("catalog/recipes/image.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(at("catalog/recipes/image.yaml"), []byte(strings.Replace(string(b), "title: FLUX.2-klein", "title: 新名字", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	pack := func(args ...string) (string, error) {
		return cli(t, "", append([]string{"catalog", "pack", "--key", at("k"), "-o", at("c.json")}, args...)...)
	}
	if _, err := pack(); err == nil {
		t.Fatal("没有私钥应当报错")
	}
	if _, err := pack("--new-key", "--dir", at("catalog")); err != nil {
		t.Fatal(err)
	}
	if _, err := pack("--new-key"); err == nil {
		t.Fatal("不能盖掉已有的私钥")
	}

	// 平台只信任填进设置的公钥。
	if _, err := cli(t, "", "catalog", "import", at("c.json"), "--yes"); err == nil {
		t.Fatal("没有填公钥应当报错")
	}
	seed, err := os.ReadFile(at("k"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(seed)))
	if err != nil {
		t.Fatal(err)
	}
	pub := base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(raw).Public().(ed25519.PublicKey))
	src := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer src.Close()
	set := func(url string) {
		t.Helper()
		s, err := loadSession()
		if err != nil {
			t.Fatal(err)
		}
		var g api.GlobalSettings
		if err := s.call(t.Context(), "GET", "/settings", nil, &g); err != nil {
			t.Fatal(err)
		}
		g.CatalogPublicKey, g.CatalogUrl = pub, url
		if err := s.call(t.Context(), "PUT", "/settings", g, nil); err != nil {
			t.Fatal(err)
		}
	}
	set("")
	if out, err := cli(t, "n\n", "catalog", "import", at("c.json")); err == nil || !strings.Contains(out, "模型配方：新增 新名字；去掉 FLUX.2-klein") {
		t.Fatalf("没有确认：%v\n%s", err, out)
	}
	if out := must(t, "", "catalog", "status"); strings.Contains(out, "更新来的") {
		t.Fatalf("没有确认就生效了：\n%s", out)
	}
	if out := must(t, "y\n", "catalog", "import", at("c.json")); !strings.Contains(out, "已更新") {
		t.Fatal(out)
	}
	if out := must(t, "", "catalog", "status"); !strings.Contains(out, "更新来的") {
		t.Fatalf("没有生效：\n%s", out)
	}

	// 远程目录：同样的内容没有新东西；改过以后能更新。
	set(src.URL + "/c.json")
	if out := must(t, "", "catalog", "refresh"); !strings.Contains(out, "没有新内容") {
		t.Fatal(out)
	}
	time.Sleep(time.Second) // 发布时间精确到秒
	if err := os.WriteFile(at("catalog/recipes/image.yaml"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(at("catalog/diagnosis/more.yaml"), []byte("kind: DiagnosisRules\nrules:\n  - { code: x, title: 新规则, advice: 看日志, sources: [container], patterns: [boom] }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := pack("--dir", at("catalog")); err != nil {
		t.Fatal(err)
	}
	if out := must(t, "", "catalog", "refresh", "--yes"); !strings.Contains(out, "诊断规则：新增 新规则") || !strings.Contains(out, "已更新") {
		t.Fatal(out)
	}

	// 官方配方：在能上网的机器上取，拿到这边导入。
	up, err := recipes.ReadBundle(catalogdata.Upstream)
	if err != nil {
		t.Fatal(err)
	}
	hw, _ := json.Marshal(map[string]any{"hardware_profiles": up.Hardware})
	var list []map[string]any
	for _, e := range up.Recipes[:2] {
		list = append(list, map[string]any{"hf_id": e.ID, "json": "/" + e.ID + ".json"})
	}
	index, _ := json.Marshal(list)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/taxonomy.json":
			_, _ = w.Write(hw)
		case "/models.json":
			_, _ = w.Write(index)
		default:
			w.WriteHeader(http.StatusNotModified)
		}
	}))
	defer site.Close()
	if out := must(t, "", "catalog", "download", "--from", site.URL, "-o", at("r.json.gz")); !strings.Contains(out, "2 份，其中新的或改过的 0 份") {
		t.Fatal(out)
	}
	if out := must(t, "y\n", "catalog", "import", at("r.json.gz")); !strings.Contains(out, "现在有 2 份") {
		t.Fatal(out)
	}
}

// TestCommandsAreTested 检查每个命令都在测试里执行过。新增命令时要一起加测试。
func TestCommandsAreTested(t *testing.T) {
	var src strings.Builder
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src.Write(b)
	}
	// 由端到端测试和镜像启动覆盖。
	skip := []string{"server", "gateway", "health", "version"}
	for _, c := range commands {
		q := `"` + strings.Join(strings.Fields(c.name), `", "`) + `"`
		if !slices.Contains(skip, c.name) && !strings.Contains(src.String(), q) {
			t.Errorf("命令 %q 没有测试", c.name)
		}
	}
}

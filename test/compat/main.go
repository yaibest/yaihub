// SPDX-License-Identifier: Apache-2.0

// compat 启动假引擎和网关，再用真实的客户端访问它们，检查协议是否兼容。用法见 README.md。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/yaibest/yaihub/internal/gateway"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

const (
	service = "qwen"
	replica = 2
)

// stack 是一套只在本机运行的假引擎和网关。
type stack struct {
	url, key, small, dir string

	stop func() error // 停掉网关，等它把用量写完
}

func start(ctx context.Context, listen string) (*stack, error) {
	dir, err := os.MkdirTemp("", "yaihub-compat-")
	if err != nil {
		return nil, err
	}
	s := &stack{key: wire.NewSecret("yk-"), small: wire.NewSecret("yk-"), dir: dir}
	d := &pb.GwDeployment{Name: "demo"}
	for i := range replica {
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
		if err != nil {
			return s, err
		}
		key := wire.NewSecret("ek-")
		srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: engine.New(engine.Config{Served: "demo", APIKey: key, Tokens: 12, TokenInterval: 2 * time.Millisecond, ResponseStore: true})}
		go func() { _ = srv.Serve(ln) }()
		context.AfterFunc(ctx, func() { _ = srv.Close() })
		d.Replicas = append(d.Replicas, &pb.GwReplica{Id: fmt.Sprintf("r%d", i+1), Index: int32(i + 1), State: "ready", Endpoints: []string{ln.Addr().String()}, EngineKey: key,
			Paths: []string{"/v1/chat/completions", "/v1/completions", "/v1/embeddings", "/v1/responses", "/v1/messages", "/v1/messages/count_tokens"}})
	}
	snap := &pb.GatewaySnapshot{GatewayCount: 1, Deployments: []*pb.GwDeployment{d}, Keys: []*pb.GwKey{{Id: "compat", Hash: wire.HashKey(s.key), EndUsers: pb.EndUsers_END_USERS_PLAIN}, {Id: "small", Hash: wire.HashKey(s.small), Quota: &pb.GwQuota{Monthly: true, Requests: 1}}},
		Services: []*pb.GwService{{Name: service, CreatedUnix: time.Now().Unix(), Targets: []*pb.GwTarget{{Deployment: "demo", Weight: 1}}}}}
	b, err := proto.Marshal(snap)
	if err != nil {
		return s, err
	}
	token := filepath.Join(dir, "token")
	if err := errors.Join(os.WriteFile(filepath.Join(dir, gateway.SnapshotFile), b, 0o600), os.WriteFile(token, []byte("compat"), 0o600)); err != nil {
		return s, err
	}
	// 没有控制面：网关按本地快照工作，这也是它断线时的正常行为。
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	ctx, cancel := context.WithCancel(ctx)
	ready, done := make(chan string, 1), make(chan error, 1)
	s.stop = func() error { cancel(); return <-done }
	go func() {
		done <- gateway.Run(ctx, gateway.Config{ID: "compat", Listen: listen, Server: "https://127.0.0.1:1", CAFile: "none", TokenFile: token, DataDir: dir, OnListen: func(a net.Addr) { ready <- a.String() }})
	}()
	select {
	case a := <-ready:
		s.url = "http://" + a
		return s, nil
	case err := <-done:
		return s, err
	}
}

func here() string {
	_, f, _, _ := runtime.Caller(0)
	return filepath.Dir(f)
}

// run 执行客户端。环境变量从头给，不受当前终端里的设置影响，也不碰用户自己的配置。
func (s *stack) run(ctx context.Context, env []string, name string, args ...string) (string, error) {
	home := filepath.Join(s.dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", err
	}
	c := exec.CommandContext(ctx, name, args...)
	c.Dir = s.dir
	c.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + os.TempDir(), "LANG=en_US.UTF-8", "YAIHUB_URL=" + s.url, "YAIHUB_KEY=" + s.key, "YAIHUB_MODEL=" + service, "YAIHUB_QUOTA_KEY=" + s.small}, env...)
	c.WaitDelay = 5 * time.Second
	b, err := c.CombinedOutput()
	return string(b), err
}

// python 用 uv 运行 clients 里的脚本。
func python(ctx context.Context, s *stack, script string, env ...string) error {
	// 依赖的版本写在脚本开头；缓存沿用用户的，避免每次下载。
	cache, err := exec.CommandContext(ctx, "uv", "cache", "dir").Output()
	if err != nil {
		return fmt.Errorf("需要先安装 uv：%w", err)
	}
	out, err := s.run(ctx, append(env, "UV_CACHE_DIR="+strings.TrimSpace(string(cache)), "OPENAI_AGENTS_DISABLE_TRACING=1"), "uv", "run", "--no-project", "--script", filepath.Join(here(), "clients", script))
	fmt.Print(out)
	return err
}

// claude 让 Claude Code 读一个文件并复述内容，走完“请求 → 调用工具 → 带结果再请求”的全过程。
func claude(ctx context.Context, s *stack) error {
	const secret = "兼容测试的暗号是 41-琥珀"
	note := filepath.Join(s.dir, "note.txt")
	if err := os.WriteFile(note, []byte(secret+"\n"), 0o600); err != nil {
		return err
	}
	for _, c := range []struct{ name, credential, prompt, want string }{
		{"普通对话（Bearer 密钥）", "ANTHROPIC_AUTH_TOKEN", "你好", "词0"},
		{"调用工具（x-api-key）", "ANTHROPIC_API_KEY", fmt.Sprintf(`[[tool:Read {"file_path":%q}]]`, note), secret},
	} {
		out, err := s.run(ctx, []string{"ANTHROPIC_BASE_URL=" + s.url, c.credential + "=" + s.key, "ANTHROPIC_DEFAULT_HAIKU_MODEL=" + service,
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1"}, "claude", "-p", c.prompt, "--model", service, "--allowedTools", "Read", "--max-turns", "4")
		if err != nil {
			return fmt.Errorf("%s：%w\n%s", c.name, err, out)
		}
		if !strings.Contains(out, c.want) {
			return fmt.Errorf("%s：输出里没有 %q：\n%s", c.name, c.want, out)
		}
		fmt.Println("通过：" + c.name)
	}
	return nil
}

func main() {
	usage := "用法：go run ./test/compat agents|quota|claude|dify|dify-app|litellm|newapi|serve [监听地址]"
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err := do(os.Args[1:], usage); err != nil {
		fmt.Fprintln(os.Stderr, "没有通过：", err)
		os.Exit(1)
	}
}

func do(args []string, usage string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	listen := "127.0.0.1:0"
	if _, ok := fronts[args[0]]; (ok || args[0] == "dify-app") && runtime.GOOS == "linux" {
		listen = "0.0.0.0:0" // 容器要能连过来；密钥是随机的，测完就停
	}
	if args[0] == "serve" && len(args) > 1 {
		listen = args[1]
	}
	s, err := start(ctx, listen)
	if s != nil {
		defer func() { _ = os.RemoveAll(s.dir) }()
	}
	if err != nil {
		return err
	}
	if args[0] == "serve" {
		fmt.Printf("地址 %s/v1\n服务 %s\n密钥 %s\n按 Ctrl-C 结束\n", s.url, service, s.key)
		<-ctx.Done()
		return nil
	}
	limit := 5 * time.Minute
	if args[0] == "dify-app" { // 装插件要下载一批 Python 包
		limit = 20 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	switch args[0] {
	case "agents":
		return python(ctx, s, "openai_agents.py")
	case "quota":
		return python(ctx, s, "openai_quota.py")
	case "dify":
		return python(ctx, s, "dify_plugin_check.py")
	case "dify-app":
		if os.Getenv("DIFY_URL") == "" {
			return errors.New("用 DIFY_URL 指出一套刚启动、还没有建管理员的 Dify，见 test/compat/README.md")
		}
		return python(ctx, s, "dify_app.py", "DIFY_URL="+os.Getenv("DIFY_URL"), "YAIHUB_URL="+s.fromContainer())
	case "claude":
		return claude(ctx, s)
	}
	if f, ok := fronts[args[0]]; ok {
		return between(ctx, s, args[0], f)
	}
	return errors.New(usage)
}

// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/pki"
)

func setFor[T any](t *testing.T, p *T, v T) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// 1A-C5：Docker 接了连接却不回答，或者回答到一半停住，每个调用都要按时返回。
func TestDockerTimeouts(t *testing.T) {
	setFor(t, &dockerQuick, 100*time.Millisecond)
	setFor(t, &dockerSlow, 200*time.Millisecond)
	setFor(t, &dockerMax, 400*time.Millisecond)
	setFor(t, &pullStall, 300*time.Millisecond)
	setFor(t, &pullCheck, 50*time.Millisecond)
	setFor(t, &digestWait, 50*time.Millisecond)

	once := func() client.ContainerCreateOptions {
		return client.ContainerCreateOptions{Config: &container.Config{Image: "x"}, HostConfig: &container.HostConfig{}}
	}
	fail := func(_ any, err error) error { return err }
	calls := map[string]func(context.Context, *docker) error{
		"info":          func(c context.Context, d *docker) error { return fail(d.info(c)) },
		"owned":         func(c context.Context, d *docker) error { return fail(d.owned(c, "member")) },
		"inspect":       func(c context.Context, d *docker) error { return fail(d.inspect(c, "x")) },
		"create":        func(c context.Context, d *docker) error { return fail(d.create(c, once())) },
		"start":         func(c context.Context, d *docker) error { return d.start(c, "x") },
		"stop":          func(c context.Context, d *docker) error { return d.stop(c, "x", 0) },
		"remove":        func(c context.Context, d *docker) error { return d.remove(c, "x", 0) },
		"restartPolicy": func(c context.Context, d *docker) error { return d.restartPolicy(c, "x", container.RestartPolicy{}) },
		"rename":        func(c context.Context, d *docker) error { return d.rename(c, "x", "y") },
		"login":         func(c context.Context, d *docker) error { return d.login(c, "x", &pb.SecretValue{}) },
		"logs": func(c context.Context, d *docker) error {
			return d.logs(c, "x", "all", true, func(logLine) bool { return true })
		},
		"imageUser": func(c context.Context, d *docker) error { return fail(d.imageUser(c, "x")) },
		"pull":      func(c context.Context, d *docker) error { return d.pull(c, "x", nil, func(pullState) {}) },
		"digest":    func(c context.Context, d *docker) error { return fail(d.digest(c, "x", nil)) },
		"build": func(c context.Context, d *docker) error {
			return fail(d.build(c, &launch.Derived{Ref: "x"}, func(string) {}))
		},
		"mounted":     func(c context.Context, d *docker) error { return fail(d.mounted(c)) },
		"images":      func(c context.Context, d *docker) error { return fail(d.images(c)) },
		"removeImage": func(c context.Context, d *docker) error { return d.removeImage(c, "x") },
		"usage":       func(c context.Context, d *docker) error { return fail(d.usage(c, "x")) },
		"runOnce":     func(c context.Context, d *docker) error { _, _, err := d.runOnce(c, once(), nil); return err },
		// 下面几个查不到时不算错误，只看有没有按时返回。
		"tailLogs":    func(c context.Context, d *docker) error { d.tailLogs(c, "x", 1); return nil },
		"hasImage":    func(c context.Context, d *docker) error { d.hasImage(c, "x"); return nil },
		"localDigest": func(c context.Context, d *docker) error { return fail(d.localDigest(c, "x")) },
	}
	quiet := map[string]bool{"tailLogs": true, "hasImage": true, "localDigest": true}
	for _, name := range dockerMethods(t) {
		if calls[name] == nil {
			t.Errorf("docker.%s 没有测过不回答的情况，请加进来", name)
		}
	}

	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	hang := func(w http.ResponseWriter, r *http.Request, begin string) {
		if begin != "" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(begin))
			_ = http.NewResponseController(w).Flush()
		}
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	}
	for mode, answer := range map[string]http.HandlerFunc{
		"不回答":   func(w http.ResponseWriter, r *http.Request) { hang(w, r, "") },
		"回答到一半": func(w http.ResponseWriter, r *http.Request) { hang(w, r, "{") },
		// 容器建好、启动了，日志也读完了，但一直等不到它退出。
		"等不到退出": func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/containers/create"):
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"Id":"x"}`))
			case strings.HasSuffix(r.URL.Path, "/start"), r.Method == http.MethodDelete:
				w.WriteHeader(http.StatusNoContent)
			case strings.HasSuffix(r.URL.Path, "/logs"):
			default:
				hang(w, r, "")
			}
		},
	} {
		for name, call := range calls {
			if mode == "等不到退出" && name != "runOnce" {
				continue
			}
			t.Run(mode+"/"+name, func(t *testing.T) {
				t.Parallel()
				srv := httptest.NewServer(answer) // 不关：请求体没读完时，处理函数要等到整个测试结束
				c, err := client.New(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithAPIVersion("1.44"))
				if err != nil {
					t.Fatal(err)
				}
				ctx := t.Context()
				if name == "logs" && mode == "回答到一半" { // 跟着看日志本来就没有尽头，由调用方结束
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 200*time.Millisecond)
					defer cancel()
				}
				done := make(chan error, 1)
				go func() { done <- call(ctx, &docker{c}) }()
				select {
				case err := <-done:
					// 只要状态码的调用，回答到一半也算成功。
					if err == nil && mode != "回答到一半" && !quiet[name] {
						t.Error("Docker 没有回答，却当成了成功")
					}
				case <-time.After(5 * time.Second):
					t.Fatal("一直没有返回")
				}
			})
		}
	}
}

// dockerMethods 列出 docker 的全部方法，并确认没有绕过它直接调用 Docker 客户端的代码。
func dockerMethods(t *testing.T) []string {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	fs := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fs, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil {
				continue
			}
			if p, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok && p.X.(*ast.Ident).Name == "docker" {
				names = append(names, fn.Name.Name)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok && s.Sel.Name == "c" {
				if in, ok := s.X.(*ast.SelectorExpr); ok && in.Sel.Name == "dk" {
					t.Errorf("%s 绕过 docker 直接调用客户端，没有超时", fs.Position(n.Pos()))
				}
			}
			return true
		})
	}
	if len(names) < 20 {
		t.Fatalf("只找到 %d 个方法：%v", len(names), names)
	}
	return names
}

// 1A-C5：控制面接了连接却不回答时，加入、续期和连接都要按时放弃。
func TestControlPlaneTimeouts(t *testing.T) {
	setFor(t, &rpcTimeout, 300*time.Millisecond)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
		}
	}()
	url := "https://" + l.Addr().String()
	ca, err := pki.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	csr, key, err := pki.NewCSR("n1")
	if err != nil {
		t.Fatal(err)
	}
	crt, _, err := ca.SignNode(csr, "n1")
	if err != nil {
		t.Fatal(err)
	}
	a := testAgent(t)
	a.id = &Identity{Server: url, Name: "n1", Cert: string(crt), Key: string(key), CA: string(ca.PEM)}
	for name, call := range map[string]func() error{
		"连接": func() error { _, err := a.connect(t.Context(), url); return err },
		"续期": func() error { return a.renew(t.Context()) },
		"请求": func() error {
			return eachServer(t.Context(), []string{url}, pki.PinnedConfig(ca.Fingerprint()), func(c context.Context, cl pb.NodeServiceClient) error {
				_, err := cl.Join(c, &pb.JoinRequest{})
				return err
			})
		},
	} {
		start := time.Now()
		if err := call(); err == nil {
			t.Errorf("%s：控制面没有回答，却当成了成功", name)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s：等了 %s 才放弃", name, d)
		}
	}
}

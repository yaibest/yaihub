// SPDX-License-Identifier: Apache-2.0

//go:build integration

// 集成测试：节点代理以容器方式运行在 docker:dind 里，连接测试进程内的假控制面，
// 用假设备插件和假引擎镜像。所有防火墙、清理、重启 Docker 的操作都只发生在 dind 里。
//
//	go test -tags integration ./internal/node -run Integration
//
// 需要本机 Docker、镜像 docker:29-dind 和 ghcr.io/yaibest/yaihub-fake-engine:dev；下载测试另需 ghcr.io/yaibest/yaihub-node:dev。
package node

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	dindImage   = "docker:29-dind"
	engineImage = "ghcr.io/yaibest/yaihub-fake-engine:dev"
	agentImage  = "yaihub/node-test:dev"
	fullImage   = "ghcr.io/yaibest/yaihub-node:dev"
	joinToken   = "test-join-token"
	metricToken = "test-metrics-token"
)

// ---- 假控制面 ----

type fakeControl struct {
	pb.UnimplementedNodeServiceServer
	t      *testing.T
	ca     *pki.CA
	port   int
	srv    *http.Server
	engine []byte

	mu       sync.Mutex
	manifest *pb.Manifest
	stream   grpc.BidiStreamingServer[pb.NodeMessage, pb.ControlMessage]
	drop     context.CancelFunc
	refuse   bool          // 模拟控制面不可用
	trap     bool          // 下一次断开后变为不可用
	skew     time.Duration // 控制面的时钟快了多少
	connects int
	hellos   []*pb.Hello
	status   *pb.StatusReport
	inv      *pb.InventoryReport
	caches   []api.CacheEntry
	events   []*pb.NodeEvent
	samples  []*pb.MetricsSample
	results  map[string][]*pb.CommandResult
	chunks   map[string][]*pb.LogChunk
	joins    int
}

func newFakeControl(t *testing.T) *fakeControl {
	t.Helper()
	ca, err := pki.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.ServerCert([]string{"host.docker.internal", "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeControl{t: t, ca: ca, results: map[string][]*pb.CommandResult{}, chunks: map[string][]*pb.LogChunk{},
		manifest: &pb.Manifest{Epoch: 1, Version: 1, MetricsToken: metricToken, SettingsJson: []byte("{}")}}
	c.engine = engineJSON(t)
	gs := grpc.NewServer()
	pb.RegisterNodeServiceServer(gs, c)
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	c.port = ln.Addr().(*net.TCPAddr).Port
	p := &http.Protocols{}
	p.SetHTTP1(true)
	p.SetHTTP2(true)
	c.srv = &http.Server{Protocols: p, ReadHeaderTimeout: 10 * time.Second, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*cert}, ClientCAs: ca.Pool(), ClientAuth: tls.VerifyClientCertIfGiven},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c.mu.Lock()
			refuse, skew := c.refuse, c.skew
			c.mu.Unlock()
			switch {
			case refuse:
				w.WriteHeader(http.StatusServiceUnavailable)
			case r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc"):
				gs.ServeHTTP(w, r)
			default:
				w.Header().Set("Date", time.Now().Add(skew).UTC().Format(http.TimeFormat))
				_, _ = io.WriteString(w, "ok")
			}
		})}
	go func() { _ = c.srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = c.srv.Close() })
	return c
}

func (c *fakeControl) Join(_ context.Context, r *pb.JoinRequest) (*pb.JoinResponse, error) {
	if r.Token != joinToken {
		return nil, status.Error(codes.PermissionDenied, "令牌无效")
	}
	c.mu.Lock()
	c.joins++
	c.mu.Unlock()
	crt, _, err := c.ca.SignNode(r.CsrPem, r.NodeName)
	return &pb.JoinResponse{CertPem: crt, CaPem: c.ca.PEM}, err
}

func (c *fakeControl) Renew(_ context.Context, r *pb.RenewRequest) (*pb.JoinResponse, error) {
	crt, _, err := c.ca.SignNode(r.CsrPem, "n1")
	return &pb.JoinResponse{CertPem: crt, CaPem: c.ca.PEM}, err
}

func (c *fakeControl) Connect(st grpc.BidiStreamingServer[pb.NodeMessage, pb.ControlMessage]) error {
	m, err := st.Recv()
	if err != nil {
		return err
	}
	if m.GetHello() == nil || m.GetHello().Protocol != wire.Protocol {
		return status.Error(codes.InvalidArgument, "第一条消息必须是 Hello")
	}
	ctx, cancel := context.WithCancel(st.Context())
	defer cancel()
	c.mu.Lock()
	c.stream, c.drop = st, cancel
	c.connects++
	c.hellos = append(c.hellos, m.GetHello())
	err = st.Send(&pb.ControlMessage{Kind: &pb.ControlMessage_Manifest{Manifest: proto.CloneOf(c.manifest)}})
	c.mu.Unlock()
	if err != nil {
		return err
	}
	errs := make(chan error, 1)
	go func() {
		for {
			m, err := st.Recv()
			if err != nil {
				errs <- err
				return
			}
			c.receive(m)
		}
	}()
	select {
	case err = <-errs:
	case <-ctx.Done():
		err = status.Error(codes.Unavailable, "测试断开")
	}
	c.mu.Lock()
	if c.stream == st {
		c.stream = nil
	}
	if c.trap {
		c.trap, c.refuse = false, true
	}
	c.mu.Unlock()
	return err
}

func (c *fakeControl) receive(m *pb.NodeMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch k := m.Kind.(type) {
	case *pb.NodeMessage_Status:
		c.status = k.Status
	case *pb.NodeMessage_Inventory:
		c.inv = k.Inventory
	case *pb.NodeMessage_Caches:
		c.caches = nil
		_ = json.Unmarshal(k.Caches.CachesJson, &c.caches)
	case *pb.NodeMessage_Event:
		c.events = append(c.events, k.Event)
	case *pb.NodeMessage_Metrics:
		c.samples = append(c.samples, k.Metrics.Samples...)
	case *pb.NodeMessage_Result:
		c.results[k.Result.Id] = append(c.results[k.Result.Id], k.Result)
	case *pb.NodeMessage_Log:
		c.chunks[k.Log.StreamId] = append(c.chunks[k.Log.StreamId], k.Log)
	}
}

// apply 修改清单，版本加一，并下发。返回新版本号。
func (c *fakeControl) apply(f func(m *pb.Manifest)) int64 {
	c.mu.Lock()
	next := proto.CloneOf(c.manifest)
	c.mu.Unlock()
	f(next)
	c.mu.Lock()
	defer c.mu.Unlock()
	next.Version++
	c.manifest = next
	if c.stream != nil {
		_ = c.stream.Send(&pb.ControlMessage{Kind: &pb.ControlMessage_Manifest{Manifest: proto.CloneOf(c.manifest)}})
	}
	return c.manifest.Version
}

// offline 模拟控制面断开；返回恢复函数。
func (c *fakeControl) offline() func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refuse = true
	if c.drop != nil {
		c.drop()
	}
	return func() { c.mu.Lock(); c.refuse = false; c.mu.Unlock() }
}

func (c *fakeControl) member(id string) *pb.MemberStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status == nil {
		return nil
	}
	i := slices.IndexFunc(c.status.Members, func(m *pb.MemberStatus) bool { return m.ReplicaId == id })
	if i < 0 {
		return nil
	}
	return c.status.Members[i]
}

func (c *fakeControl) hasEvent(reason string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.events, func(e *pb.NodeEvent) bool { return e.Reason == reason })
}

// event 返回最近一条这种事件的内容；没有时为空。
func (c *fakeControl) event(reason string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range slices.Backward(c.events) {
		if e.Reason == reason {
			return e.Message
		}
	}
	return ""
}

func (c *fakeControl) appliedVersion() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status == nil {
		return 0
	}
	return c.status.AppliedVersion
}

func (c *fakeControl) command(typ string, args any, timeout time.Duration) *pb.CommandResult {
	c.t.Helper()
	id := randHex(8)
	c.mu.Lock()
	err := errors.New("节点没有连接")
	if c.stream != nil {
		err = c.stream.Send(&pb.ControlMessage{Kind: &pb.ControlMessage_Command{Command: &pb.Command{Id: id, Type: typ, ArgsJson: toJSON(args), TimeoutSeconds: int32(timeout.Seconds())}}})
	}
	c.mu.Unlock()
	if err != nil {
		c.t.Fatal(err)
	}
	var out *pb.CommandResult
	eventually(c.t, timeout, "指令 "+typ, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, r := range c.results[id] {
			if !r.Partial {
				out = r
			}
		}
		return out != nil
	})
	return out
}

func eventually(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("%s 内没有等到：%s", d, what)
}

// ---- dind 节点 ----

type dindNode struct {
	t     *testing.T
	name  string
	cp    *fakeControl
	image string
	flags []string
	env   []string
}

func dockerRun(t *testing.T, args ...string) string {
	t.Helper()
	out, err := dockerTry(nil, args...)
	if err != nil {
		t.Fatalf("docker %s：%v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func dockerTry(in io.Reader, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, "docker", args...)
	c.Stdin = in
	out, err := c.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (n *dindNode) sh(script string) string {
	n.t.Helper()
	out, err := n.try(script)
	if err != nil {
		n.t.Fatalf("%s：%v\n%s", script, err, out)
	}
	return out
}

func (n *dindNode) try(script string) (string, error) {
	return dockerTry(nil, "exec", n.name, "sh", "-c", script)
}

var buildOnce sync.Once

// buildAgentImage 交叉编译节点代理和假设备插件，打成只有两个程序的测试镜像。
func buildAgentImage(t *testing.T) {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "yaihub-n-")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		for out, pkg := range map[string]string{"yaihub-node": "github.com/yaibest/yaihub/cmd/yaihub-node", "yaihub-plugin-fake": "github.com/yaibest/yaihub/test/fake-device-plugin"} {
			c := exec.Command("go", "build", "-ldflags", "-s -w", "-o", filepath.Join(dir, out), pkg)
			c.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
			if b, err := c.CombinedOutput(); err != nil {
				t.Fatalf("编译 %s：%v\n%s", pkg, err, b)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\nCOPY yaihub-node yaihub-plugin-fake /usr/local/bin/\nENV PATH=/usr/local/bin YAIHUB_HELPER_PYTHON=/usr/local/bin/yaihub-node\nENTRYPOINT [\"yaihub-node\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dockerRun(t, "build", "-q", "-t", agentImage, dir)
	})
	if t.Failed() {
		t.FailNow()
	}
}

func startNode(t *testing.T, images ...string) *dindNode {
	t.Helper()
	buildAgentImage(t)
	n := &dindNode{t: t, name: "yaihub-n-" + randHex(4), cp: newFakeControl(t), image: agentImage}
	dockerRun(t, "run", "-d", "--privileged", "--name", n.name, "--add-host", "host.docker.internal:host-gateway", "-e", "DOCKER_TLS_CERTDIR=", dindImage, "--log-level", "warn")
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := n.try("docker ps -a; docker logs --tail 120 agent; docker logs --tail 40 agent-next")
			t.Logf("节点现场：\n%s", out)
		}
		_, _ = dockerTry(nil, "rm", "-f", "-v", n.name)
	})
	n.waitDocker()
	for _, i := range images { // 自己构建的两个镜像要先 make images；公开镜像没有就拉
		if _, err := dockerTry(nil, "image", "inspect", i); err != nil {
			dockerRun(t, "pull", "-q", i)
		}
	}
	for _, i := range append([]string{agentImage, engineImage}, images...) {
		n.load(i)
	}
	n.config(map[string]any{"count": 4})
	return n
}

func (n *dindNode) waitDocker() {
	n.t.Helper()
	eventually(n.t, 60*time.Second, "dind 启动", func() bool { _, err := n.try("docker info"); return err == nil })
}

func (n *dindNode) load(image string) {
	n.t.Helper()
	c := exec.Command("sh", "-c", `docker save "$1" | docker exec -i "$2" docker load -q`, "sh", image, n.name)
	if b, err := c.CombinedOutput(); err != nil {
		n.t.Fatalf("导入镜像 %s：%v\n%s", image, err, b)
	}
}

// config 写假设备插件的配置，下一次调用立即生效。
func (n *dindNode) config(v map[string]any) {
	n.t.Helper()
	if _, ok := v["vendor"]; !ok {
		v["vendor"] = "fake"
	}
	if b, err := dockerTry(bytes.NewReader(toJSON(v)), "exec", "-i", n.name, "sh", "-c", "mkdir -p /var/lib/yaihub && cat > /var/lib/yaihub/fake.tmp && mv /var/lib/yaihub/fake.tmp /var/lib/yaihub/fake.json"); err != nil {
		n.t.Fatal(b)
	}
}

// start 用与加入命令相同的参数启动节点代理。
func (n *dindNode) start() {
	n.t.Helper()
	args := []string{"exec", n.name, "docker", "run", "-d", "--name", "agent", "--restart", "unless-stopped", "--cpus", "4", "--memory", "4g",
		"--network", "host", "--pid", "host", "--cap-add", "NET_ADMIN",
		"-v", "/var/run/docker.sock:/var/run/docker.sock", "-v", "/var/lib/yaihub:/var/lib/yaihub", "-v", "/proc:/host/proc:ro", "-v", "/sys:/host/sys:ro",
		"-e", "YAIHUB_PLUGIN_FAKE_CONFIG=/var/lib/yaihub/fake.json", "-e", "YAIHUB_DEVICE_PLUGIN=/usr/local/bin/yaihub-plugin-fake"}
	for _, e := range n.env {
		args = append(args, "-e", e)
	}
	args = append(args, n.image, "--server", fmt.Sprintf("https://host.docker.internal:%d", n.cp.port), "--token", joinToken, "--ca-sha256", n.cp.ca.Fingerprint(), "--name", "n1", "--skip-preflight")
	dockerRun(n.t, append(args, n.flags...)...)
	eventually(n.t, 40*time.Second, "节点连接控制面", func() bool { n.cp.mu.Lock(); defer n.cp.mu.Unlock(); return n.cp.stream != nil && n.cp.inv != nil })
}

func (n *dindNode) containers(replica string) []string {
	return strings.Fields(n.sh("docker ps -q --no-trunc --filter label=" + wire.LabelReplica + "=" + replica))
}

// model 在节点上放一个本地模型目录。
func (n *dindNode) model() string {
	n.sh(`mkdir -p /data/tiny && cd /data/tiny && echo '{"architectures":["X"],"model_type":"tiny"}' > config.json && dd if=/dev/zero of=model.safetensors bs=1M count=2 2>/dev/null`)
	return "/data/tiny"
}

func engineJSON(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("../../test/fake-engine/engine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	e, err := catalog.ParseEngineVersion(b)
	if err != nil {
		t.Fatal(err)
	}
	return toJSON(e)
}

// desired 生成一个单卡副本。
func (n *dindNode) desired(id string, gpu int, env map[string]string) *pb.DesiredMember {
	return &pb.DesiredMember{Deployment: "chat", Revision: 1, ReplicaId: id, Size: 1, Generation: 1, Devices: []string{n.gpu(gpu)}, Start: true, Image: engineImage,
		SpecJson: toJSON(api.DeploymentSpec{Engine: "fake/v1", Model: api.ModelRef{Source: api.SourceLocal, Id: "/data/tiny"}, Env: env, Resources: api.Resources{}}), EngineJson: n.cp.engine, SettingsJson: []byte("{}")}
}

func (n *dindNode) gpu(i int) string {
	n.t.Helper()
	n.cp.mu.Lock()
	defer n.cp.mu.Unlock()
	var ds []api.Device
	if err := json.Unmarshal(n.cp.inv.DevicesJson, &ds); err != nil || i >= len(ds) {
		n.t.Fatalf("设备盘点不对：%s", n.cp.inv.DevicesJson)
	}
	return ds[i].Uuid
}

func (n *dindNode) waitState(id, state string, d time.Duration) *pb.MemberStatus {
	n.t.Helper()
	var last *pb.MemberStatus
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if last = n.cp.member(id); last != nil && last.State == state {
			return last
		}
	}
	n.t.Fatalf("副本 %s 没有进入 %s，当前 %v", id, state, last)
	return nil
}

// ---- 测试 ----

func TestIntegrationLifecycle(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.start()
	n.cp.apply(func(m *pb.Manifest) { m.Members = []*pb.DesiredMember{n.desired("r1", 0, nil)} })
	s := n.waitState("r1", wire.MemberRunning, 40*time.Second)
	t.Logf("就绪：%v", s)
	if s.Port < 20000 || s.EngineKey == "" || s.ColdStartSeconds <= 0 || s.Address == "" {
		t.Fatalf("状态不完整：%v", s)
	}
	if strings.Contains(s.Command, s.EngineKey) {
		t.Fatal("等价命令里有引擎密钥")
	}
	v := n.cp.apply(func(m *pb.Manifest) { m.Members = nil })
	eventually(t, 40*time.Second, "停止并确认版本", func() bool { return n.cp.appliedVersion() == v })
	if c := n.sh("docker ps -aq --filter label=" + wire.LabelKind + "=member"); c != "" {
		t.Fatalf("容器没有删除：%s", c)
	}
}

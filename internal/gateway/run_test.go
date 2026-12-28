// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

// control 是假的控制面，只实现网关连接。
type control struct {
	pb.UnimplementedGatewayServiceServer
	send chan *pb.GatewayUpdate

	mu      sync.Mutex
	noAck   bool
	hello   *pb.GatewayHello
	hellos  int // 连过几次
	stats   *pb.GatewayStats
	batches []string
	records int
	probes  []*pb.ProbeResult
	token   string
}

func (c *control) Sync(s grpc.BidiStreamingServer[pb.GatewayMessage, pb.GatewayUpdate]) error {
	md, _ := metadata.FromIncomingContext(s.Context())
	c.mu.Lock()
	c.token = strings.Join(md.Get("authorization"), "")
	c.mu.Unlock()
	var sendMu sync.Mutex
	go func() {
		for {
			select {
			case <-s.Context().Done():
				return
			case u := <-c.send:
				sendMu.Lock()
				_ = s.Send(u)
				sendMu.Unlock()
			}
		}
	}()
	for {
		m, err := s.Recv()
		if err != nil {
			return err
		}
		c.mu.Lock()
		switch k := m.Kind.(type) {
		case *pb.GatewayMessage_Hello:
			c.hello = k.Hello
			c.hellos++
		case *pb.GatewayMessage_Stats:
			c.stats = k.Stats
		case *pb.GatewayMessage_Probe:
			c.probes = append(c.probes, k.Probe)
		case *pb.GatewayMessage_Usage:
			c.batches = append(c.batches, k.Usage.BatchId)
			c.records += len(k.Usage.Records)
			if !c.noAck {
				sendMu.Lock()
				_ = s.Send(&pb.GatewayUpdate{Kind: &pb.GatewayUpdate_Ack{Ack: &pb.UsageAck{BatchId: k.Usage.BatchId}}})
				sendMu.Unlock()
			}
		}
		c.mu.Unlock()
	}
}

func (c *control) get(f func() bool) func() bool {
	return func() bool { c.mu.Lock(); defer c.mu.Unlock(); return f() }
}

func (c *control) snapshot(s *pb.GatewaySnapshot) {
	c.send <- &pb.GatewayUpdate{Kind: &pb.GatewayUpdate_Snapshot{Snapshot: proto.Clone(s).(*pb.GatewaySnapshot)}}
}

// start 在指定地址启动假控制面。
func (c *control) start(t *testing.T, ca *pki.CA, addr string) (string, func()) {
	t.Helper()
	cert, err := ca.ServerCert(nil)
	if err != nil {
		t.Fatal(err)
	}
	var ln net.Listener
	wait(t, "端口可用", func() bool { ln, err = net.Listen("tcp", addr); return err == nil })
	s := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(cert)))
	pb.RegisterGatewayServiceServer(s, c)
	go func() { _ = s.Serve(ln) }()
	return ln.Addr().String(), s.Stop
}

// start 启动网关，返回地址和停止函数。
func start(t *testing.T, cfg Config) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	addr, done := make(chan string, 1), make(chan error, 1)
	cfg.Listen = "127.0.0.1:0"
	cfg.OnListen = func(a net.Addr) { addr <- a.String() }
	go func() { done <- Run(ctx, cfg) }()
	select {
	case a := <-addr:
		var once sync.Once
		stop := func() {
			once.Do(func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			})
		}
		t.Cleanup(stop)
		return a, stop
	case err := <-done:
		t.Fatal(err)
		return "", nil
	}
}

func ask(t *testing.T, c *http.Client, url, key string) int {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), "POST", url+"/v1/completions", strings.NewReader(`{"model":"svc"}`))
	req.Header.Set("Authorization", "Bearer "+key)
	r, err := c.Do(req)
	if err != nil {
		return 0
	}
	defer func() { _ = r.Body.Close() }()
	_, _ = io.Copy(io.Discard, r.Body)
	return r.StatusCode
}

func TestRunWithControlPlane(t *testing.T) {
	dir := t.TempDir()
	ca, err := pki.LoadOrCreate(filepath.Join(dir, "pki"))
	if err != nil {
		t.Fatal(err)
	}
	c := &control{send: make(chan *pb.GatewayUpdate, 4), noAck: true}
	server, stopServer := c.start(t, ca, "127.0.0.1:0")
	cfg := Config{ID: "gw1", Server: "https://" + server, CAFile: filepath.Join(dir, "ca.crt"), TokenFile: filepath.Join(dir, "token"), DataDir: filepath.Join(dir, "data")}

	// 网关先启动，CA 和令牌后来才有：不退出，一直等。
	addr, stop := start(t, cfg)
	url := "http://" + addr
	if s := ask(t, http.DefaultClient, url, userKey); s != 503 {
		t.Fatal(s)
	}
	_ = os.WriteFile(cfg.CAFile, ca.PEM, 0o600)
	_ = os.WriteFile(cfg.TokenFile, []byte("gt-1\n"), 0o600)

	r := newRig(t)
	r.engine("dep", engine.Config{TTFT: time.Millisecond, TokenInterval: time.Millisecond})
	r.snap.Version = 9
	c.snapshot(r.snap)
	wait(t, "转发成功", func() bool { return ask(t, http.DefaultClient, url, userKey) == 200 })
	wait(t, "状态上报", c.get(func() bool { return c.stats != nil && c.stats.SnapshotVersion == 9 }))
	c.mu.Lock()
	if c.token != "Bearer gt-1" || c.hello.Id != "gw1" || c.hello.Protocol != 1 {
		t.Errorf("%s %v", c.token, c.hello)
	}
	c.mu.Unlock()

	// 反向测试。
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer func() { _ = ln.Close() }()
	go func() {
		for _, s := range []string{"yaihub\n", "HTTP/1.1"} {
			if x, err := ln.Accept(); err == nil {
				_, _ = io.WriteString(x, s)
				_ = x.Close()
			}
		}
	}()
	for i, a := range []string{ln.Addr().String(), ln.Addr().String(), dead} {
		c.send <- &pb.GatewayUpdate{Kind: &pb.GatewayUpdate_Probe{Probe: &pb.ProbeRequest{Id: "p", Address: a}}}
		wait(t, "测试结果", c.get(func() bool { return len(c.probes) == i+1 }))
	}
	if !c.probes[0].Ok || c.probes[1].Ok || c.probes[2].Ok || c.probes[2].Message == "" {
		t.Error(c.probes)
	}

	// 用量没有确认，控制面停掉；网关重启后仍按快照鉴权和转发。
	wait(t, "用量", c.get(func() bool { return len(c.batches) == 1 }))
	stopServer()
	if s := ask(t, http.DefaultClient, url, userKey); s != 200 {
		t.Error("控制面停掉后应继续服务", s)
	}
	stop()
	i, err := os.Stat(filepath.Join(cfg.DataDir, SnapshotFile))
	if err != nil || i.Mode().Perm() != 0o600 {
		t.Error("快照含引擎密钥，应只有自己能读", i, err)
	}
	addr, _ = start(t, cfg)
	url = "http://" + addr
	if s := ask(t, http.DefaultClient, url, userKey); s != 200 {
		t.Error("重启后应按快照转发", s)
	}
	if s := ask(t, http.DefaultClient, url, "yk-other"); s != 401 {
		t.Error("重启后应按快照鉴权", s)
	}

	// 控制面恢复，版本号变小也照收；没确认的用量用原来的批次号重发，一条不丢。
	first := c.batches[0]
	c2 := &control{send: make(chan *pb.GatewayUpdate, 4)}
	_, stopServer = c2.start(t, ca, server)
	defer stopServer()
	r.snap.Version, r.snap.Keys = 1, nil
	c2.snapshot(r.snap)
	wait(t, "吊销生效", func() bool { return ask(t, http.DefaultClient, url, userKey) == 401 })
	wait(t, "补发用量", c2.get(func() bool { return len(c2.batches) >= 2 && c2.batches[0] == first && c2.records >= 3 }))
	wait(t, "确认后删除", func() bool { es, _ := os.ReadDir(filepath.Join(cfg.DataDir, "usage")); return len(es) == 0 })
}

// 快照里有引擎密钥和外部来源的凭据，网关把它整个加密后存盘。
func TestSnapshotSealed(t *testing.T) { // 2-L7
	dir := t.TempDir()
	cfg := Config{TokenFile: filepath.Join(dir, "token"), DataDir: filepath.Join(dir, "data")}
	path := filepath.Join(cfg.DataDir, SnapshotFile)
	if err := errors.Join(os.Mkdir(cfg.DataDir, 0o700), os.WriteFile(cfg.TokenFile, []byte("gt-1\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	snap := newRig(t).snap
	snap.Deployments = []*pb.GwDeployment{{Name: "dep", Replicas: []*pb.GwReplica{{Id: "r1", Endpoints: []string{"10.0.0.7:30001"}, EngineKey: "engine-secret", State: "ready"}}}}
	snap.Externals = []*pb.GwExternal{{Name: "ali", BaseUrl: "https://vendor.example/v1", Key: "vendor-secret", Projects: []string{"p"}}}
	load := func() *config {
		l := &link{cfg: cfg, proxy: NewProxy(dir, nil)}
		l.load()
		return l.proxy.cfg.Load()
	}
	secret := func() bool {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return !slices.ContainsFunc([]string{"engine-secret", "vendor-secret", "vendor.example", "10.0.0.7", "svc", wire.HashKey(userKey)}, func(s string) bool { return bytes.Contains(b, []byte(s)) })
	}
	whole := func(c *config) bool {
		return c.services["svc"] != nil && c.externals["ali"] != nil && c.externals["ali"].Key == "vendor-secret"
	}

	(&link{cfg: cfg}).save(snap)
	if !secret() || !whole(load()) {
		t.Fatal("应当加密，有令牌时读得出来")
	}
	// 只拿到数据目录：没有令牌，或令牌不对，都读不出来，也不会用坏的配置。
	for _, token := range []string{"", "\n", "gt-2"} {
		_ = os.Remove(cfg.TokenFile)
		if token != "" {
			_ = os.WriteFile(cfg.TokenFile, []byte(token), 0o600)
		}
		if c := load(); len(c.services)+len(c.externals) != 0 {
			t.Errorf("令牌 %q 不该读得出来", token)
		}
	}
	_ = os.WriteFile(cfg.TokenFile, []byte("gt-1"), 0o600)
	if !whole(load()) {
		t.Error("令牌换回来应当还能读")
	}

	// 升级前留下的是明文：照样能用，并且马上换成加密的。没有令牌时不换，免得重启后没有配置。
	plain, err := proto.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []bool{false, true} {
		_ = os.WriteFile(path, plain, 0o600)
		if _ = os.Remove(cfg.TokenFile); token {
			_ = os.WriteFile(cfg.TokenFile, []byte("gt-1"), 0o600)
		}
		if !whole(load()) || secret() != token {
			t.Errorf("有没有令牌：%v，换成加密的：%v", token, secret())
		}
	}
	if i, err := os.Stat(path); err != nil || i.Mode().Perm() != 0o600 {
		t.Error(i, err)
	}
	// 写坏了的文件不会让网关起不来。
	b, _ := os.ReadFile(path)
	b[len(b)-1] ^= 1
	_ = os.WriteFile(path, b, 0o600)
	if c := load(); len(c.services) != 0 {
		t.Error("改过的文件不该读得出来")
	}
}

func writeCert(t *testing.T, ca *pki.CA, dir string) string {
	t.Helper()
	c, err := ca.ServerCert(nil)
	if err != nil {
		t.Fatal(err)
	}
	k, err := pki.EncodeKey(c.PrivateKey.(crypto.Signer))
	if err != nil {
		t.Fatal(err)
	}
	x, _ := x509.ParseCertificate(c.Certificate[0])
	pemCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]})
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), k, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), pemCert, 0o600); err != nil {
		t.Fatal(err)
	}
	return x.SerialNumber.String()
}

// 换证书不用重启；换坏了继续用旧的；已有连接不受影响。
func TestTLSReload(t *testing.T) {
	dir := t.TempDir()
	ca, err := pki.LoadOrCreate(filepath.Join(dir, "pki"))
	if err != nil {
		t.Fatal(err)
	}
	first := writeCert(t, ca, dir)
	addr, _ := start(t, Config{Server: "https://127.0.0.1:1", CAFile: "x", TokenFile: "x", DataDir: filepath.Join(dir, "d"), TLSCert: filepath.Join(dir, "tls.crt"), TLSKey: filepath.Join(dir, "tls.key"), CertCheck: 20 * time.Millisecond})
	serial := func() string {
		c, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: ca.Pool(), ServerName: "localhost", MinVersion: tls.VersionTLS12})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		return c.ConnectionState().PeerCertificates[0].SerialNumber.String()
	}
	if serial() != first {
		t.Fatal("证书不对")
	}
	old := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca.Pool(), ServerName: "localhost", MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}}
	get := func() *http.Response {
		r, err := old.Get("https://" + addr + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		return r
	}
	get()
	_ = os.WriteFile(filepath.Join(dir, "tls.crt"), []byte("坏的"), 0o600)
	time.Sleep(100 * time.Millisecond)
	if serial() != first {
		t.Fatal("新证书不可用时应继续用旧的")
	}
	second := writeCert(t, ca, dir)
	wait(t, "换上新证书", func() bool { return serial() == second })
	if got := get().TLS.PeerCertificates[0].SerialNumber.String(); got != first {
		t.Error("已有连接应继续使用")
	}
	if err := Run(t.Context(), Config{DataDir: dir, TLSCert: "只有一个"}); err == nil {
		t.Error("应该报错")
	}
}

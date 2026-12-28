// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/testdb"
)

// instance 是一个控制面实例。
type instance struct {
	s    *Server
	url  string
	stop func()
}

func startInstance(t *testing.T, db, dir string) *instance {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	url := "https://" + ln.Addr().String()
	s, err := New(ctx, Config{DataDir: dir, DatabaseURL: db, PublicURL: "https://lb.test", AdvertiseURL: url, Tick: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	tc, err := s.tlsConfig()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln, tc) }()
	stopped := false
	i := &instance{s: s, url: url}
	i.stop = func() {
		if !stopped {
			stopped = true
			cancel()
			if err := <-done; err != nil {
				slog.Debug("控制面退出", "err", err)
			}
			s.Close()
		}
	}
	t.Cleanup(i.stop)
	return i
}

func waitFor(t *testing.T, d time.Duration, what string, ok func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for time.Since(start) < d {
		if ok() {
			return time.Since(start)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s 内没有等到：%s", d, what)
	return 0
}

func TestLeaderFailover(t *testing.T) { // 2-E1
	db, dir := testdb.URL(t), t.TempDir()
	a := startInstance(t, db, dir)
	waitFor(t, 10*time.Second, "第一个实例成为主", func() bool { return a.s.term() != nil })
	b := startInstance(t, db, dir)
	time.Sleep(3 * leaderRetry / 2)
	if b.s.term() != nil {
		t.Fatal("同时有两个主实例")
	}
	health := func(i *instance, path string) int {
		c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		r, err := c.Get(i.url + path)
		if err != nil {
			return 0
		}
		_ = r.Body.Close()
		return r.StatusCode
	}
	if x, y, z := health(a, "/healthz/leader"), health(b, "/healthz/leader"), health(b, "/healthz"); x != 200 || y != 503 || z != 200 {
		t.Fatalf("健康检查得到 %d %d %d", x, y, z)
	}
	// 备实例也能提供管理接口：登录、读、写都转给主实例，审计里是真实的来源地址。
	pw, err := ResetPassword(t.Context(), a.s.db, AdminUser)
	if err != nil {
		t.Fatal(err)
	}
	cl := &cluster{t: t, s: b.s, addr: strings.TrimPrefix(b.url, "https://")}
	admin := cl.login(AdminUser, pw)
	admin.ok("PUT", "/secrets/x", api.SecretInput{Type: api.SecretToken, Value: "v"}, nil)
	var logs []api.AuditLog
	admin.ok("GET", "/audit-logs", nil, &logs)
	if len(logs) == 0 || logs[0].Source != "127.0.0.1" {
		t.Fatalf("审计日志：%+v", logs)
	}
	// 伪造的来源地址不采信。
	req, _ := http.NewRequest("POST", a.url+"/api/v1/login", strings.NewReader(`{"username":"nobody","password":"x"}`))
	req.Header.Set(headerPeer, "wrong")
	req.Header.Set(headerClientIP, "9.9.9.9")
	if r, err := admin.http.Do(req); err != nil {
		t.Fatal(err)
	} else {
		_ = r.Body.Close()
	}
	admin.ok("GET", "/audit-logs", nil, &logs)
	for _, l := range logs {
		if l.Source == "9.9.9.9" {
			t.Fatal("采信了伪造的来源地址")
		}
	}
	old := a.s.term().fencing
	servers, err := b.s.servers(t.Context())
	if err != nil || len(servers) != 2 {
		t.Fatalf("登记的实例：%v %v", servers, err)
	}

	a.stop()
	d := waitFor(t, 30*time.Second, "备实例接管", func() bool { return b.s.term() != nil })
	t.Logf("%s 后接管", d.Round(10*time.Millisecond))
	if n := b.s.term().fencing; n <= old {
		t.Fatalf("令牌没有加大：%d → %d", old, n)
	}
	admin.ok("PUT", "/secrets/y", api.SecretInput{Type: api.SecretToken, Value: "v"}, nil)
}

// dropLeader 断开主实例持有锁的那条数据库连接，效果和重启数据库一样：主实例会退下。
func dropLeader(t testing.TB, s *Server) {
	t.Helper()
	if _, err := s.db.Exec(t.Context(), `SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype='advisory' AND objid=$1 AND granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`, leaderLock); err != nil {
		t.Fatal(err)
	}
}

// listModels 用一个密钥问网关有哪些模型，返回状态码；网关还不认识这个密钥时是 401。
func listModels(t testing.TB, gw, key string) int {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, gw+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	_ = r.Body.Close()
	return r.StatusCode
}

// 只有一个控制面时，数据库断一下，它会退下再当选。网关要跟着重连，否则看着连着，却再也收不到新配置。
func TestGatewayAfterReelection(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.startGateway()
	old := c.key(api.ApiKeyInput{Name: "before"})
	eventually(t, 10*time.Second, "网关收到密钥", func() bool { return listModels(t, c.gw, old) == http.StatusOK })
	first := c.s.term()
	dropLeader(t, c.s)
	eventually(t, 15*time.Second, "退下", func() bool { return first.ctx.Err() != nil })
	eventually(t, 15*time.Second, "重新当选", func() bool { return c.s.term() != nil })
	k := c.key(api.ApiKeyInput{Name: "after"})
	eventually(t, 15*time.Second, "网关收到新密钥", func() bool { return listModels(t, c.gw, k) == http.StatusOK })
	if code := listModels(t, c.gw, old); code != http.StatusOK {
		t.Fatalf("原来的密钥得到 %d", code)
	}
}

// 主实例的数据库连接断了：锁被别人拿走，它必须退下，晚到的写入要失败，网关要去连新主。
func TestLeaderLosesDatabase(t *testing.T) { // 2-E1
	db, dir := testdb.URL(t), t.TempDir()
	a := startInstance(t, db, dir)
	waitFor(t, 10*time.Second, "第一个实例成为主", func() bool { return a.s.term() != nil })
	first := a.s.term()
	b := startInstance(t, db, dir)
	pw, err := ResetPassword(t.Context(), a.s.db, AdminUser)
	if err != nil {
		t.Fatal(err)
	}
	cl := &cluster{t: t, s: b.s, dir: dir, addr: strings.TrimPrefix(b.url, "https://")}
	cl.admin = cl.login(AdminUser, pw)
	gw := cl.gatewayAt("gw-a", strings.TrimPrefix(a.url, "https://"))
	waitFor(t, 10*time.Second, "网关连上旧主", func() bool { _, n := a.s.gateways.inflight(); return n == 1 })
	dropLeader(t, b.s)
	waitFor(t, 15*time.Second, "旧主退下", func() bool { return first.ctx.Err() != nil })
	waitFor(t, 15*time.Second, "有新的主实例", func() bool { return a.s.term() != nil || b.s.term() != nil })
	if a.s.term() != nil && b.s.term() != nil {
		t.Fatal("同时有两个主实例")
	}
	k := cl.key(api.ApiKeyInput{Name: "after"})
	waitFor(t, 15*time.Second, "网关跟着连上新主，收到新密钥", func() bool { return listModels(t, "http://"+gw, k) == http.StatusOK })
	// 模拟旧主晚到的写入：它还拿着旧令牌。
	stale := &Server{db: a.s.db}
	stale.lead.Store(first)
	err = stale.locked(t.Context(), func(pgx.Tx) error { t.Error("旧主的写入没有被拦下"); return nil })
	if err == nil || !strings.Contains(err.Error(), "切换") {
		t.Fatalf("得到 %v", err)
	}
	if os.Getenv("YAIHUB_TEST_DB") == "" {
		t.Log("用的是临时数据库")
	}
}

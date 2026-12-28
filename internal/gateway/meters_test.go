// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

// standIn 启动假控制面和一个连着它的网关。
func standIn(t *testing.T, cfg Config) (c *control, url string) {
	t.Helper()
	dir := t.TempDir()
	ca, err := pki.LoadOrCreate(filepath.Join(dir, "pki"))
	if err != nil {
		t.Fatal(err)
	}
	c = &control{send: make(chan *pb.GatewayUpdate, 16)}
	server, stop := c.start(t, ca, "127.0.0.1:0")
	t.Cleanup(stop)
	cfg.ID, cfg.Server, cfg.CAFile, cfg.TokenFile, cfg.DataDir = "gw", "https://"+server, filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token"), filepath.Join(dir, "data")
	_ = os.WriteFile(cfg.CAFile, ca.PEM, 0o600)
	_ = os.WriteFile(cfg.TokenFile, []byte("gt-1"), 0o600)
	addr, _ := start(t, cfg)
	wait(t, "连上", c.get(func() bool { return c.hellos == 1 }))
	return c, "http://" + addr
}

func (c *control) status(version int64, at time.Time) {
	c.send <- &pb.GatewayUpdate{Kind: &pb.GatewayUpdate_Status{Status: &pb.SnapshotStatus{Version: version, BuiltUnixMs: at.UnixMilli()}}}
}

func (c *control) connections() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hellos
}

// 看着还连着，其实收不到新配置：断开重连。
func TestReconnectWhenBehind(t *testing.T) { // 2-K3
	r := newRig(t)
	r.snap.Version = 5
	t.Run("很久没有消息", func(t *testing.T) {
		c, _ := standIn(t, Config{QuietFor: 500 * time.Millisecond})
		c.snapshot(r.snap)
		for range 6 { // 一直有消息就不断开，配置没变也一样
			c.status(5, time.Now())
			time.Sleep(150 * time.Millisecond)
		}
		if n := c.connections(); n != 1 {
			t.Fatal("不该重连", n)
		}
		wait(t, "没有消息之后重连", func() bool { return c.connections() == 2 })
	})
	t.Run("该有的版本没有收到", func(t *testing.T) {
		c, _ := standIn(t, Config{})
		c.snapshot(r.snap)
		c.status(5, time.Now())
		c.status(6, time.Now()) // 快照可能还在路上
		time.Sleep(200 * time.Millisecond)
		if n := c.connections(); n != 1 {
			t.Fatal("快照可能在路上，不该马上重连", n)
		}
		c.status(6, time.Now())
		wait(t, "重连", func() bool { return c.connections() == 2 })
	})
	t.Run("旧版控制面不报状态", func(t *testing.T) {
		c, _ := standIn(t, Config{QuietFor: 300 * time.Millisecond})
		c.snapshot(r.snap)
		time.Sleep(time.Second)
		if n := c.connections(); n != 1 {
			t.Fatal("不该重连", n)
		}
	})
}

func TestMeters(t *testing.T) { // 2-K3
	r := newRig(t)
	r.engine("dep", engine.Config{TTFT: 20 * time.Millisecond, TokenInterval: time.Millisecond})
	r.replica("gone", dead)
	r.snap.Version, r.snap.MetricsToken = 3, "ym-1"
	r.snap.Services = append(r.snap.Services, &pb.GwService{Name: "lost", Targets: []*pb.GwTarget{{Deployment: "gone", Weight: 1}}})
	r.snap.Keys = append(r.snap.Keys, &pb.GwKey{Id: "bench-key", Hash: wire.HashKey("yk-bench"), Benchmark: true})
	c, url := standIn(t, Config{MetricsListen: "127.0.0.1:0"})
	at := "http://127.0.0.1:" + strconv.Itoa(int(c.hello.MetricsPort)) + "/metrics"
	scrape := func(token string) (int, string) {
		req, _ := http.NewRequestWithContext(t.Context(), "GET", at, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, "\n" + string(b)
	}
	if code, _ := scrape(""); code != 401 {
		t.Error("还没有令牌时应当拒绝", code)
	}
	c.snapshot(r.snap)
	wait(t, "能抓取", func() bool { code, _ := scrape("ym-1"); return code == 200 })
	if code, out := scrape("gt-1"); code != 401 || strings.Contains(out, "yaihub_") {
		t.Error("别的令牌应当拒绝", code)
	}

	send := func(key, model, more string) {
		req, _ := http.NewRequestWithContext(t.Context(), "POST", url+"/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"user":"someone","messages":[{"role":"user","content":"hi"}]%s}`, model, more)))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-Request-Id", "my-request")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	send(userKey, "svc", "")
	send(userKey, "svc", `,"stream":true`)
	send(userKey, "lost", "")
	send(userKey, "made-up-"+strings.Repeat("x", 9), "") // 编出来的服务名不能变成标签
	send("yk-wrong", "svc", "")
	send("yk-bench", "svc", "") // 压测不算
	c.status(3, time.Unix(1_900_000_000, 0))
	var out string
	for _, want := range []string{
		`yaihub_gateway_requests_total{deployment="dep",result="ok",service="svc",status="2xx"} 2`,
		`yaihub_gateway_requests_total{deployment="gone",result="replica_unreachable",service="lost",status="5xx"} 1`,
		`yaihub_gateway_requests_total{deployment="",result="model_not_found",service="",status="4xx"} 1`,
		`yaihub_gateway_requests_total{deployment="",result="invalid_api_key",service="",status="4xx"} 1`,
		`yaihub_gateway_first_token_seconds_count{deployment="dep",service="svc"} 1`,
		`yaihub_gateway_request_seconds_count{deployment="dep",service="svc"} 2`,
		`yaihub_gateway_inflight_requests{deployment="dep"} 0`,
		`yaihub_gateway_replicas{deployment="gone"} 1`,
		`yaihub_gateway_ejected_replicas{deployment="gone"} 1`,
		`yaihub_gateway_ejected_replicas{deployment="dep"} 0`,
		`yaihub_gateway_connected 1`,
		`yaihub_gateway_snapshot_timestamp_seconds 1.9e+09`,
	} {
		wait(t, want, func() bool { _, out = scrape("ym-1"); return strings.Contains(out, "\n"+want+"\n") })
	}
	if !regexp.MustCompile(`yaihub_gateway_tokens_total\{deployment="dep",direction="output",service="svc"\} [1-9]`).MatchString(out) {
		t.Error("没有 token 数")
	}
	for _, x := range []string{"k1", "someone", "my-request", "made-up", "bench-key", userKey} {
		if strings.Contains(out, `"`+x) {
			t.Error("标签里不该有", x)
		}
	}

	r.snap.Version, r.snap.Services = 4, r.snap.Services[:1]
	c.snapshot(r.snap)
	wait(t, "服务删掉后，它的序列也没有了", func() bool { _, out = scrape("ym-1"); return !strings.Contains(out, `"lost"`) })
	if !strings.Contains(out, `result="ok",service="svc",status="2xx"} 2`) {
		t.Error("别的服务的计数不该变")
	}
}

// 在排队的请求数按服务给出，排完了回到 0。
func TestQueuedMeter(t *testing.T) { // 2-M1
	r := newRig(t)
	r.engine("dep", engine.Config{TTFT: 500 * time.Millisecond, Tokens: 1})
	r.deployment("dep").MaxInflight = 1
	r.snap.Services[0].MaxQueue = ptr(int32(5))
	r.snap.Version, r.snap.MetricsToken = 3, "ym-1"
	c, url := standIn(t, Config{MetricsListen: "127.0.0.1:0"})
	c.snapshot(r.snap)
	get := func(method, at, token, body string) string {
		req, _ := http.NewRequestWithContext(t.Context(), method, at, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return ""
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return "\n" + string(b)
	}
	queued := func(n int) func() bool {
		return func() bool {
			out := get("GET", "http://127.0.0.1:"+strconv.Itoa(int(c.hello.MetricsPort))+"/metrics", "ym-1", "")
			return strings.Contains(out, fmt.Sprintf("\nyaihub_gateway_queued_requests{service=\"svc\"} %d\n", n))
		}
	}
	wait(t, "没有人排队", queued(0))
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() { get("POST", url+"/v1/chat/completions", userKey, `{"model":"svc","messages":[]}`) })
	}
	wait(t, "两个在排队", queued(2))
	wg.Wait()
	wait(t, "排完了", queued(0))
}

// 对外用证书时，指标里有它的到期时间。
func TestCertificateExpiry(t *testing.T) { // 2-K4
	dir := t.TempDir()
	ca, err := pki.LoadOrCreate(filepath.Join(dir, "pki"))
	if err != nil {
		t.Fatal(err)
	}
	writeCert(t, ca, dir)
	c, _ := standIn(t, Config{MetricsListen: "127.0.0.1:0", TLSCert: filepath.Join(dir, "tls.crt"), TLSKey: filepath.Join(dir, "tls.key")})
	c.snapshot(&pb.GatewaySnapshot{Version: 1, MetricsToken: "ym-1"})
	x, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	want := "\nyaihub_gateway_certificate_expiry_timestamp_seconds " + strconv.FormatFloat(float64(x.Leaf.NotAfter.Unix()), 'g', -1, 64) + "\n"
	wait(t, "有到期时间", func() bool {
		req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://127.0.0.1:"+strconv.Itoa(int(c.hello.MetricsPort))+"/metrics", nil)
		req.Header.Set("Authorization", "Bearer ym-1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return strings.Contains(string(b), want)
	})
}

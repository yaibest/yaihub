// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/gateway"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/simnode"
)

// tunnel 是可以随时切断的 TCP 转发，用来模拟网关连不上控制面。
type tunnel struct {
	addr, to string
	mu       sync.Mutex
	ln       net.Listener
	conns    []net.Conn
}

func newTunnel(t *testing.T, to string) *tunnel {
	x := &tunnel{addr: "127.0.0.1:0", to: to}
	x.open(t)
	t.Cleanup(x.cut)
	return x
}

// open 开始转发；切断以后再开，地址不变。
func (x *tunnel) open(t *testing.T) {
	ln, err := net.Listen("tcp", x.addr)
	if err != nil {
		t.Fatal(err)
	}
	x.mu.Lock()
	x.ln, x.addr = ln, ln.Addr().String()
	x.mu.Unlock()
	go func() {
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", x.to)
			if err != nil {
				_ = a.Close()
				continue
			}
			x.mu.Lock()
			x.conns = append(x.conns, a, b)
			x.mu.Unlock()
			go func() { _, _ = io.Copy(a, b); _ = a.Close() }()
			go func() { _, _ = io.Copy(b, a); _ = b.Close() }()
		}
	}()
}

func (x *tunnel) cut() {
	x.mu.Lock()
	defer x.mu.Unlock()
	_ = x.ln.Close()
	for _, c := range x.conns {
		_ = c.Close()
	}
}

// gatewayAt 启动一个网关，返回地址。
func (c *cluster) gatewayAt(id, server string, pool ...string) string {
	c.t.Helper()
	addr, _ := c.gatewayWith(id, server, pool...)
	return addr
}

// gatewayWith 启动一个网关，返回地址和让它正常退出的函数。
func (c *cluster) gatewayWith(id, server string, pool ...string) (addr string, stop func()) {
	c.t.Helper()
	return c.gatewayIn(c.t.TempDir(), id, server, pool...)
}

// gatewayIn 同上，数据目录由调用方给。
func (c *cluster) gatewayIn(data, id, server string, pool ...string) (addr string, stop func()) {
	c.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan string, 1), make(chan error, 1)
	go func() {
		done <- gateway.Run(ctx, gateway.Config{ID: id, Pool: strings.Join(pool, ""), Listen: "127.0.0.1:0", Server: "https://" + server, VoiceSweep: 200 * time.Millisecond, MetricsListen: "127.0.0.1:0",
			CAFile: filepath.Join(c.dir, "gateway", "ca.crt"), TokenFile: filepath.Join(c.dir, "gateway", "token"), DataDir: data, OnListen: func(a net.Addr) { ready <- a.String() }})
	}()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			c.t.Error(err)
		}
	})
	c.t.Cleanup(stop)
	select {
	case a := <-ready:
		return a, stop
	case err := <-done:
		c.t.Fatal(err)
		return "", stop
	}
}

func (c *cluster) key(in api.ApiKeyInput) string {
	c.t.Helper()
	var k api.ApiKeyCreated
	c.admin.ok("POST", "/api-keys", in, &k)
	return k.Key
}

// callers 供很多调用方同时发请求：连接留着重复用，免得把本机的端口用光。
var callers = &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1000}}

// ask 发一个对话请求，返回状态码和用掉的 token 数。
func ask(gw, key, model string) (int, int64) {
	req, _ := http.NewRequest("POST", "http://"+gw+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	r, err := callers.Do(req)
	if err != nil {
		return 0, 0
	}
	defer func() { _ = r.Body.Close() }()
	var o struct {
		Usage struct {
			Total int64 `json:"total_tokens"`
		}
	}
	_ = json.NewDecoder(r.Body).Decode(&o)
	return r.StatusCode, o.Usage.Total
}

// flood 同时从几个网关打请求，返回放行的请求数和它们的 token 数。
func flood(t *testing.T, gws []string, key, model string, each int) (passed, tokens int64) {
	var ok, tk atomic.Int64
	var wg sync.WaitGroup
	for _, g := range gws {
		for range 8 {
			wg.Go(func() {
				for range each / 8 {
					switch c, n := ask(g, key, model); c {
					case 200:
						ok.Add(1)
						tk.Add(n)
					case 429:
					default:
						t.Errorf("意外的状态码 %d", c)
					}
				}
			})
		}
	}
	wg.Wait()
	return ok.Load(), tk.Load()
}

// roomInMinute 等到这一分钟里还有足够的时间，避免测试跨过计数窗口。
func roomInMinute(need time.Duration) {
	if left := time.Until(time.Now().Truncate(time.Minute).Add(time.Minute)); left < need {
		time.Sleep(left + 100*time.Millisecond)
	}
}

func within(got, want int64) bool { return got*10 >= want*9 && got*10 <= want*11 }

// 两个网关共享计数，误差不超过 10%；断开后按本地份额限流；两个项目互不影响。
func TestSharedLimits(t *testing.T) {
	t.Parallel()
	// 公布的地址连不上，网关只能走隧道；否则切断后它会按快照里的地址直接连回来。
	const lost = "https://127.0.0.1:1"
	c := newCluster(t, func(c *Config) { c.AdvertiseURL = lost })
	c.fakeEngine()
	a := c.admin
	c.node(simnode.Config{Name: "gpu-01", Devices: 4, Engines: true})
	eventually(t, 5*time.Second, "上线", func() bool { return len(c.s.nodes.online()) == 1 })
	a.ok("POST", "/projects", api.ProjectInput{Name: "team-a", Limits: api.Limits{Rpm: 60}}, nil)
	a.ok("POST", "/projects", api.ProjectInput{Name: "team-b"}, nil)
	c.deploy("demo", 2)
	target := api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "demo", Weight: 100}}}
	a.ok("POST", "/services", api.ServiceInput{Name: "svc", Spec: target}, nil)
	for _, p := range []string{"team-a", "team-b"} {
		a.ok("POST", "/deployments", api.DeploymentInput{Name: "dep-" + p, Project: p, Replicas: ptr(1), Spec: localSpec()}, nil)
		a.ok("POST", "/services", api.ServiceInput{Name: "svc-" + p, Project: p, Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "dep-" + p, Weight: 1}}}}, nil)
	}
	rpm, one := c.key(api.ApiKeyInput{Name: "rpm", Rpm: 200}), c.key(api.ApiKeyInput{Name: "one", Rpm: 200})
	tpm := c.key(api.ApiKeyInput{Name: "tpm", Tpm: 4000})
	off := c.key(api.ApiKeyInput{Name: "off", Rpm: 100})
	ses := c.key(api.ApiKeyInput{Name: "ses", MaxSessions: 4})
	small := c.key(api.ApiKeyInput{Name: "small", Rpm: 10})
	ka, kb := c.key(api.ApiKeyInput{Name: "a", Project: "team-a"}), c.key(api.ApiKeyInput{Name: "b", Project: "team-b"})
	tun := newTunnel(t, c.addr)
	gws := []string{c.gatewayAt("gw-a", tun.addr), c.gatewayAt("gw-b", tun.addr)}
	for _, s := range []string{"demo", "dep-team-a", "dep-team-b"} {
		c.waitState(s, api.DepRunning)
	}
	probe := c.key(api.ApiKeyInput{Name: "probe"})
	pb := c.key(api.ApiKeyInput{Name: "pb", Project: "team-b"})
	eventually(t, 10*time.Second, "两个网关都能用", func() bool {
		for _, g := range gws {
			if x, _ := ask(g, probe, "svc"); x != 200 {
				return false
			}
			if x, _ := ask(g, pb, "svc-team-b"); x != 200 {
				return false
			}
		}
		return true
	})
	eventually(t, 5*time.Second, "快照里有控制面地址", func() bool {
		c.s.gateways.mu.Lock()
		defer c.s.gateways.mu.Unlock()
		v := c.s.gateways.views[""]
		return v != nil && slices.Contains(v.snapshot.Servers, lost)
	})
	roomInMinute(40 * time.Second)

	n, _ := flood(t, gws, rpm, "svc", 240)
	t.Logf("每分钟 200 个请求，两个网关共放行 %d", n)
	if !within(n, 200) {
		t.Error("误差超过 10%")
	}
	n, _ = flood(t, gws[:1], one, "svc", 320)
	t.Logf("流量全在一个网关上时放行 %d", n)
	if !within(n, 200) {
		t.Error("误差超过 10%")
	}
	_, tk := flood(t, gws, tpm, "svc", 400)
	t.Logf("每分钟 4000 token，两个网关共用掉 %d", tk)
	if !within(tk, 4000) {
		t.Error("误差超过 10%")
	}
	// 两个项目：一个打满自己的上限，另一个不受影响。
	n, _ = flood(t, gws, ka, "svc-team-a", 80)
	m, _ := flood(t, gws, kb, "svc-team-b", 80)
	t.Logf("team-a 上限 60，放行 %d；team-b 不限，放行 %d", n, m)
	if n < 54 || n > 66 || m != 160 {
		t.Error("项目之间互相影响，或误差超过 10%")
	}
	// 很小的上限：不能超出，也不能误拒太多。
	n, _ = flood(t, gws, small, "svc", 40)
	t.Logf("每分钟 10 个请求，两个网关共放行 %d", n)
	if n < 9 || n > 10 {
		t.Error("小上限的误差超过 10%")
	}
	// 会话数：8 个同时建立，正好放行 4 个。
	var open atomic.Int32
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			w, r, err := dial(t, gws[i%2], ses, "svc")
			if err == nil {
				open.Add(1)
				t.Cleanup(func() { _ = w.CloseNow() })
			} else if r == nil || r.StatusCode != 429 {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := open.Load(); n != 4 {
		t.Errorf("会话上限 4，放行 %d", n)
	}
	t.Logf("会话上限 4，8 个同时建立时放行 %d", open.Load())

	roomInMinute(20 * time.Second)
	tun.cut()
	time.Sleep(300 * time.Millisecond)
	for _, g := range gws {
		if n, _ := flood(t, []string{g}, off, "svc", 160); n != 50 {
			t.Errorf("断开后每个网关应放行上限的一半 50，得到 %d", n)
		}
	}
}

func dial(t *testing.T, gw, key, service string) (*websocket.Conn, *http.Response, error) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return websocket.Dial(ctx, "ws://"+gw+"/v1/realtime?model="+service, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
}

// 滚动更新时已有会话照常工作，到时限先收到关闭通知；会话数能在副本和服务上看到。
func TestSessionsSurviveRollout(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	c.node(simnode.Config{Name: "gpu-01", Devices: 4, Engines: true})
	eventually(t, 5*time.Second, "上线", func() bool { return len(c.s.nodes.online()) == 1 })
	spec := localSpec()
	spec.MaxSessions, spec.DrainTimeout = 1, "6s"
	a.ok("POST", "/deployments", api.DeploymentInput{Name: "asr", Replicas: ptr(1), Spec: spec}, nil)
	a.ok("POST", "/services", api.ServiceInput{Name: "live", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "asr", Weight: 1}}}}, nil)
	key := c.key(api.ApiKeyInput{Name: "k"})
	gw := c.gatewayAt("gw-a", c.addr)
	c.waitState("asr", api.DepRunning)
	var w *websocket.Conn
	eventually(t, 10*time.Second, "建立会话", func() (ok bool) { var err error; w, _, err = dial(t, gw, key, "live"); return err == nil })
	defer func() { _ = w.CloseNow() }()
	if _, _, err := w.Read(t.Context()); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "会话数上报", func() bool {
		var v api.Service
		a.ok("GET", "/services/live", nil, &v)
		return c.replicas("asr")[0].Sessions == 1 && v.Sessions == 1
	})
	if _, r, err := dial(t, gw, key, "live"); err == nil || r == nil || r.StatusCode != 429 {
		t.Fatal("满了应立即拒绝", err)
	}
	old := c.replicas("asr")[0].Id
	d := c.deployment("asr")
	spec.Env = map[string]string{"X": "1"}
	a.ok("PUT", "/deployments/asr", api.DeploymentInput{Name: "asr", Version: d.Version, Replicas: ptr(1), Spec: spec}, nil)
	var end time.Time
	eventually(t, 15*time.Second, "旧副本开始排空", func() bool {
		for _, r := range c.replicas("asr") {
			if r.Id == old && r.State == api.ReplicaDraining {
				end = r.DrainDeadline
				return true
			}
		}
		return false
	})
	for range 5 { // 排空期间会话照常工作
		if err := w.Write(t.Context(), websocket.MessageBinary, []byte("ping")); err != nil {
			t.Fatal(err)
		}
		if _, b, err := w.Read(t.Context()); err != nil || string(b) != "ping" {
			t.Fatal(string(b), err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	eventually(t, 5*time.Second, "新会话去新副本", func() bool {
		x, _, err := dial(t, gw, key, "live")
		if err == nil {
			_ = x.CloseNow()
		}
		return err == nil
	})
	_, _, err := w.Read(t.Context())
	var ce websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != websocket.StatusGoingAway || ce.Reason == "" {
		t.Fatal(err)
	}
	if left := time.Until(end); left < 0 || left > 3*time.Second {
		t.Fatalf("应在期限前不久收到通知，还剩 %v", left)
	}
}

func voiceForm(fields map[string]string, audio []byte) (io.Reader, string) {
	var b bytes.Buffer
	f := multipart.NewWriter(&b)
	for k, v := range fields {
		_ = f.WriteField(k, v)
	}
	w, _ := f.CreateFormFile("audio", "a.wav")
	_, _ = w.Write(audio)
	_ = f.Close()
	return &b, f.FormDataContentType()
}

func (x *client) upload(want int, fields map[string]string, audio []byte) string {
	x.t.Helper()
	b, kind := voiceForm(fields, audio)
	req, _ := http.NewRequest("POST", x.base+"/voices", b)
	req.Header.Set("Content-Type", kind)
	req.Header.Set("Authorization", "Bearer "+x.token)
	r, err := x.http.Do(req)
	if err != nil {
		x.t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	out, _ := io.ReadAll(r.Body)
	if r.StatusCode != want {
		x.t.Fatalf("上传音色：期望 %d，得到 %d %s", want, r.StatusCode, out)
	}
	return string(out)
}

func TestVoiceLifecycle(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	c.fakeEngine()
	a := c.admin
	node := c.node(simnode.Config{Name: "gpu-01", Devices: 4, Engines: true})
	eventually(t, 5*time.Second, "上线", func() bool { return len(c.s.nodes.online()) == 1 })
	c.deploy("tts", 1)
	a.ok("POST", "/services", api.ServiceInput{Name: "say", Spec: api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "tts", Weight: 1}}}}, nil)
	a.ok("POST", "/projects", api.ProjectInput{Name: "team-b"}, nil)
	for _, u := range []api.UserInput{{Name: "op", Role: api.RoleOperator, Password: "Init-pass-123"}, {Name: "watcher", Role: api.RoleViewer, Password: "Init-pass-123"}, {Name: "outsider", Role: api.RoleOperator, Password: "Init-pass-123", Projects: []string{"team-b"}}} {
		a.ok("POST", "/users", u, nil)
	}
	op, viewer, outsider := c.login("op", "Init-pass-123"), c.login("watcher", "Init-pass-123"), c.login("outsider", "Init-pass-123")

	const secret, text = "SECRET-AUDIO-CONTENT", "这是参考文字原文"
	audio := append([]byte("RIFF\x00\x00\x00\x00WAVE"), bytes.Repeat([]byte(secret), 100)...)
	ok := map[string]string{"name": "Ming", "consent": "小明 2026-12-01 书面同意", "text": text}
	op.upload(400, map[string]string{"name": "Ming"}, audio)
	op.upload(400, ok, []byte("not audio at all"))
	op.upload(400, map[string]string{"name": "a/b", "consent": "x"}, audio)
	op.upload(400, map[string]string{"name": "Ming", "consent": "x", "services": "没有"}, audio)
	op.upload(400, ok, append([]byte("RIFF\x00\x00\x00\x00WAVE"), make([]byte, maxVoiceAudio)...))
	viewer.upload(403, ok, audio)
	op.upload(201, ok, audio)
	outsider.upload(409, ok, audio)

	var v api.Voice
	viewer.ok("GET", "/voices/Ming", nil, &v)
	if v.UploadedBy != "op" || v.Text != "" || v.ContentType != "audio/wav" || v.Consent == "" {
		t.Fatalf("%+v", v)
	}
	op.ok("GET", "/voices/Ming", nil, &v)
	if v.Text != text {
		t.Fatalf("%+v", v)
	}
	viewer.fails(403, "GET", "/voices/Ming/audio", nil)
	outsider.fails(404, "GET", "/voices/Ming", nil)
	outsider.fails(404, "GET", "/voices/Ming/audio", nil)
	if code, b := op.do("GET", "/voices/Ming/audio", nil); code != 200 || !bytes.Equal(b, audio) {
		t.Fatal(code, len(b))
	}
	var logs int
	if err := c.s.db.QueryRow(t.Context(), `SELECT count(*) FROM audit_logs WHERE actor='op' AND object='voice/Ming' AND action='GET /voices/{name}/audio'`).Scan(&logs); err != nil || logs != 1 {
		t.Fatal("下载没有记审计", logs, err)
	}
	// 落盘的内容是密文。
	files := 0
	_ = filepath.WalkDir(filepath.Join(c.dir, "voices"), func(p string, d fs.DirEntry, _ error) error {
		if d.Type().IsRegular() {
			files++
			if b, _ := os.ReadFile(p); bytes.Contains(b, []byte(secret)) {
				t.Error("音频没有加密")
			}
		}
		return nil
	})
	if files != 1 {
		t.Error("文件数不对", files)
	}
	c.noLeaks(text)

	gw := c.gatewayAt("gw-a", c.addr)
	key := c.key(api.ApiKeyInput{Name: "app"})
	c.waitState("tts", api.DepRunning)
	say := func() int {
		req, _ := http.NewRequest("POST", "http://"+gw+"/v1/audio/speech", strings.NewReader(`{"model":"say","input":"hi","voice":"ming"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		return r.StatusCode
	}
	voices := func() (out []string) {
		for _, m := range node.Members() {
			if m.Engine != nil {
				out = append(out, m.Engine.Voices()...)
			}
		}
		return out
	}
	eventually(t, 10*time.Second, "用上传的音色合成", func() bool { return say() == 200 })
	if len(voices()) != 1 {
		t.Fatal(voices())
	}
	// 副本重启：引擎换成新的，音色自动补上。
	r := c.replicas("tts")[0]
	a.ok("POST", "/deployments/tts/replicas/"+r.Id+"/restart", nil, nil)
	eventually(t, 10*time.Second, "引擎重启后音色没了", func() bool { return len(voices()) == 0 })
	eventually(t, 15*time.Second, "重启后仍能合成", func() bool { return say() == 200 && len(voices()) == 1 })
	eventually(t, 10*time.Second, "记录谁使用", func() bool {
		op.ok("GET", "/voices/Ming", nil, &v)
		return len(v.Usage) == 1 && v.Usage[0].KeyName == "app" && v.Requests >= 2 && v.LastUsedAt != nil
	})
	// 同名替换：旧音频删除，引擎里换成新的。
	before := voices()
	op.upload(201, ok, append([]byte("fLaC"), 1, 2, 3))
	eventually(t, 10*time.Second, "替换后使用新的", func() bool {
		return say() == 200 && len(voices()) == 1 && !slices.Equal(voices(), before)
	})
	op.ok("DELETE", "/voices/Ming", nil, nil)
	eventually(t, 10*time.Second, "引擎里也删掉", func() bool { return len(voices()) == 0 })
	if es, _ := os.ReadDir(filepath.Join(c.dir, "voices")); len(es) != 0 {
		t.Error("音频文件没有删除", es)
	}
	if n := say(); n != 400 {
		t.Error("删除后不能再用", n)
	}
	op.fails(404, "GET", "/voices/Ming", nil)
}

// 一个部署加载多个适配器，每个都能作为服务的目标；适配器像模型一样固定版本并下载。
func TestLoRA(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	hub := fakeHub(t)
	c.fakeEngine()
	a := c.admin
	var g api.GlobalSettings
	a.ok("GET", "/settings", nil, &g)
	g.Env.Huggingface.Endpoint = hub
	a.ok("PUT", "/settings", g, nil)
	node := c.node(simnode.Config{Name: "gpu-01", Devices: 4, Engines: true})
	eventually(t, 5*time.Second, "上线", func() bool { return len(c.s.nodes.online()) == 1 })
	spec := localSpec()
	spec.Adapters = []api.Adapter{{Name: "law", Model: api.ModelRef{Source: api.SourceHuggingFace, Id: "org/demo"}}, {Name: "med", Model: api.ModelRef{Source: api.SourceLocal, Id: "/data/models/med"}}}
	bad := spec
	bad.Adapters = []api.Adapter{{Name: "a b", Model: spec.Adapters[1].Model}}
	a.fails(400, "POST", "/deployments", api.DeploymentInput{Name: "llm", Replicas: ptr(1), Spec: bad})
	var pv api.DeploymentPreview
	a.ok("POST", "/deployments/preview", api.DeploymentInput{Name: "llm", Replicas: ptr(1), Spec: spec}, &pv)
	if !strings.Contains(strings.Join(strings.Fields(strings.ReplaceAll(pv.Command, "\\", " ")), " "), "--lora-modules law=/adapters/law med=/adapters/med") {
		t.Fatal(pv.Command)
	}
	a.ok("POST", "/deployments", api.DeploymentInput{Name: "llm", Replicas: ptr(1), Spec: spec}, nil)
	to := func(adapter string) api.ServiceSpec {
		return api.ServiceSpec{Targets: []api.ServiceTarget{{Deployment: "llm", Weight: 1, Adapter: adapter}}}
	}
	a.fails(400, "POST", "/services", api.ServiceInput{Name: "x", Spec: to("没有")})
	for _, n := range []string{"law", "med"} {
		a.ok("POST", "/services", api.ServiceInput{Name: "svc-" + n, Spec: to(n)}, nil)
	}
	a.ok("POST", "/services", api.ServiceInput{Name: "svc-base", Spec: to("")}, nil)
	gw := c.gatewayAt("gw-a", c.addr)
	key := c.key(api.ApiKeyInput{Name: "k"})
	c.waitState("llm", api.DepRunning)
	used := func(service string) string {
		req, _ := http.NewRequest("POST", "http://"+gw+"/v1/chat/completions", strings.NewReader(`{"model":"`+service+`","messages":[]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			return err.Error()
		}
		defer func() { _ = r.Body.Close() }()
		var o struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&o)
		return o.Model
	}
	for s, want := range map[string]string{"svc-law": "law", "svc-med": "med", "svc-base": "llm"} {
		eventually(t, 10*time.Second, s, func() bool { return used(s) == want })
	}
	var pinned api.DeploymentSpec
	_ = json.Unmarshal(node.Manifest().Members[0].SpecJson, &pinned)
	if pinned.Adapters[0].Model.Revision != strings.Repeat("a", 40) || len(node.Manifest().Models) != 1 {
		t.Fatalf("适配器没有固定版本，或没有下发下载任务：%+v %v", pinned.Adapters, node.Manifest().Models)
	}
	d := c.deployment("llm")
	spec.Adapters = spec.Adapters[1:]
	a.fails(409, "PUT", "/deployments/llm", api.DeploymentInput{Name: "llm", Version: d.Version, Replicas: ptr(1), Spec: spec})
}

// 流量形状按天分区，默认留 7 天，更早的整天删掉；后面几天的分区提前建好。
func TestPartitionRetention(t *testing.T) { // 流量形状和请求记录只留 7 天，最终用户的用量留 90 天
	t.Parallel()
	c := newCluster(t, nil)
	keeps := map[string]int{"traffic_shapes": 7, "request_logs": 7, "end_user_days": 90}
	inserts := map[string]string{
		"traffic_shapes": `INSERT INTO traffic_shapes (time, service, deployment, input_tokens, output_tokens, stream) VALUES (now()+make_interval(days => $1), 's', 'd', 1, 1, true)`,
		"request_logs": `INSERT INTO request_logs (time, id, key_id, service, model, endpoint, gateway, deployment, replica_id, replica_index, attempts, status, code, stage, stages, ttft_ms, latency_ms, input_tokens, output_tokens, stream)
			VALUES (now()+make_interval(days => $1), 'r', '', '', '', '', '', '', '', 0, 0, 500, 'x', 'wait', '{}', 0, 0, 0, 0, false)`,
		"end_user_days": `INSERT INTO end_user_days (day, key_id, end_user, service, project) VALUES ((now() AT TIME ZONE 'UTC')::date+$1::int, 'k', 'u', 's', 'p')`,
	}
	days := []int{-100, -92, -89, -20, -9, -6}
	for _, d := range days {
		if err := c.s.ensurePartition(t.Context(), time.Now().AddDate(0, 0, d)); err != nil {
			t.Fatal(err)
		}
		for _, q := range inserts {
			if _, err := c.s.db.Exec(t.Context(), q, d); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := c.s.cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, table := range partitioned {
		left := 0
		for _, d := range append(days, 0, 1) {
			want := -d <= keeps[table]
			if want && d < 0 {
				left++
			}
			var ok bool
			if err := c.s.db.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, table+"_"+time.Now().UTC().AddDate(0, 0, d).Format("20060102")).Scan(&ok); err != nil || ok != want {
				t.Errorf("%s %d 天的分区：存在=%v，应为 %v，%v", table, d, ok, want, err)
			}
		}
		var n int
		if err := c.s.db.QueryRow(t.Context(), `SELECT count(*) FROM `+table).Scan(&n); err != nil || n != left || left == 0 {
			t.Errorf("%s 应只剩 %d 行，得到 %d，%v", table, left, n, err)
		}
	}
}

// API 密钥只存哈希，明文只在创建时返回一次。
func TestApiKeyShownOnce(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	key := c.key(api.ApiKeyInput{Name: "once"})
	var row, list string
	if err := c.s.db.QueryRow(t.Context(), `SELECT row_to_json(k)::text FROM api_keys k WHERE name='once'`).Scan(&row); err != nil {
		t.Fatal(err)
	}
	var keys []map[string]any
	c.admin.ok("GET", "/api-keys", nil, &keys)
	list = fmt.Sprint(keys)
	if !strings.Contains(row, wire.HashKey(key)) || !strings.Contains(list, "once") {
		t.Fatal("没有找到密钥的记录")
	}
	for where, s := range map[string]string{"数据库": row, "列表": list} {
		if strings.Contains(s, key) {
			t.Errorf("%s里有密钥明文", where)
		}
	}
	if strings.Contains(list, wire.HashKey(key)) {
		t.Error("列表里不该有哈希")
	}
}

// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
)

func spec(t *testing.T) *api.EngineVersionSpec {
	t.Helper()
	b, err := os.ReadFile("../engine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	ev, err := catalog.ParseEngineVersion(b)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

type output struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func args(t *testing.T, port int, extra ...string) []string {
	t.Helper()
	dep := &api.DeploymentSpec{Args: extra}
	a, err := catalog.BuildArgs(spec(t), dep, catalog.Vars{ModelPath: t.TempDir(), ServedName: "demo", BindAddr: "127.0.0.1", Port: port, DistPort: 25000, APIKey: "k", DeviceCount: 2, NNodes: 1, Layout: catalog.Layout{TP: 2, PP: 1, DP: 1}})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func vars(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func rules(t *testing.T) []catalog.Rule {
	t.Helper()
	rs, err := catalog.Builtin().Rules()
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func diagnose(t *testing.T, out string) string {
	t.Helper()
	return catalog.Diagnose(rules(t), catalog.SourceContainer, api.PhaseLoad, strings.Split(out, "\n")).Code
}

// 每种失败都要被诊断规则归到同名的类别；规则里每个容器类别也都能模拟出来。
func TestFailures(t *testing.T) {
	can := map[string]bool{}
	for _, code := range FailureCodes() {
		can[code] = true
		if code == "host_oom" { // 诊断依据由节点代理根据容器状态写入，这里只看退出码
			continue
		}
		var out output
		err := Run(t.Context(), args(t, freePort(t)), vars(map[string]string{"FAKE_FAIL": code}), &out, nil)
		if ExitCode(err) == 0 {
			t.Errorf("%s 应该失败", code)
		}
		// 节点代理会在日志后面补上退出码，见 internal/node/launch.go。
		if got := diagnose(t, fmt.Sprintf("%s\n容器已退出，退出码 %d", out.String(), ExitCode(err))); got != code {
			t.Errorf("%s 被归类为 %s\n%s", code, got, out.String())
		}
	}
	for _, r := range rules(t) {
		for _, s := range r.Sources {
			if s == catalog.SourceContainer && !can[r.Code] {
				t.Errorf("规则 %s 没有对应的模拟", r.Code)
			}
		}
	}
}

func TestUnknownArgument(t *testing.T) {
	var out output
	if c := ExitCode(Run(t.Context(), args(t, freePort(t), "--no-such-arg=1"), vars(nil), &out, nil)); c != 2 {
		t.Fatal(c)
	}
	d := catalog.Diagnose(rules(t), catalog.SourceContainer, api.PhaseLoad, strings.Split(out.String(), "\n"))
	if d.Code != "bad_argument" || d.Suggestion.RemoveArgs[0] != "--no-such-arg" {
		t.Fatalf("%+v", d.Diagnosis)
	}
}

func TestPortInUse(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	var out output
	if ExitCode(Run(t.Context(), args(t, l.Addr().(*net.TCPAddr).Port), vars(nil), &out, nil)) == 0 || diagnose(t, out.String()) != "port_in_use" {
		t.Fatal(out.String())
	}
}

func TestFailTimesAndPorts(t *testing.T) {
	g := env(vars(map[string]string{"FAKE_FAIL": "oom", "FAKE_FAIL_TIMES": "2", "FAKE_STATE_DIR": t.TempDir()}))
	for i, want := range []string{"oom", "oom", ""} {
		if got, err := g.shouldFail("20000"); got != want || err != nil {
			t.Fatalf("第 %d 次：%q %v", i+1, got, err)
		}
	}
	for port, want := range map[string]string{"20001": "oom", "20002": ""} {
		if got, _ := env(vars(map[string]string{"FAKE_FAIL": "oom", "FAKE_FAIL_PORTS": "20000,20001"})).shouldFail(port); got != want {
			t.Fatalf("端口 %s：%q", port, got)
		}
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("等不到：" + what)
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	r, err := http.Get(url)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = r.Body.Close() }()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(b)
}

// 启动过程、日志标志、信号切换。
func TestLifecycle(t *testing.T) {
	ev, port := spec(t), freePort(t)
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	ctx, stop := context.WithCancel(t.Context())
	var out output
	sig, done := make(chan os.Signal, 1), make(chan error, 1)
	go func() {
		done <- Run(ctx, args(t, port, "--enable-log-requests"), vars(map[string]string{"FAKE_START_DELAY": "300ms", "FAKE_LOAD_STEPS": "4", "FAKE_KV_USAGE": "0.95"}), &out, sig)
	}()
	waitFor(t, "50% 进度", func() bool { return strings.Contains(out.String(), "50% Completed") })
	if c, _ := get(t, base+"/health"); c != 0 {
		t.Fatalf("加载完成前应拒绝连接，得到 %d", c)
	}
	waitFor(t, "就绪", func() bool { c, _ := get(t, base+ev.Ready.Http); return c == 200 })
	for _, k := range []string{catalog.MarkerLoading, catalog.MarkerProgress, catalog.MarkerLoaded} {
		if !regexp.MustCompile(ev.ProgressMarkers[k]).MatchString(out.String()) {
			t.Errorf("日志里没有标志 %s", k)
		}
	}
	_, m := get(t, base+ev.Metrics.Path)
	for k, name := range ev.Metrics.Map {
		if !strings.Contains(m, "\n"+name) {
			t.Errorf("没有指标 %s（%s）", k, name)
		}
	}
	if !strings.Contains(m, "kv_cache_usage_perc{engine=\"0\",model_name=\"demo\"} 0.95") {
		t.Error(m)
	}
	if c, _ := get(t, base+"/v1/models"); c != 401 {
		t.Errorf("没有密钥应返回 401，得到 %d", c)
	}
	req, _ := http.NewRequestWithContext(t.Context(), "POST", base+"/v1/chat/completions", strings.NewReader(`{"model":"demo","messages":[{"role":"user","content":"secret-prompt"}]}`))
	req.Header.Set("Authorization", "Bearer k")
	req.Header.Set("X-Request-Id", "req-7")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatal(resp, err)
	} else {
		_ = resp.Body.Close()
	}
	if s := out.String(); !strings.Contains(s, "Received request chatcmpl-req-7: params:") || strings.Contains(s, "secret-prompt") { // 2-K2：打开“记录请求编号”之后
		t.Error(s)
	}
	sig <- syscall.SIGUSR1
	waitFor(t, "卡死", func() bool { return strings.Contains(out.String(), "hang=true") })
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func call(t *testing.T, s *httptest.Server, path, contentType, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer k")
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(b)
}

func TestEndpoints(t *testing.T) {
	e := New(Config{Served: "demo", APIKey: "k", Tokens: 3})
	s := httptest.NewServer(e)
	defer s.Close()
	const j = "application/json"
	for path, want := range map[string]string{
		"/v1/chat/completions": `"completion_tokens":3`, "/v1/completions": `"text":" 词0 词1 词2"`, "/v1/embeddings": `"embedding"`,
		"/v1/rerank": `"relevance_score"`, "/v1/audio/speech": "RIFF", "/v1/responses": `"output_tokens":3`, "/v1/messages": `"end_turn"`, "/v1/images/generations": `"b64_json":"iVBOR`,
	} {
		if c, b := call(t, s, path, j, `{"model":"demo","input":"x","documents":["a"]}`); c != 200 || !strings.Contains(b, want) {
			t.Errorf("%s：%d %s", path, c, b)
		}
	}
	if c, b := call(t, s, "/v1/completions", j, `{"model":"other"}`); c != 404 || !strings.Contains(b, "does not exist") {
		t.Errorf("%d %s", c, b)
	}
	_, plain := call(t, s, "/v1/chat/completions", j, `{"model":"demo","stream":true}`)
	_, usage := call(t, s, "/v1/chat/completions", j, `{"model":"demo","stream":true,"stream_options":{"include_usage":true}}`)
	if strings.Contains(plain, `"usage"`) || !strings.Contains(usage, `"choices":[],"usage"`) || !strings.HasSuffix(plain, "data: [DONE]\n\n") {
		t.Errorf("%s\n%s", plain, usage)
	}
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	_ = w.WriteField("model", "demo")
	f, _ := w.CreateFormFile("file", "a.wav")
	_, _ = f.Write([]byte("RIFF"))
	_ = w.Close()
	if c, r := call(t, s, "/v1/audio/transcriptions", w.FormDataContentType(), b.String()); c != 200 || !strings.Contains(r, `"text"`) {
		t.Errorf("%d %s", c, r)
	}
	b.Reset()
	w = multipart.NewWriter(&b)
	_ = w.WriteField("model", "demo")
	_ = w.WriteField("stream", "True") // vLLM 自带压测就是这样写的
	f, _ = w.CreateFormFile("file", "a.wav")
	_, _ = f.Write([]byte("RIFF"))
	_ = w.Close()
	if c, r := call(t, s, "/v1/audio/transcriptions", w.FormDataContentType(), b.String()); c != 200 || strings.Count(r, `"delta"`) != 3 || !strings.HasSuffix(r, "data: [DONE]\n\n") {
		t.Errorf("%d %s", c, r)
	}
	e.SetBusy(true)
	if c, _ := call(t, s, "/v1/completions", j, `{"model":"demo"}`); c != 503 {
		t.Error(c)
	}
}

func TestRealtime(t *testing.T) {
	s := httptest.NewServer(New(Config{Served: "demo", APIKey: "k"}))
	defer s.Close()
	c, _, err := websocket.Dial(t.Context(), s.URL+"/v1/realtime?model=demo", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer k"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	for _, m := range []string{`{"type":"session.update","model":"demo"}`, `{"type":"input_audio_buffer.append","audio":"AAAA"}`, `{"type":"input_audio_buffer.commit","final":true}`} {
		if err := c.Write(t.Context(), websocket.MessageText, []byte(m)); err != nil {
			t.Fatal(err)
		}
	}
	var types []string
	for range 3 {
		_, b, err := c.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var m struct{ Type string }
		_ = json.Unmarshal(b, &m)
		types = append(types, m.Type)
	}
	if got := strings.Join(types, " "); got != "session.created transcription.delta transcription.done" {
		t.Fatal(got)
	}
}

// 卡死：有运行中的请求，token 数不增长，健康检查正常。排队：超过上限的请求算在 waiting 里。
func TestHangAndQueue(t *testing.T) {
	e := New(Config{Served: "demo", APIKey: "k", MaxRunning: 1, HangAfter: 1})
	s := httptest.NewServer(e)
	defer s.Close()
	call(t, s, "/v1/completions", "application/json", `{"model":"demo"}`)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, s.URL+"/v1/completions", strings.NewReader(`{"model":"demo"}`))
			req.Header.Set("Authorization", "Bearer k")
			if r, err := http.DefaultClient.Do(req); err == nil {
				_ = r.Body.Close()
			}
		})
	}
	waitFor(t, "一个运行一个排队", func() bool {
		_, m := get(t, s.URL+"/metrics")
		return strings.Contains(m, "num_requests_running{engine=\"0\",model_name=\"demo\"} 1") && strings.Contains(m, "num_requests_waiting{engine=\"0\",model_name=\"demo\"} 1") && strings.Contains(m, "generation_tokens_total{engine=\"0\",model_name=\"demo\"} 16")
	})
	if c, _ := get(t, s.URL+"/health"); c != 200 {
		t.Error(c)
	}
	cancel()
	wg.Wait()
	waitFor(t, "释放名额", func() bool { return e.Running() == 0 })
}

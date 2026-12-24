// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 其他测试没有经过环境变量开启的行为，在这里逐个开启。
func TestEnvironment(t *testing.T) {
	start := func(t *testing.T, env map[string]string) (string, chan os.Signal) {
		port := freePort(t)
		ctx, stop := context.WithCancel(t.Context())
		sig, done := make(chan os.Signal, 1), make(chan error, 1)
		go func() { done <- Run(ctx, args(t, port), vars(env), &output{}, sig) }()
		t.Cleanup(func() {
			stop()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
		base := "http://127.0.0.1:" + strconv.Itoa(port)
		waitFor(t, "就绪", func() bool { c, _ := get(t, base+"/health"); return c == 200 })
		return base, sig
	}
	// ask 发一个流式请求，返回状态码、内容和总耗时。
	ask := func(t *testing.T, base, prompt string, wait time.Duration) (int, string, time.Duration) {
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/completions", strings.NewReader(`{"model":"demo","stream":true,"prompt":"`+prompt+`"}`))
		req.Header.Set("Authorization", "Bearer k")
		began := time.Now()
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, "", time.Since(began)
		}
		defer func() { _ = r.Body.Close() }()
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				return r.StatusCode, b.String(), time.Since(began)
			}
		}
	}
	fast := map[string]string{"FAKE_TTFT": "1ms", "FAKE_TOKEN_INTERVAL": "1ms"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range fast {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	t.Run("慢速流式输出", func(t *testing.T) {
		base, _ := start(t, map[string]string{"FAKE_TTFT": "200ms", "FAKE_TOKEN_INTERVAL": "100ms", "FAKE_TOKENS": "4"})
		if c, _, d := ask(t, base, "a", 10*time.Second); c != 200 || d < 500*time.Millisecond {
			t.Errorf("%d %s，应不少于 200 + 3×100 毫秒", c, d)
		}
	})
	t.Run("长提示词处理得慢", func(t *testing.T) {
		base, _ := start(t, with("FAKE_PREFILL_PER_TOKEN", "10ms"))
		if c, _, d := ask(t, base, strings.Repeat("a ", 200), 20*time.Second); c != 200 || d < 300*time.Millisecond {
			t.Errorf("%d %s", c, d)
		}
	})
	t.Run("发出时刻", func(t *testing.T) {
		base, _ := start(t, with("FAKE_STAMP", "1"))
		if _, b, _ := ask(t, base, "a", 10*time.Second); !regexp.MustCompile(` @\d{19}`).MatchString(b) {
			t.Error(b)
		}
	})
	t.Run("排队和抢占", func(t *testing.T) {
		base, _ := start(t, with("FAKE_MAX_RUNNING", "1", "FAKE_HANG", "1", "FAKE_PREEMPTIONS", "3"))
		for range 2 {
			go func() { ask(t, base, "a", 10*time.Second) }()
		}
		waitFor(t, "一个运行一个排队", func() bool {
			_, m := get(t, base+"/metrics")
			return strings.Contains(m, `num_requests_running{engine="0",model_name="demo"} 1`) && strings.Contains(m, `num_requests_waiting{engine="0",model_name="demo"} 1`) &&
				regexp.MustCompile(`num_preemptions_total\{[^}]*\} 3`).MatchString(m)
		})
	})
	t.Run("处理几个之后卡死", func(t *testing.T) {
		base, _ := start(t, with("FAKE_HANG_AFTER", "1"))
		if c, b, _ := ask(t, base, "a", 10*time.Second); c != 200 || !strings.Contains(b, "[DONE]") {
			t.Errorf("第一个应正常：%d %s", c, b)
		}
		if _, b, _ := ask(t, base, "a", 500*time.Millisecond); strings.Contains(b, `"text"`) {
			t.Errorf("第二个不该产出内容：%s", b)
		}
		if c, _ := get(t, base+"/health"); c != 200 {
			t.Error("卡死时健康检查应正常", c)
		}
	})
	t.Run("503", func(t *testing.T) {
		base, sig := start(t, with("FAKE_503", "1"))
		if c, _, _ := ask(t, base, "a", 10*time.Second); c != 503 {
			t.Error(c)
		}
		sig <- syscall.SIGUSR2
		waitFor(t, "信号切换回来", func() bool { c, _, _ := ask(t, base, "a", 10*time.Second); return c == 200 })
	})
}

// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// flags 是认识的参数；值为真表示后面要跟一个值。
var flags = map[string]bool{
	"--host": true, "--port": true, "--api-key": true, "--served-model-name": true, "--model": true,
	"--tensor-parallel-size": true, "-tp": true, "--pipeline-parallel-size": true, "-pp": true, "--data-parallel-size": true, "-dp": true,
	"--nnodes": true, "-n": true, "--node-rank": true, "-r": true, "--master-addr": true, "--master-port": true,
	"--data-parallel-size-local": true, "--data-parallel-start-rank": true, "--data-parallel-address": true, "--data-parallel-rpc-port": true, "--data-parallel-hybrid-lb": false,
	"--gpu-memory-utilization": true, "--max-model-len": true, "--max-num-seqs": true, "--max-num-batched-tokens": true, "--dtype": true, "--quantization": true,
	"--seed": true, "--tool-call-parser": true, "--reasoning-parser": true, "--chat-template": true, "--limit-mm-per-prompt": true, "--revision": true,
	"--max-loras": true, "--max-lora-rank": true, "--enable-lora": false,
	"--enable-expert-parallel": false, "--headless": false, "--trust-remote-code": false, "--enforce-eager": false, "--enable-auto-tool-choice": false, "--enable-prefix-caching": false, "--no-enable-prefix-caching": false, "--omni": false, "--enable-log-requests": false, "--enable-prompt-tokens-details": false,
}

// parseArgs 解析 vLLM 风格的参数，返回按标准写法归类的值。
func parseArgs(args []string) (map[string]string, []string) {
	got := map[string]string{}
	var unknown []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			if _, ok := got["--model"]; ok {
				unknown = append(unknown, a)
			} else {
				got["--model"] = a
			}
			continue
		}
		name, val, has := strings.Cut(a, "=")
		if strings.HasPrefix(name, "--") {
			name = strings.ReplaceAll(name, "_", "-")
		}
		if name == "--lora-modules" { // 后面跟任意多个 名字=路径
			for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				got[name] = strings.TrimSpace(got[name] + " " + args[i])
			}
			continue
		}
		takes, ok := flags[name]
		if !ok {
			unknown = append(unknown, a)
			continue
		}
		if takes && !has && i+1 < len(args) {
			i++
			val = args[i]
		}
		got[name] = val
	}
	return got, unknown
}

// failures 是各种失败的日志和退出码，键与 catalog/diagnosis 里来源为 container 的规则一致。
var failures = map[string]struct {
	code  int
	lines []string
}{
	"disk_full":        {1, []string{"OSError: [Errno 28] No space left on device: '/root/.cache/vllm'"}},
	"port_in_use":      {1, []string{"OSError: [Errno 98] Address already in use"}},
	"driver_mismatch":  {1, []string{"RuntimeError: The NVIDIA driver on your system is too old (found version 12040). Please update your GPU driver."}},
	"cuda_init":        {1, []string{"RuntimeError: Unexpected error from cudaGetDeviceCount(). Did you run some cuda functions before calling NumCudaDevices() that might have already set an error? Error 802: system not yet initialized"}},
	"oom":              {1, []string{"torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 1.50 GiB. GPU 0 has a total capacity of 79.10 GiB of which 512.00 MiB is free."}},
	"bad_argument":     {2, []string{"usage: vllm serve [model_tag] [options]", "vllm serve: error: argument --max-model-len: invalid human_readable_int value: 'abc'"}},
	"remote_code":      {1, []string{"ValueError: The repository /model contains custom code which must be executed to correctly load the model. You can inspect the repository content at /model .", "Please pass the argument `trust_remote_code=True` to allow custom code to be run."}},
	"unsupported_arch": {1, []string{"ValueError: Model architectures ['FakeForCausalLM'] are not supported for now. Supported architectures: ['LlamaForCausalLM', 'Qwen3ForCausalLM']"}},
	"missing_package":  {1, []string{"ModuleNotFoundError: No module named 'einops'"}},
	"dist_init":        {1, []string{"torch.distributed.DistNetworkError: The client socket has timed out after 600000ms while trying to connect to (10.0.0.1, 25000)."}},
	"worker_died":      {1, []string{"ERROR [multiproc_executor.py:405] Worker proc VllmWorker-1 died unexpectedly (exit code: None), shutting down executor.", "RuntimeError: Executor failed."}},
	"killed":           {137, nil}, // 相当于被 docker kill：日志里什么也没有
	"unknown":          {1, []string{"RuntimeError: something nobody has seen before"}},
}

// FailureCodes 列出能模拟的失败。
func FailureCodes() []string {
	return append(slices.Sorted(maps.Keys(failures)), "host_oom")
}

type logger struct{ w io.Writer }

func (l logger) info(format string, a ...any) {
	_, _ = fmt.Fprintf(l.w, "(APIServer pid=1) INFO %s [fake_engine.py:1] %s\n", time.Now().Format("01-02 15:04:05"), fmt.Sprintf(format, a...))
}

func (l logger) line(s string) { _, _ = fmt.Fprintln(l.w, s) }

type env func(string) string

func (g env) duration(name string, def time.Duration) (time.Duration, error) {
	if g(name) == "" {
		return def, nil
	}
	d, err := time.ParseDuration(g(name))
	if err != nil {
		return 0, fmt.Errorf("%s 应为 500ms 这样的时长：%w", name, err)
	}
	return d, nil
}

func (g env) number(name string) (float64, error) {
	if g(name) == "" {
		return 0, nil
	}
	v, err := strconv.ParseFloat(g(name), 64)
	if err != nil {
		return 0, fmt.Errorf("%s 应为数字：%w", name, err)
	}
	return v, nil
}

// shouldFail 判断这一次启动要不要失败。
func (g env) shouldFail(port string) (string, error) {
	code := g("FAKE_FAIL")
	if code == "" {
		return "", nil
	}
	if s := g("FAKE_FAIL_PORTS"); s != "" && !slices.Contains(strings.Split(s, ","), port) {
		return "", nil
	}
	times, err := g.number("FAKE_FAIL_TIMES")
	if err != nil {
		return "", err
	}
	if times > 0 {
		dir := g("FAKE_STATE_DIR")
		if dir == "" {
			return "", errors.New("FAKE_FAIL_TIMES 需要 FAKE_STATE_DIR：一个重新创建容器后仍在的可写目录")
		}
		p := filepath.Join(dir, "attempts")
		b, _ := os.ReadFile(p)
		n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		if err := os.WriteFile(p, []byte(strconv.Itoa(n+1)), 0o600); err != nil {
			return "", err
		}
		if n >= int(times) {
			return "", nil
		}
	}
	return code, nil
}

// Run 按 vLLM 的启动过程运行假引擎，直到 ctx 结束。signals 送来 SIGUSR1、SIGUSR2 时切换卡死、503。
func Run(ctx context.Context, args []string, getenv func(string) string, out io.Writer, signals <-chan os.Signal) error {
	l, g := logger{out}, env(getenv)
	got, unknown := parseArgs(args)
	if len(unknown) > 0 {
		l.line("usage: vllm serve [model_tag] [options]")
		l.line("vllm: error: unrecognized arguments: " + strings.Join(unknown, " "))
		return ErrExit{2}
	}
	host, port := got["--host"], got["--port"]
	if port == "" {
		port = "8000"
	}
	model := got["--model"]
	served := got["--served-model-name"]
	if served == "" {
		served = model
	}
	l.info("vLLM API server version 0.35.0 (fake)")
	for _, n := range []string{"NVIDIA_VISIBLE_DEVICES", "CUDA_VISIBLE_DEVICES", "YAIHUB_FAKE_DEVICES"} {
		if v := g(n); v != "" {
			l.info("%s=%s", n, v)
		}
	}
	if _, err := os.Stat(model); model != "" && filepath.IsAbs(model) && err != nil {
		l.line("OSError: Can't load the configuration of '" + model + "'. Make sure it is a directory containing a config.json file")
		return ErrExit{1}
	}
	// 与 vLLM 一样，先占端口再加载模型，端口冲突立即暴露。
	addr := net.JoinHostPort(host, port)
	probe, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			l.line("OSError: [Errno 98] Address already in use")
		} else {
			l.line("OSError: " + err.Error())
		}
		return ErrExit{1}
	}
	_ = probe.Close()

	var c Config
	var errs [10]error
	var delay time.Duration
	var steps, tokens, maxRunning, hangAfter float64
	delay, errs[0] = g.duration("FAKE_START_DELAY", 0)
	c.TTFT, errs[1] = g.duration("FAKE_TTFT", 20*time.Millisecond)
	c.TokenInterval, errs[2] = g.duration("FAKE_TOKEN_INTERVAL", 10*time.Millisecond)
	steps, errs[3] = g.number("FAKE_LOAD_STEPS")
	tokens, errs[4] = g.number("FAKE_TOKENS")
	maxRunning, errs[5] = g.number("FAKE_MAX_RUNNING")
	c.KVUsage, errs[6] = g.number("FAKE_KV_USAGE")
	c.Preemptions, errs[7] = g.number("FAKE_PREEMPTIONS")
	hangAfter, errs[8] = g.number("FAKE_HANG_AFTER")
	c.PrefillPerToken, errs[9] = g.duration("FAKE_PREFILL_PER_TOKEN", 0)
	if err := errors.Join(errs[:]...); err != nil {
		l.line(err.Error())
		return ErrExit{1}
	}
	c.Served, c.APIKey, c.Tokens, c.MaxRunning, c.HangAfter = served, got["--api-key"], int(tokens), int(maxRunning), int(hangAfter)
	c.Stamp = g("FAKE_STAMP") == "1"
	_, c.CacheReport = got["--enable-prompt-tokens-details"]
	_, c.Reasoning = got["--reasoning-parser"]
	if _, on := got["--enable-log-requests"]; on { // 与 vLLM 相同：请求头里的编号就是引擎的编号，有采样参数，没有提示词
		c.OnRequest = func(r *http.Request, _ []byte) {
			l.info("Received request chatcmpl-%s: params: SamplingParams(n=1, temperature=1.0), lora_request: None.", r.Header.Get("X-Request-Id"))
		}
	}
	c.ResponseStore = g("VLLM_ENABLE_RESPONSES_API_STORE") == "1" // 与 vLLM 的环境变量相同
	for m := range strings.FieldsSeq(got["--lora-modules"]) {
		name, dir, _ := strings.Cut(m, "=")
		if _, err := os.Stat(dir); err != nil {
			l.line("ValueError: Loading lora " + name + " failed: No adapter found for " + dir)
			return ErrExit{1}
		}
		c.Adapters = append(c.Adapters, name)
		l.info("Loaded new LoRA adapter: name '%s', path '%s'", name, dir)
	}

	l.info("Starting to load model %s...", model)
	n := max(1, int(steps))
	for i := range n + 1 {
		l.line(fmt.Sprintf("Loading safetensors checkpoint shards: %3d%% Completed | %d/%d [00:00<00:00,  1.00it/s]", i*100/n, i, n))
		if i == n {
			break
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay / time.Duration(n)):
		}
	}
	code, err := g.shouldFail(got["--port"])
	if err != nil {
		l.line(err.Error())
		return ErrExit{1}
	}
	if code == "host_oom" {
		return exhaust(ctx, l)
	}
	if code != "" {
		f, ok := failures[code]
		if !ok {
			l.line("FAKE_FAIL 不认识：" + code + "，可选：" + strings.Join(FailureCodes(), "、"))
			return ErrExit{1}
		}
		if len(f.lines) > 0 {
			l.line("Traceback (most recent call last):")
		}
		for _, s := range f.lines {
			l.line(s)
		}
		return ErrExit{f.code}
	}
	l.info("Loading weights took %.2f seconds", delay.Seconds())
	l.info("Model loading took 0.25 GiB memory and %.6f seconds", delay.Seconds())
	l.info("init engine (profile, create kv cache, warmup model) took 0.10 s")

	e := New(c)
	e.SetHang(g("FAKE_HANG") == "1")
	e.SetBusy(g("FAKE_503") == "1")
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		l.line("OSError: [Errno 98] Address already in use")
		return ErrExit{1}
	}
	l.info("Starting vLLM server on http://%s", addr)
	// 空闲连接 5 秒关闭，与 uvicorn 默认值相同。
	srv := &http.Server{Handler: e, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 5 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	l.line("(APIServer pid=1) INFO:     Application startup complete.")
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			if srv.Shutdown(c) != nil {
				_ = srv.Close()
			}
			return nil
		case s := <-signals:
			switch s {
			case syscall.SIGUSR1:
				e.SetHang(!e.Hanging())
				l.info("hang=%v", e.Hanging())
			case syscall.SIGUSR2:
				e.SetBusy(!e.Busy())
				l.info("busy=%v", e.Busy())
			}
		}
	}
}

// exhaust 占满内存，直到被容器的内存上限终止。没有上限时直接按同样的退出码退出，不拖垮主机。
func exhaust(ctx context.Context, l logger) error {
	b, err := os.ReadFile("/sys/fs/cgroup/memory.max")
	if err != nil || strings.TrimSpace(string(b)) == "max" {
		l.line("没有内存上限，直接退出")
		return ErrExit{137}
	}
	var hold [][]byte
	for ctx.Err() == nil {
		p := make([]byte, 64<<20)
		for i := 0; i < len(p); i += 4096 {
			p[i] = 1
		}
		hold = append(hold, p)
	}
	l.line(strconv.Itoa(len(hold)))
	return ErrExit{137}
}

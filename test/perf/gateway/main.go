// SPDX-License-Identifier: Apache-2.0

// gateway 测量网关的额外延迟：同样的流式负载，依次直连假引擎、经过最简单的反向代理、经过网关，比较三者的分布。
// 引擎、网关、压测端是三个独立进程。用法：go run ./test/perf/gateway -c 2000 -d 15s
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/yaibest/yaihub/internal/gateway"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

const (
	key       = "yk-perf"
	engineKey = "ek"
)

type options struct {
	concurrency, tokens, replicas, inflight, rounds, prompt int
	duration, ttft, interval                                time.Duration
	limit                                                   float64
	ws, logs                                                bool
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	switch os.Getenv("PERF_ROLE") {
	case "engine":
		return runEngine()
	case "plain":
		return runPlain(strings.Split(os.Getenv("PERF_ENGINES"), ","))
	case "gateway":
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		defer stop()
		if p := os.Getenv("PERF_PROFILE"); p != "" { // 指定文件名时记录网关的 CPU 使用情况
			f, err := os.Create(p)
			if err != nil {
				return err
			}
			if err := pprof.StartCPUProfile(f); err != nil {
				return err
			}
			defer pprof.StopCPUProfile()
		}
		return gateway.Run(ctx, gateway.Config{
			Server: "https://127.0.0.1:1", CAFile: "x", TokenFile: "x", DataDir: os.Getenv("PERF_DATA"), Listen: "127.0.0.1:0",
			OnListen: func(a net.Addr) { fmt.Println(a) },
		})
	}
	var o options
	flag.IntVar(&o.concurrency, "c", 2000, "并发流式请求数")
	flag.IntVar(&o.tokens, "tokens", 100, "每个请求生成的 token 数")
	flag.IntVar(&o.replicas, "replicas", 4, "假副本数")
	flag.IntVar(&o.inflight, "inflight", 0, "每个副本同时处理几个（maxInflight），0 是不打开过载保护")
	flag.IntVar(&o.rounds, "rounds", 2, "三种方式各跑几轮，交替进行")
	flag.IntVar(&o.prompt, "prompt", 4096, "提示词字节数")
	flag.DurationVar(&o.duration, "d", 12*time.Second, "每轮时长")
	flag.DurationVar(&o.ttft, "ttft", 200*time.Millisecond, "引擎的首 token 延迟")
	flag.DurationVar(&o.interval, "interval", 50*time.Millisecond, "引擎的 token 间隔")
	flag.Float64Var(&o.limit, "limit", 5, "额外延迟 p99 的上限（毫秒），超过时退出码为 1")
	flag.BoolVar(&o.ws, "ws", false, "改测 WebSocket：每条连接按 token 间隔发 3200 字节音频，测往返时间")
	flag.BoolVar(&o.logs, "logs", false, "打开访问日志，并追踪全部请求")
	flag.Parse()
	return compare(o)
}

func runEngine() error {
	ttft, _ := time.ParseDuration(os.Getenv("PERF_TTFT"))
	interval, _ := time.ParseDuration(os.Getenv("PERF_INTERVAL"))
	n, _ := strconv.Atoi(os.Getenv("PERF_REPLICAS"))
	h := engine.New(engine.Config{Served: "dep", APIKey: engineKey, TTFT: ttft, TokenInterval: interval, Tokens: 1 << 20, Stamp: true})
	errs := make(chan error, n)
	for range n {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		fmt.Println(ln.Addr())
		go func() { errs <- (&http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}).Serve(ln) }()
	}
	return <-errs
}

// runPlain 是最简单的反向代理：不鉴权、不解析内容。它的延迟就是“多一跳”本身的代价，用作对照。
func runPlain(addrs []string) error {
	var n atomic.Uint64
	p := &httputil.ReverseProxy{
		Transport: &http.Transport{MaxIdleConnsPerHost: 4096, DisableCompression: true}, FlushInterval: -1, ErrorLog: log.New(io.Discard, "", 0),
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: addrs[n.Add(1)%uint64(len(addrs))]})
		},
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	fmt.Println(ln.Addr())
	return (&http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}).Serve(ln)
}

var lines atomic.Int64 // 子进程在标准输出里又写了多少行

// child 以另一种角色启动自己，读出它监听的 n 个地址。
func child(role string, n int, env ...string) (*exec.Cmd, []string, error) {
	c := exec.Command(os.Args[0])
	c.Env = append(os.Environ(), append(env, "PERF_ROLE="+role)...)
	c.Stderr = os.Stderr
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := c.Start(); err != nil {
		return nil, nil, err
	}
	var addrs []string
	r := bufio.NewReader(out)
	for range n {
		s, err := r.ReadString('\n')
		if err != nil {
			_ = c.Process.Kill()
			return nil, nil, fmt.Errorf("%s 没有启动：%w", role, err)
		}
		addrs = append(addrs, strings.TrimSpace(s))
	}
	go func() { // 访问日志也写到这里，要一直读
		for {
			if _, err := r.ReadSlice('\n'); errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) {
				return
			} else if err == nil {
				lines.Add(1)
			}
		}
	}()
	return c, addrs, nil
}

func compare(o options) error {
	eng, addrs, err := child("engine", o.replicas, "PERF_TTFT="+o.ttft.String(), "PERF_INTERVAL="+o.interval.String(), "PERF_REPLICAS="+strconv.Itoa(o.replicas))
	if err != nil {
		return err
	}
	defer func() { _ = eng.Process.Kill(); _ = eng.Wait() }()
	dir, err := os.MkdirTemp("", "yaihub-perf-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	dep := &pb.GwDeployment{Name: "dep", MaxInflight: int32(o.inflight)}
	for i, a := range addrs {
		dep.Replicas = append(dep.Replicas, &pb.GwReplica{Id: strconv.Itoa(i), Index: int32(i + 1), Endpoints: []string{a}, EngineKey: engineKey, State: "ready", Paths: []string{"/v1/chat/completions", "/v1/realtime"}})
	}
	snap := &pb.GatewaySnapshot{Version: 1, AccessLog: o.logs, Services: []*pb.GwService{{Name: "svc", Targets: []*pb.GwTarget{{Deployment: "dep", Weight: 1}}}}, Deployments: []*pb.GwDeployment{dep}, Keys: []*pb.GwKey{{Id: "k", Hash: wire.HashKey(key), MaxInflight: 1 << 20}}}
	var traced atomic.Int64
	if o.logs {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		snap.Tracing = &pb.GwTracing{Url: "http://" + ln.Addr().String() + "/v1/traces", Percent: 100}
		go func() {
			_ = (&http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				traced.Add(int64(bytes.Count(b, []byte(`"kind":2`))))
			})}).Serve(ln)
		}()
	}
	b, err := proto.Marshal(snap)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, gateway.SnapshotFile), b, 0o600); err != nil {
		return err
	}
	gw, gwAddr, err := child("gateway", 1, "PERF_DATA="+dir)
	if err != nil {
		return err
	}
	plain, plainAddr, err := child("plain", 1, "PERF_ENGINES="+strings.Join(addrs, ","))
	if err != nil {
		return err
	}
	defer func() { _ = plain.Process.Kill(); _ = plain.Wait() }()
	fmt.Printf("%s/%s，%d 核；并发 %d，提示词 %d 字节，每请求 %d token，首 token %s，间隔 %s，%d 个副本\n单位毫秒，每轮依次跑直连、对照（最简单的反向代理）、网关\n\n", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), o.concurrency, o.prompt, o.tokens, o.ttft, o.interval, o.replicas)
	kinds := []*struct {
		name        string
		addrs       []string
		model, auth string
		total       result
	}{{name: "直连", addrs: addrs, model: "dep", auth: engineKey}, {name: "对照", addrs: plainAddr, model: "dep", auth: engineKey}, {name: "网关", addrs: gwAddr, model: "svc", auth: key}}
	const head = "| | 首 token p50 | 首 token p99 | 每个 token p50 | 每个 token p99 |\n|---|---|---|---|---|"
	row := func(name string, r *result) [4]float64 {
		slices.Sort(r.first)
		slices.Sort(r.chunk)
		v := [4]float64{at(r.first, .5), at(r.first, .99), at(r.chunk, .5), at(r.chunk, .99)}
		if o.ws {
			fmt.Printf("| %s | — | — | %.2f | %.2f |\n", name, v[2], v[3])
		} else {
			fmt.Printf("| %s | %.2f | %.2f | %.2f | %.2f |\n", name, v[0], v[1], v[2], v[3])
		}
		return v
	}
	if o.ws {
		fmt.Println("WebSocket：每条连接每隔一个间隔发一条消息，“每个 token”一列是往返时间")
	}
	fmt.Println(head)
	for i := range o.rounds {
		for _, k := range kinds {
			r := load(o, k.addrs, k.model, k.auth)
			row(fmt.Sprintf("第 %d 轮 %s", i+1, k.name), &r)
			k.total.merge(r)
		}
	}
	_ = gw.Process.Signal(syscall.SIGTERM)
	_ = gw.Wait()
	var sum [3][4]float64
	bad := 0
	for i, k := range kinds {
		sum[i] = row("合计 "+k.name, &k.total)
		bad += k.total.errors
	}
	fmt.Printf("| **网关 − 直连** | %.2f | %.2f | %.2f | %.2f |\n", sum[2][0]-sum[0][0], sum[2][1]-sum[0][1], sum[2][2]-sum[0][2], sum[2][3]-sum[0][3])
	via := &kinds[2].total
	fmt.Printf("\n网关处理 %d 个请求；三种方式共 %d 个错误\n", via.requests, bad)
	if o.logs {
		fmt.Printf("访问日志 %d 行，收集器收到 %d 个请求的追踪（含预热和到点断开的）\n", lines.Load(), traced.Load())
	}
	if u, ok := gw.ProcessState.SysUsage().(*syscall.Rusage); ok {
		rss := u.Maxrss
		if runtime.GOOS == "linux" {
			rss *= 1024
		}
		fmt.Printf("网关平均占用 %.1f 核，内存峰值 %d MiB\n", (gw.ProcessState.UserTime()+gw.ProcessState.SystemTime()).Seconds()/via.seconds, rss>>20)
	}
	if bad > 0 {
		return errors.New("有请求失败")
	}
	worst := sum[2][3] - sum[0][3]
	if !o.ws {
		worst = max(worst, sum[2][1]-sum[0][1])
	}
	if worst > o.limit {
		return fmt.Errorf("额外延迟 p99 %.2f 毫秒，超过上限 %.1f 毫秒", worst, o.limit)
	}
	return nil
}

func at(s []float32, q float64) float64 {
	if len(s) == 0 {
		return math.NaN()
	}
	return float64(s[int(q*float64(len(s)-1))])
}

type result struct {
	first, chunk     []float32
	requests, errors int
	seconds          float64
}

func (r *result) merge(x result) {
	r.first, r.chunk = append(r.first, x.first...), append(r.chunk, x.chunk...)
	r.requests, r.errors, r.seconds = r.requests+x.requests, r.errors+x.errors, r.seconds+x.seconds
}

// load 保持固定并发。起始时间错开，避免所有请求同时开始和结束；预热阶段的样本不计。
func load(o options, addrs []string, model, token string) result {
	cycle := o.ttft + time.Duration(o.tokens-1)*o.interval
	warm := cycle + 500*time.Millisecond
	start := time.Now()
	from, end := start.Add(warm), start.Add(warm+o.duration)
	tr := &http.Transport{MaxIdleConnsPerHost: o.concurrency, DisableCompression: true}
	defer tr.CloseIdleConnections()
	body := fmt.Sprintf(`{"model":"%s","stream":true,"max_tokens":%d,"messages":[{"role":"user","content":"%s"}]}`, model, o.tokens, strings.Repeat("a", o.prompt))
	parts := make([]result, o.concurrency)
	var wg sync.WaitGroup
	for i := range o.concurrency {
		wg.Go(func() {
			time.Sleep(cycle * time.Duration(i) / time.Duration(o.concurrency))
			for n := 0; time.Now().Before(end); n++ {
				if o.ws {
					stream(tr, "http://"+addrs[(i+n)%len(addrs)], model, token, o, from, end, &parts[i])
					continue
				}
				one(tr, "http://"+addrs[(i+n)%len(addrs)], body, token, o, from, end, &parts[i])
			}
		})
	}
	wg.Wait()
	var out result
	for _, p := range parts {
		out.merge(p)
	}
	out.seconds = time.Since(start).Seconds()
	return out
}

var mark = []byte(`" @`)

func one(tr *http.Transport, base, body, token string, o options, from, end time.Time, r *result) {
	ctx, cancel := context.WithDeadline(context.Background(), end) // 到点直接断开，不等请求结束
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := tr.RoundTrip(req)
	if ctx.Err() != nil {
		return
	}
	r.requests++
	if err != nil {
		r.errors++
		return
	}
	defer func() { _ = resp.Body.Close() }()
	br := bufio.NewReaderSize(resp.Body, 4096)
	seen := 0
	for {
		line, err := br.ReadSlice('\n')
		now := time.Now()
		if i := bytes.Index(line, mark); i > 0 {
			seen++
			if now.After(from) && now.Before(end) {
				if seen == 1 {
					r.first = append(r.first, millis(now.Sub(start)-o.ttft))
				}
				s := line[i+len(mark):]
				if j := bytes.IndexByte(s, '"'); j > 0 {
					if ns, err := strconv.ParseInt(string(s[:j]), 10, 64); err == nil {
						r.chunk = append(r.chunk, millis(time.Duration(now.UnixNano()-ns)))
					}
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			r.errors++
			return
		}
	}
	if resp.StatusCode != http.StatusOK || seen != o.tokens {
		r.errors++
	}
}

// stream 在一条 WebSocket 上持续发送带时间戳的二进制消息，假引擎原样返回。
func stream(tr *http.Transport, base, model, token string, o options, from, end time.Time, r *result) {
	ctx, cancel := context.WithDeadline(context.Background(), end)
	defer cancel()
	r.requests++
	c, _, err := websocket.Dial(ctx, base+"/v1/realtime?model="+model, &websocket.DialOptions{HTTPClient: &http.Client{Transport: tr}, HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}}) //nolint:bodyclose // 由库负责
	if err != nil {
		if ctx.Err() == nil {
			r.errors++
		}
		return
	}
	defer func() { _ = c.CloseNow() }()
	go func() {
		t := time.NewTicker(o.interval)
		defer t.Stop()
		msg := make([]byte, 3200)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			binary.LittleEndian.PutUint64(msg, uint64(time.Now().UnixNano()))
			if c.Write(ctx, websocket.MessageBinary, msg) != nil {
				return
			}
		}
	}()
	for {
		k, b, err := c.Read(ctx)
		now := time.Now()
		if err != nil {
			if ctx.Err() == nil {
				r.errors++
			}
			return
		}
		if k == websocket.MessageBinary && now.After(from) {
			r.chunk = append(r.chunk, millis(time.Duration(now.UnixNano()-int64(binary.LittleEndian.Uint64(b)))))
		}
	}
}

func millis(d time.Duration) float32 { return float32(d) / float32(time.Millisecond) }

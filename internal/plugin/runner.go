// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"time"
)

// 各调用的超时。
var timeouts = map[string]time.Duration{
	MethodInventory: 30 * time.Second,
	MethodHealth:    10 * time.Second,
	MethodMetrics:   5 * time.Second,
	MethodAllocate:  10 * time.Second,
}

// maxMemory 是插件自己分配内存的上限，正常只用几十 MiB。
const maxMemory = 1 << 30

// ErrTimeout 表示插件没有按时响应，进程已被终止。
var ErrTimeout = errors.New("设备插件没有按时响应")

// CallError 是插件自己返回的错误，进程仍然正常。
type CallError struct{ Msg string }

func (e *CallError) Error() string { return "设备插件报告错误：" + e.Msg }

// Runner 运行一个插件进程。进程崩溃或卡住时终止它，下次调用重新启动。
type Runner struct {
	path     string
	timeouts map[string]time.Duration

	mu   sync.Mutex // 一次只有一个调用在进行
	proc *process
	id   uint64
}

type process struct {
	cmd   *exec.Cmd
	in    io.WriteCloser
	lines chan []byte
	done  chan struct{}
}

// NewRunner 创建运行器；进程在第一次调用时启动。
func NewRunner(path string) *Runner {
	return &Runner{path: path, timeouts: timeouts}
}

// SetTimeouts 把所有调用的超时改为 d，用于测试。
func (r *Runner) SetTimeouts(d time.Duration) {
	r.timeouts = map[string]time.Duration{}
	for k := range timeouts {
		r.timeouts[k] = d
	}
}

// PID 返回当前插件进程号，没有运行时为 0。
func (r *Runner) PID() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.proc == nil {
		return 0
	}
	return r.proc.cmd.Process.Pid
}

func (r *Runner) start() error {
	cmd := exec.Command(r.path) //nolint:noctx // 路径来自节点本地的启动参数；进程跨多次调用存活，由 Close 和超时负责结束
	// 不把节点代理的环境变量整个传下去，只保留运行所需的几项。
	for _, k := range []string{"PATH", "LD_LIBRARY_PATH", "HOME", "HOST_PROC", "HOST_SYS"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	for _, kv := range os.Environ() {
		if len(kv) > 14 && kv[:14] == "YAIHUB_PLUGIN_" {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	setGroup(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = logWriter{}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动设备插件 %s 失败：%w", r.path, err)
	}
	if err := limitMemory(cmd.Process.Pid, maxMemory); err != nil {
		slog.Warn("没能限制设备插件的内存", "err", err)
	}
	p := &process{cmd: cmd, in: in, lines: make(chan []byte, 1), done: make(chan struct{})}
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64<<10), maxLine)
		for sc.Scan() {
			select {
			case p.lines <- append([]byte(nil), sc.Bytes()...):
			case <-p.done:
			}
		}
		_ = cmd.Wait()
		close(p.lines)
	}()
	r.proc = p
	return nil
}

func (r *Runner) kill() {
	if r.proc == nil {
		return
	}
	close(r.proc.done)
	_ = r.proc.in.Close()
	killGroup(r.proc.cmd)
	r.proc = nil
}

// Close 终止插件进程。
func (r *Runner) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.kill()
}

func (r *Runner) call(ctx context.Context, method string, params, result any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.proc == nil {
		if err := r.start(); err != nil {
			return err
		}
	}
	r.id++
	req := Request{ID: r.id, Version: Version, Method: method}
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		req.Params = b
	}
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeouts[method])
	defer cancel()
	p := r.proc
	wrote := make(chan error, 1)
	go func() { _, err := p.in.Write(append(b, '\n')); wrote <- err }()
	for {
		select {
		case err := <-wrote:
			if err != nil {
				r.kill()
				return fmt.Errorf("设备插件已退出：%w", err)
			}
			wrote = nil
		case line, ok := <-p.lines:
			if !ok {
				r.kill()
				return errors.New("设备插件意外退出")
			}
			var resp Response
			if err := json.Unmarshal(line, &resp); err != nil {
				r.kill()
				return fmt.Errorf("设备插件的输出不是合法的 JSON：%w", err)
			}
			if resp.ID != req.ID {
				continue
			}
			if resp.Error != "" {
				return &CallError{resp.Error}
			}
			return json.Unmarshal(resp.Result, result)
		case <-ctx.Done():
			r.kill()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("%w（%s，%s）", ErrTimeout, method, r.timeouts[method])
			}
			return ctx.Err()
		}
	}
}

// Inventory 盘点设备。
func (r *Runner) Inventory(ctx context.Context) (*Inventory, error) {
	var v Inventory
	return &v, r.call(ctx, MethodInventory, nil, &v)
}

// Health 检查健康。
func (r *Runner) Health(ctx context.Context) (*Health, error) {
	var v Health
	return &v, r.call(ctx, MethodHealth, nil, &v)
}

// Metrics 读取指标。
func (r *Runner) Metrics(ctx context.Context) (*Metrics, error) {
	var v Metrics
	return &v, r.call(ctx, MethodMetrics, nil, &v)
}

// Allocate 取得注入方式。comm 只在跨节点时有值。
func (r *Runner) Allocate(ctx context.Context, uuids []string, comm *Comm) (*Allocation, error) {
	var v Allocation
	return &v, r.call(ctx, MethodAllocate, AllocateParams{UUIDs: uuids, Comm: comm}, &v)
}

type logWriter struct{}

func (logWriter) Write(b []byte) (int, error) {
	s := string(b)
	if len(s) > 2000 {
		s = s[:2000]
	}
	slog.Warn("设备插件", "stderr", s)
	return len(b), nil
}

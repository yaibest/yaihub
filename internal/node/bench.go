// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/bench"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	benchLabel     = "yaihub.benchmark"
	maxBenchResult = 1 << 30
)

var benchID = regexp.MustCompile(`^[a-z0-9]{1,32}$`)

// benchRuns 记录正在运行的压测，用来取消和清理。
type benchRuns struct {
	mu   sync.Mutex
	stop map[string]context.CancelCauseFunc
}

var errBenchStopped = errors.New("压测已取消")

// benchmark 在本节点运行压测工具的一档负载，返回逐请求的计时。
func (a *Agent) benchmark(ctx context.Context, v bench.Args, partial func(string, any)) (*bench.Result, error) {
	if !benchID.MatchString(v.ID) {
		return nil, errors.New("压测标识不合法")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	a.bench.mu.Lock()
	if a.bench.stop == nil {
		a.bench.stop = map[string]context.CancelCauseFunc{}
	}
	if a.bench.stop[v.ID] != nil {
		a.bench.mu.Unlock()
		return nil, errors.New("这次压测的上一档还没有结束")
	}
	a.bench.stop[v.ID] = cancel
	a.bench.mu.Unlock()
	defer func() {
		a.bench.mu.Lock()
		delete(a.bench.stop, v.ID)
		a.bench.mu.Unlock()
	}()
	a.cleanBench(ctx, v.ID)
	a.mu.Lock()
	s := a.settings
	a.mu.Unlock()
	last := time.Time{}
	say := func(format string, x ...any) {
		if time.Since(last) > time.Second {
			last = time.Now()
			partial(fmt.Sprintf(format, x...), nil)
		}
	}
	target, err := reachable(ctx, v.Targets) // 先查网关，不通就不用拉几个 GB 的镜像
	if err != nil {
		return nil, err
	}
	queued := false
	image, err := a.ensureImage(ctx, v.Job.Image, &s, func(p pullState) {
		if p.queued != queued { // 开始或结束排队时立刻说明：排队期间不会再有新消息
			queued, last = p.queued, time.Time{}
		}
		say("正在拉取压测镜像：%s", p)
	})
	if err != nil {
		return nil, fmt.Errorf("拉取压测镜像 %s 失败：%w", v.Job.Image, err)
	}
	var tokenizer string
	if v.Model != nil {
		if tokenizer, err = a.benchTokenizer(ctx, v.Model, say); err != nil {
			return nil, fmt.Errorf("准备 tokenizer 失败：%w", err)
		}
		if id := wire.ModelID(*v.Model); id != "" {
			defer a.models.release(id)
		}
	}
	if v.Prepare {
		return &bench.Result{Target: target}, nil
	}
	return a.runBench(ctx, &v, image, tokenizer)
}

// reachable 返回第一个从本节点能访问到的网关地址。压测容器用主机网络，看到的和节点代理一样。
func reachable(ctx context.Context, targets []string) (string, error) {
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, //nolint:gosec // 只看通不通，不发送密钥；证书可能是内部签发的
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var errs []string
	for _, t := range targets {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, t+"/v1/models", nil)
		if err != nil {
			return "", err
		}
		resp, err := c.Do(req)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized { // 没带密钥时网关一定回 401；其他回答说明不是网关
			return t, nil
		}
		errs = append(errs, fmt.Sprintf("%s 回答了 HTTP %d，不像是网关", t, resp.StatusCode))
	}
	if len(targets) > 0 {
		return "", fmt.Errorf("从这台节点访问不到网关：%s。请在设置里填写节点能访问的网关地址", strings.Join(errs, "；"))
	}
	return "", nil
}

// benchTokenizer 返回 tokenizer 所在的目录。缓存里的模型在用完之前不会被清理。
func (a *Agent) benchTokenizer(ctx context.Context, ref *api.ModelRef, say func(string, ...any)) (string, error) {
	if ref.Source == api.SourceLocal {
		if err := a.checkPath(ref.Id); err != nil {
			return "", err
		}
		return ref.Id, a.host.exists(ctx, ref.Id)
	}
	return a.models.acquire(ctx, wire.ModelID(*ref), *ref, func(done, size int64, msg string) {
		say("正在下载 tokenizer：%s / %s %s", bytesText(done), bytesText(size), msg)
	})
}

func (a *Agent) runBench(ctx context.Context, v *bench.Args, image, tokenizer string) (*bench.Result, error) {
	dir := a.d.state("bench-" + v.ID)
	defer func() { _ = os.RemoveAll(dir) }()
	in, out := filepath.Join(dir, "in"), filepath.Join(dir, "out")
	if err := benchFiles(in, v.Job.Files); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return nil, err
	}
	// 工具镜像用普通用户运行，要能写结果。上层目录只有 root 能进，其他用户仍然看不到。
	if err := os.Chmod(out, 0o777); err != nil {
		return nil, err
	}
	h := &container.HostConfig{NetworkMode: "host", ShmSize: 2 << 30, SecurityOpt: []string{"no-new-privileges"}, RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
		LogConfig: container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m"}},
		Mounts:    []mount.Mount{{Type: mount.TypeBind, Source: in, Target: "/bench/in", ReadOnly: true}, {Type: mount.TypeBind, Source: out, Target: "/bench/out"}},
		Resources: container.Resources{Ulimits: []*container.Ulimit{{Name: "nofile", Soft: 65535, Hard: 65535}}}}
	if tokenizer != "" {
		h.Mounts = append(h.Mounts, mount.Mount{Type: mount.TypeBind, Source: tokenizer, Target: "/tokenizer", ReadOnly: true})
	}
	cfg := &container.Config{Image: image, Labels: map[string]string{benchLabel: v.ID, wire.LabelOwned: "true", wire.LabelKind: "check"}}
	cfg.Cmd = v.Job.Args
	if n := len(v.Job.Entrypoint); n > 0 {
		cfg.Entrypoint, cfg.Cmd = v.Job.Entrypoint[:1], slices.Concat(v.Job.Entrypoint[1:], v.Job.Args)
	}
	secrets := map[string]string{string(v.Job.Files["key"]): "$BENCHMARK_KEY"}
	for _, k := range catalog.SortedKeys(v.Job.Env) {
		cfg.Env = append(cfg.Env, k+"="+v.Job.Env[k])
		if strings.HasSuffix(k, "_KEY") {
			secrets[v.Job.Env[k]] = "$" + k
		}
	}
	o := client.ContainerCreateOptions{Name: "yaihub-bench-" + v.ID, Config: cfg, HostConfig: h}
	c := launch.OneShot(o, secrets)
	command := c.Command()
	lines, code, err := a.dk.runOnce(ctx, o, nil)
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	if err == nil && code != 0 {
		err = fmt.Errorf("退出码 %d", code)
	}
	if err != nil {
		return nil, fmt.Errorf("压测工具没有正常结束（%w）：%s", err, c.Redact(a.redact(strings.Join(lastN(lines, 8), "\n"))))
	}
	end := time.Now()
	b, err := benchResult(out, v.Job.Result)
	if err != nil {
		return nil, fmt.Errorf("压测工具没有写出结果：%w；最后的日志：%s", err, c.Redact(a.redact(strings.Join(lastN(lines, 8), "\n"))))
	}
	res, err := bench.Parse(v.Job.Format, b, v.Job.Audio)
	if err != nil {
		return nil, err
	}
	for i := range res.Records {
		res.Records[i].Error = c.Redact(res.Records[i].Error)
	}
	rebase(res, float64(end.UnixMilli())/1000)
	res.Command = command
	return res, nil
}

// benchFiles 写出输入文件。名字来自控制面，仍然限制在目录里。
func benchFiles(dir string, files map[string][]byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	for name, b := range files {
		if d := filepath.Dir(name); d != "." {
			if err := r.MkdirAll(d, 0o755); err != nil {
				return err
			}
		}
		if err := r.WriteFile(name, b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// benchResult 读结果文件。目录是容器可写的，不能跟着符号链接走到外面。
func benchResult(dir, name string) ([]byte, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	st, err := r.Stat(name)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxBenchResult {
		return nil, fmt.Errorf("%s 不是普通文件，或者太大（%s）", name, bytesText(st.Size()))
	}
	return r.ReadFile(name)
}

// rebase 把工具内部的时钟换成 Unix 时间，才能和引擎、设备的指标对齐：最后一个请求约在容器结束时完成。
func rebase(res *bench.Result, end float64) {
	const unix = 1e9
	last := 0.0
	for _, r := range res.Records {
		if r.Start > unix {
			return
		}
		last = max(last, r.Start+r.Latency)
	}
	if last == 0 {
		return
	}
	for i := range res.Records {
		if r := &res.Records[i]; r.Start > 0 {
			r.Start += end - last
		}
	}
}

func (a *Agent) stopBench(id string) {
	a.bench.mu.Lock()
	defer a.bench.mu.Unlock()
	if stop := a.bench.stop[id]; stop != nil {
		stop(errBenchStopped)
	}
}

// cleanBench 清理节点代理上次异常退出时留下的容器和文件，文件里有临时密钥。own 是马上要运行的压测，也不应该有残留。
func (a *Agent) cleanBench(ctx context.Context, own string) {
	a.bench.mu.Lock()
	defer a.bench.mu.Unlock()
	dirs, _ := filepath.Glob(a.d.state("bench-*"))
	for _, p := range dirs {
		if id := strings.TrimPrefix(filepath.Base(p), "bench-"); a.bench.stop[id] == nil || id == own {
			_ = os.RemoveAll(p)
		}
	}
	cs, err := a.dk.owned(ctx, "check")
	if err != nil {
		return
	}
	for _, c := range cs {
		if id := c.Labels[benchLabel]; id != "" && (a.bench.stop[id] == nil || id == own) {
			_ = a.dk.remove(ctx, c.ID, 0)
		}
	}
}

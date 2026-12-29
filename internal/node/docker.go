// SPDX-License-Identifier: Apache-2.0

package node

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"

	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

// 变量形式便于测试改短。
var (
	dockerQuick = 20 * time.Second
	dockerSlow  = time.Minute
	dockerMax   = time.Hour // 构建镜像、运行辅助容器：调用方没有给时限时用这个
	// pullStall：拉取镜像时这么久没有任何进展就放弃，每隔 pullCheck 看一次。
	pullStall = 10 * time.Minute
	pullCheck = 10 * time.Second
	// digestWait 是本地已有镜像时，等仓库回答的时间。标签很少变，仓库连不上时不值得让部署干等。
	digestWait = 3 * time.Second
)

// docker 给每个调用加上超时。其他地方不直接用 c。
type docker struct{ c *client.Client }

func newDocker() (*docker, error) {
	c, err := client.New(client.FromEnv)
	if err != nil {
		return nil, err
	}
	return &docker{c}, nil
}

func quick(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, dockerQuick)
}

// bounded 沿用调用方的时限；没有时用 dockerMax。
func bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, dockerMax)
}

func (d *docker) info(ctx context.Context) (system.Info, error) {
	ctx, cancel := quick(ctx)
	defer cancel()
	r, err := d.c.Info(ctx, client.InfoOptions{})
	if err != nil {
		return system.Info{}, fmt.Errorf("连接 Docker 失败：%w", err)
	}
	return r.Info, nil
}

// owned 列出平台创建的容器。
func (d *docker) owned(ctx context.Context, kind string) ([]container.Summary, error) {
	ctx, cancel := quick(ctx)
	defer cancel()
	r, err := d.c.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", wire.LabelOwned+"=true", wire.LabelKind+"="+kind)})
	if err != nil {
		return nil, err
	}
	return r.Items, nil
}

func (d *docker) inspect(ctx context.Context, id string) (*container.InspectResponse, error) {
	ctx, cancel := quick(ctx)
	defer cancel()
	r, err := d.c.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return nil, err
	}
	return &r.Container, nil
}

func (d *docker) create(ctx context.Context, o client.ContainerCreateOptions) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, dockerSlow)
	defer cancel()
	r, err := d.c.ContainerCreate(ctx, o)
	return r.ID, err
}

func (d *docker) start(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, dockerSlow)
	defer cancel()
	_, err := d.c.ContainerStart(ctx, id, client.ContainerStartOptions{})
	return err
}

// stop 让进程正常退出，过了 grace 秒还没退出就杀掉。容器不存在、已经停止都不算错误。
func (d *docker) stop(ctx context.Context, id string, grace int) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(grace)*time.Second+dockerSlow)
	defer cancel()
	if _, err := d.c.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &grace}); err != nil && !errdefs.IsNotFound(err) && !errdefs.IsNotModified(err) {
		return fmt.Errorf("停止容器失败：%w", err)
	}
	return nil
}

// remove 先让进程正常退出，再删除容器。容器不存在不算错误。
func (d *docker) remove(ctx context.Context, id string, grace int) error {
	if grace > 0 {
		if err := d.stop(ctx, id, grace); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, dockerSlow)
	defer cancel()
	if _, err := d.c.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !errdefs.IsNotFound(err) {
		if errdefs.IsConflict(err) && strings.Contains(err.Error(), "already in progress") {
			return errors.New("容器正在删除")
		}
		return fmt.Errorf("删除容器失败：%w", err)
	}
	return nil
}

// restartPolicy 修改容器的重启策略。
func (d *docker) restartPolicy(ctx context.Context, id string, p container.RestartPolicy) error {
	ctx, cancel := quick(ctx)
	defer cancel()
	_, err := d.c.ContainerUpdate(ctx, id, client.ContainerUpdateOptions{RestartPolicy: &p})
	return err
}

func (d *docker) rename(ctx context.Context, id, name string) error {
	ctx, cancel := quick(ctx)
	defer cancel()
	_, err := d.c.ContainerRename(ctx, id, client.ContainerRenameOptions{NewName: name})
	return err
}

// login 确认镜像仓库的凭据有效。
func (d *docker) login(ctx context.Context, host string, v *pb.SecretValue) error {
	ctx, cancel := context.WithTimeout(ctx, dockerSlow)
	defer cancel()
	_, err := d.c.RegistryLogin(ctx, client.RegistryLoginOptions{Username: v.Username, Password: v.Value, ServerAddress: host})
	return err
}

// logLine 是一行容器日志。
type logLine struct {
	text   string
	time   string
	stderr bool
}

// logs 逐行读取日志，直到结束或 fn 返回假。Docker 多久没有开始回答就放弃；开始之后一直读，由调用方结束。
func (d *docker) logs(ctx context.Context, id, tail string, follow bool, fn func(logLine) bool) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	silent := time.AfterFunc(dockerQuick, func() { cancel(fmt.Errorf("docker 在 %s 内没有回答", dockerQuick)) })
	defer silent.Stop()
	r, err := d.c.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Follow: follow, Tail: tail, Timestamps: true})
	if err != nil {
		return errors.Join(context.Cause(ctx), err)
	}
	defer func() { _ = r.Close() }()
	if !silent.Stop() {
		return context.Cause(ctx)
	}
	stopped := false
	emit := func(stderr bool) *lineWriter {
		return &lineWriter{fn: func(s string) error {
			ts, text, ok := strings.Cut(s, " ")
			if !ok {
				ts, text = "", s
			}
			if !fn(logLine{text, ts, stderr}) {
				stopped = true
				return io.EOF
			}
			return nil
		}}
	}
	o, e := emit(false), emit(true)
	_, err = stdcopy.StdCopy(o, e, r)
	if stopped || ctx.Err() != nil {
		return nil
	}
	o.flush()
	e.flush()
	return err
}

const maxLogLine = 16 << 10

// lineWriter 把字节流切成行。进度条用的回车也算换行。
type lineWriter struct {
	buf []byte
	fn  func(string) error
}

func (w *lineWriter) Write(b []byte) (int, error) {
	n := len(b)
	for len(b) > 0 {
		i := bytes.IndexAny(b, "\r\n")
		if i < 0 {
			w.buf = append(w.buf, b...)
			if len(w.buf) > maxLogLine {
				if err := w.emit(); err != nil {
					return 0, err
				}
			}
			break
		}
		w.buf = append(w.buf, b[:i]...)
		if err := w.emit(); err != nil {
			return 0, err
		}
		b = b[i+1:]
	}
	return n, nil
}

func (w *lineWriter) emit() error {
	if len(w.buf) == 0 {
		return nil
	}
	s := strings.ToValidUTF8(string(w.buf), "?")
	w.buf = w.buf[:0]
	return w.fn(s)
}

func (w *lineWriter) flush() { _ = w.emit() }

// tailLogs 读取最后 n 行。
func (d *docker) tailLogs(ctx context.Context, id string, n int) []string {
	ctx, cancel := quick(ctx)
	defer cancel()
	var out []string
	_ = d.logs(ctx, id, fmt.Sprint(n), false, func(l logLine) bool { out = append(out, l.text); return true })
	return out
}

func encodeAuth(s *pb.SecretValue, ref string) string {
	if s == nil {
		return ""
	}
	b, _ := json.Marshal(registry.AuthConfig{Username: s.Username, Password: s.Value, ServerAddress: launch.RegistryHost(ref)}) //nolint:gosec // Docker 接口要求的凭据格式，只经本机套接字传递
	return base64.URLEncoding.EncodeToString(b)
}

// hasImage 判断本地是否已有镜像。
func (d *docker) hasImage(ctx context.Context, ref string) bool {
	ctx, cancel := quick(ctx)
	defer cancel()
	_, err := d.c.ImageInspect(ctx, ref)
	return err == nil
}

func (d *docker) imageUser(ctx context.Context, ref string) (string, error) {
	ctx, cancel := quick(ctx)
	defer cancel()
	r, err := d.c.ImageInspect(ctx, ref)
	if err != nil {
		return "", err
	}
	if r.Config == nil {
		return "", nil
	}
	return r.Config.User, nil
}

// pull 拉取镜像，按层汇总进度。长时间没有进展时放弃。
func (d *docker) pull(ctx context.Context, ref string, auth *pb.SecretValue, progress func(pullState)) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	p := newPullTrack()
	go func() {
		t := time.NewTicker(pullCheck)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				if p.stalled(now) {
					cancel(fmt.Errorf("拉取镜像 %s 内没有任何进展", pullStall))
				}
			}
		}
	}()
	r, err := d.c.ImagePull(ctx, ref, client.ImagePullOptions{RegistryAuth: encodeAuth(auth, ref)})
	if err != nil {
		return errors.Join(context.Cause(ctx), err)
	}
	defer func() { _ = r.Close() }()
	for m, err := range r.JSONMessages(ctx) {
		if err != nil {
			if c := context.Cause(ctx); c != nil {
				return c
			}
			return err
		}
		if m.Error != nil {
			return errors.New(m.Error.Message)
		}
		var cur, total int64
		if m.Progress != nil {
			cur, total = m.Progress.Current, m.Progress.Total
		}
		progress(p.add(time.Now(), m.ID, m.Status, cur, total))
	}
	return context.Cause(ctx)
}

// pullState 是拉取镜像的进度。queued 表示剩下的层都在等：Docker 同时只下载几层，名额被别的镜像占着。
type pullState struct {
	done, total int64
	queued      bool
}

func (s pullState) String() string {
	switch {
	case s.queued:
		return "排队，等这台机器上的其他镜像下载完"
	case s.total == 0:
		return "正在连接镜像仓库"
	}
	return bytesText(s.done) + " / " + bytesText(s.total)
}

// pullTrack 汇总各层的进度，并判断有没有停住。
type pullTrack struct {
	mu     sync.Mutex
	layers map[string]pullLayer
	last   pullState
	moved  time.Time // 最近一次有进展的时间
}

type pullLayer struct {
	status      string
	done, total int64
}

func newPullTrack() *pullTrack {
	return &pullTrack{layers: map[string]pullLayer{}, moved: time.Now()}
}

func (p *pullTrack) add(now time.Time, id, status string, current, total int64) pullState {
	p.mu.Lock()
	defer p.mu.Unlock()
	if id != "" {
		l := p.layers[id]
		l.status = status
		switch {
		case status == "Downloading" && total > 0:
			l.done, l.total = current, total
		case status == "Download complete":
			l.done = l.total
		}
		p.layers[id] = l
	}
	var s pullState
	waiting, active := false, false
	for _, l := range p.layers {
		s.done, s.total = s.done+l.done, s.total+l.total
		switch l.status {
		case "Waiting":
			waiting = true
		case "Downloading", "Verifying Checksum", "Extracting":
			active = true
		}
	}
	s.queued = waiting && !active
	if s.done != p.last.done || status != "Downloading" {
		p.moved = now
	}
	p.last = s
	return s
}

// stalled 表示很久没有进展。排队不算：占着名额的镜像停住时，由拉它的一方放弃。
func (p *pullTrack) stalled(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.last.queued {
		p.moved = now
	}
	return now.Sub(p.moved) >= pullStall
}

// digest 查询镜像在仓库里的摘要；查不到时退回本地镜像记录的摘要。
func (d *docker) digest(ctx context.Context, ref string, auth *pb.SecretValue) (string, error) {
	local, err := d.localDigest(ctx, ref)
	if err != nil {
		return "", err
	}
	wait := dockerSlow
	if local != "" {
		wait = digestWait
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	r, err := d.c.DistributionInspect(ctx, ref, client.DistributionInspectOptions{EncodedRegistryAuth: encodeAuth(auth, ref)})
	switch {
	case err == nil:
		return r.Descriptor.Digest.String(), nil
	case local != "":
		return local, nil
	}
	return "", err
}

// localDigest 返回本地镜像从仓库拉下来时的摘要；没有这个镜像，或它是本地构建的，返回空。
func (d *docker) localDigest(ctx context.Context, ref string) (string, error) {
	repo, err := launch.RepoName(ref)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, digestWait)
	defer cancel()
	img, err := d.c.ImageInspect(ctx, ref)
	if err != nil { // 没有镜像，或 Docker 一时没回应：照常去问仓库
		return "", nil //nolint:nilerr // 理由同上
	}
	for _, rd := range img.RepoDigests {
		if n, err := reference.ParseNormalizedNamed(rd); err == nil && n.Name() == repo {
			if dg, ok := n.(reference.Digested); ok {
				return dg.Digest().String(), nil
			}
		}
	}
	return "", nil
}

// build 构建派生镜像，返回全部构建日志。
func (d *docker) build(ctx context.Context, x *launch.Derived, line func(string)) ([]string, error) {
	var buf bytes.Buffer
	t := tar.NewWriter(&buf)
	_ = t.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0o600, Size: int64(len(x.Dockerfile))})
	_, _ = t.Write([]byte(x.Dockerfile))
	_ = t.Close()
	ctx, cancel := bounded(ctx)
	defer cancel()
	r, err := d.c.ImageBuild(ctx, &buf, client.ImageBuildOptions{Tags: []string{x.Ref}, Remove: true, ForceRemove: true, Labels: map[string]string{wire.LabelOwned: "true", wire.LabelKind: "derived"}})
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Body.Close() }()
	var log []string
	dec := json.NewDecoder(bufio.NewReader(r.Body))
	for {
		var m jsonstream.Message
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			return log, nil
		} else if err != nil {
			return log, errors.Join(err, context.Cause(ctx))
		}
		if m.Error != nil {
			return append(log, m.Error.Message), errors.New(m.Error.Message)
		}
		for _, l := range strings.Split(strings.TrimSpace(m.Stream), "\n") {
			if l != "" {
				log = append(log, l)
				line(l)
			}
		}
	}
}

// mounted 返回引擎容器挂载的主机目录。
func (d *docker) mounted(ctx context.Context) (map[string]bool, error) {
	cs, err := d.owned(ctx, "member")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, c := range cs {
		for _, m := range c.Mounts {
			out[m.Source] = true
		}
	}
	return out, nil
}

// images 返回本地全部镜像的大小；键包括标签和摘要两种写法。
func (d *docker) images(ctx context.Context) (map[string]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, dockerSlow)
	defer cancel()
	r, err := d.c.ImageList(ctx, client.ImageListOptions{})
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, i := range r.Items {
		for _, n := range slices.Concat(i.RepoTags, i.RepoDigests) {
			if full, err := launch.Normalize(n); err == nil {
				out[full] = i.Size
			}
		}
	}
	return out, nil
}

func (d *docker) removeImage(ctx context.Context, ref string) error {
	ctx, cancel := context.WithTimeout(ctx, dockerSlow)
	defer cancel()
	// 不用 Force：正被任何容器引用的镜像由 Docker 拒绝删除。
	_, err := d.c.ImageRemove(ctx, ref, client.ImageRemoveOptions{PruneChildren: true})
	return err
}

// runOnce 运行一个一次性的辅助容器，返回标准输出和标准错误，并在结束后删除它。
func (d *docker) runOnce(ctx context.Context, o client.ContainerCreateOptions, line func(string)) ([]string, int, error) {
	if o.Config.Labels == nil {
		o.Config.Labels = map[string]string{}
	}
	o.Config.Labels[wire.LabelOwned], o.Config.Labels[wire.LabelKind] = "true", "check"
	ctx, cancel := bounded(ctx)
	defer cancel()
	id, err := d.create(ctx, o)
	if err != nil {
		return nil, -1, err
	}
	defer func() { _ = d.remove(context.WithoutCancel(ctx), id, 0) }()
	if err := d.start(ctx, id); err != nil {
		return nil, -1, err
	}
	var out []string
	if err := d.logs(ctx, id, "all", true, func(l logLine) bool {
		out = append(out, l.text)
		if line != nil {
			line(l.text)
		}
		return true
	}); err != nil {
		return out, -1, err
	}
	if ctx.Err() != nil {
		return out, -1, context.Cause(ctx)
	}
	w := d.c.ContainerWait(ctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case r := <-w.Result:
		return out, int(r.StatusCode), nil
	case err := <-w.Error:
		return out, -1, err
	}
}

var containerIDRe = regexp.MustCompile(`/containers/([0-9a-f]{64})/`)

// selfID 返回节点代理自己的容器标识；不在容器里运行时为空。
// 使用主机网络时主机名就是节点的名字，不能用来判断。
func selfID() string {
	if b, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
		if m := containerIDRe.FindSubmatch(b); m != nil {
			return string(m[1])
		}
	}
	return ""
}

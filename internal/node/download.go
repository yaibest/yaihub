// SPDX-License-Identifier: Apache-2.0

package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // git 的对象哈希就是 SHA-1，只用来核对上游的元数据
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
)

// remoteFile 是上游给出的文件信息。
type remoteFile struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256,omitempty"`
	GitSHA1 string `json:"gitSha1,omitempty"`
}

type helperTask struct {
	Source   string       `json:"source"`
	ID       string       `json:"id"`
	Revision string       `json:"revision"`
	Token    string       `json:"token,omitempty"`
	Endpoint string       `json:"endpoint,omitempty"`
	Dir      string       `json:"dir,omitempty"`
	Files    []remoteFile `json:"files,omitempty"`
}

type helperMsg struct {
	Type     string       `json:"type"`
	Message  string       `json:"message"`
	Auth     bool         `json:"auth"`
	Done     int64        `json:"done"`
	Path     string       `json:"path"`
	Revision string       `json:"revision"`
	Files    []remoteFile `json:"files"`
}

// errAuth 表示需要授权，重试没有意义。
var errAuth = errors.New("模型需要授权")

const (
	helperMemory   = 1 << 30
	listTimeout    = 2 * time.Minute
	downloadStall  = 5 * time.Minute
	minDownload    = time.Hour
	maxDownload    = 24 * time.Hour
	slowestPerSec  = 2 << 20 // 估算下载超时用的最低速度
	helperMaxLine  = 16 << 20
	helperErrLimit = 4096
)

// helpers 调用镜像内置的 Python 脚本。
type helpers struct {
	python, dir string
	proxy       *proxy
	xetCache    string
	caFile      func() string // 企业 CA 的证书包，空表示没有
	maxMemory   int64         // 脚本和它的子进程一共最多占多少内存
}

type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > helperErrLimit {
		t.b = t.b[len(t.b)-helperErrLimit:]
	}
	return len(p), nil
}

// run 执行一个脚本。任务经标准输入传入，令牌不会出现在命令行、环境变量和日志里。
func (h *helpers) run(ctx context.Context, script string, task helperTask, env []string, stall time.Duration, on func(helperMsg) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	in, err := json.Marshal(task)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, h.python, filepath.Join(h.dir, script))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 10 * time.Second
	purl := h.proxy.url()
	cmd.Env = append([]string{
		"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + h.xetCache, "LANG=C.UTF-8", "PYTHONDONTWRITEBYTECODE=1", "PYTHONUNBUFFERED=1",
		"HTTP_PROXY=" + purl, "HTTPS_PROXY=" + purl, "http_proxy=" + purl, "https_proxy=" + purl, "NO_PROXY=", "no_proxy=",
		"HF_HOME=" + h.xetCache, "HF_XET_CACHE=" + filepath.Join(h.xetCache, "xet"), "HF_HUB_DISABLE_TELEMETRY=1", "HF_HUB_DISABLE_PROGRESS_BARS=1",
		"HF_XET_CHUNK_CACHE_SIZE_BYTES=0", "MODELSCOPE_CACHE=" + h.xetCache,
		"MODELSCOPE_DOWNLOAD_INTRA_CLOUD=false", // 不探测阿里云的元数据地址：代理不放行它，每个文件都会白试几次
	}, env...)
	if ca := h.caFile(); ca != "" {
		cmd.Env = append(cmd.Env, "SSL_CERT_FILE="+ca, "REQUESTS_CA_BUNDLE="+ca)
	}
	cmd.Stdin = bytes.NewReader(in)
	var stderr tail
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动下载器失败：%w", err)
	}
	lines := make(chan helperMsg)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64<<10), helperMaxLine)
		for sc.Scan() {
			var m helperMsg
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue // SDK 偶尔会往标准输出打印提示
			}
			select {
			case lines <- m:
			case <-ctx.Done():
				return
			}
		}
	}()
	var failed error
	finished := false
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	last, lastDone := time.Now(), int64(-1)
loop:
	for {
		select {
		case m, ok := <-lines:
			if !ok {
				break loop
			}
			switch m.Type {
			case "error":
				failed = errors.New(m.Message)
				if m.Auth {
					failed = fmt.Errorf("%w：%s", errAuth, m.Message)
				}
				continue
			case "done", "result":
				finished = true
			case "progress":
				if m.Done != lastDone {
					last, lastDone = time.Now(), m.Done
				}
			default:
				last = time.Now()
			}
			if err := on(m); err != nil {
				cancel(err)
				break loop
			}
		case <-tick.C:
			if rss := groupRSS(cmd.Process.Pid); rss > h.maxMemory {
				cancel(fmt.Errorf("下载器占用内存 %s，超过上限，已终止", bytesText(rss)))
			} else if stall > 0 && time.Since(last) > stall {
				cancel(fmt.Errorf("下载 %s 内没有任何进展，已终止", stall))
			}
		case <-ctx.Done():
			break loop
		}
	}
	werr := cmd.Wait()
	switch {
	case ctx.Err() != nil:
		return context.Cause(ctx)
	case failed != nil:
		return failed
	case werr != nil || !finished:
		msg := strings.TrimSpace(string(stderr.b))
		if task.Token != "" {
			msg = strings.ReplaceAll(msg, task.Token, "***")
		}
		if msg != "" {
			slog.Warn("下载器的错误输出", "stderr", msg)
		}
		return fmt.Errorf("下载器异常退出（%v）", werr)
	}
	return nil
}

// 各模型源的官方域名。镜像站常把请求重定向到官方的存储域名，所以配置了镜像站时也保留它们。
var sourceHosts = map[api.ModelSource][]string{
	api.SourceHuggingFace: {"*.huggingface.co", "*.hf.co"},
	api.SourceModelScope:  {"*.modelscope.cn", "*.aliyuncs.com"},
}

func sourceSettings(s *api.EnvSettings, src api.ModelSource) api.ModelSourceSettings {
	if src == api.SourceModelScope {
		return s.Modelscope
	}
	return s.Huggingface
}

// allowedHosts 汇总允许的下载域名。
func allowedHosts(s *api.EnvSettings) []string {
	out := slices.Clone(s.DownloadAllowHosts)
	for src, hosts := range sourceHosts {
		out = append(out, hosts...)
		if u, err := url.Parse(sourceSettings(s, src).Endpoint); err == nil && u.Hostname() != "" {
			out = append(out, u.Hostname())
		}
	}
	return out
}

func proxyFor(s *api.EnvSettings) proxyConfig {
	return proxyConfig{hosts: allowedHosts(s), httpProxy: s.HttpProxy, httpsProxy: s.HttpsProxy, noProxy: s.NoProxy, bytesPerS: int64(s.DownloadLimitMBps) << 20}
}

// xetEnv：配置了第三方镜像站时关闭 Xet，见设计 14“Xet 与镜像站”。
func xetEnv(endpoint string) []string {
	if endpoint != "" {
		return []string{"HF_HUB_DISABLE_XET=1"}
	}
	return nil
}

// list 查询文件清单。
func (h *helpers) list(ctx context.Context, ref api.ModelRef, endpoint, token string) (string, []remoteFile, error) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	var rev string
	var files []remoteFile
	err := h.run(ctx, "list_files.py", helperTask{Source: string(ref.Source), ID: ref.Id, Revision: ref.Revision, Token: token, Endpoint: endpoint}, xetEnv(endpoint), 0, func(m helperMsg) error {
		rev, files = m.Revision, m.Files
		return nil
	})
	if err != nil {
		return "", nil, fmt.Errorf("查询模型文件列表失败：%w", err)
	}
	for _, f := range files {
		if !safePath(f.Path) {
			return "", nil, fmt.Errorf("模型仓库里的文件路径不合法：%q", f.Path)
		}
	}
	return rev, files, nil
}

// safePath 拒绝绝对路径和向上跳出目录的路径。
func safePath(p string) bool {
	return p != "" && p != "." && p != ".." && !path.IsAbs(p) && path.Clean(p) == p && !strings.HasPrefix(p, "../") && !strings.ContainsAny(p, "\\\x00")
}

func downloadTimeout(size int64) time.Duration {
	return min(max(time.Duration(size/slowestPerSec)*time.Second, minDownload), maxDownload)
}

// glob 把 HF 风格的通配符变成正则：* 可以跨目录；以 / 结尾表示整个目录。
func glob(p string) *regexp.Regexp {
	if strings.HasSuffix(p, "/") {
		p += "*"
	}
	q := regexp.QuoteMeta(p)
	q = strings.ReplaceAll(strings.ReplaceAll(q, `\*`, ".*"), `\?`, ".")
	return regexp.MustCompile("^" + q + "$")
}

func matchAny(p string, pats []string) bool {
	return slices.ContainsFunc(pats, func(g string) bool { return glob(g).MatchString(p) })
}

// 仓库里有 safetensors 时，这些是同一份权重的其他格式，或与推理无关。
var duplicateWeights = []string{"*.bin", "*.pt", "*.pth", "*.ckpt", "*.onnx", "*.onnx_data", "*.gguf", "*.ggml", "*.h5", "*.msgpack", "*.tflite", "*.ot", "*.mlmodel"}

func duplicateWeight(p string) bool {
	top, _, nested := strings.Cut(p, "/")
	return nested && slices.Contains(wire.DuplicateWeightDirs, top) || matchAny(p, duplicateWeights)
}

var alwaysSkip = []string{".gitattributes", ".gitignore", "*.md", "*.png", "*.jpg", "*.jpeg", "*.gif", "*.mp4", "*.pdf"}

// selectFiles 按默认规则和部署里的 include、exclude 选出要下载的文件。
func selectFiles(files []remoteFile, include, exclude []string) []remoteFile {
	st := slices.ContainsFunc(files, func(f remoteFile) bool { return strings.HasSuffix(f.Path, ".safetensors") })
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	twice := wire.PipelineDuplicates(paths)
	var out []remoteFile
	for _, f := range files {
		if matchAny(f.Path, exclude) {
			continue
		}
		if len(include) > 0 {
			if matchAny(f.Path, include) {
				out = append(out, f)
			}
			continue
		}
		if matchAny(f.Path, alwaysSkip) || st && duplicateWeight(f.Path) || twice[f.Path] {
			continue
		}
		out = append(out, f)
	}
	return out
}

// verifyFile 核对大小和校验值，返回算出的 sha256。没有 sha256 的小文件用 git 对象哈希核对。
func verifyFile(ctx context.Context, file string, want remoteFile) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if st.Size() != want.Size {
		return "", fmt.Errorf("%s 校验不通过：大小应为 %d 字节，实际 %d 字节", want.Path, want.Size, st.Size())
	}
	h := sha256.New()
	var w io.Writer = h
	g := sha1.New() //nolint:gosec // 见上
	useGit := want.SHA256 == "" && len(want.GitSHA1) == 40
	if useGit {
		_, _ = fmt.Fprintf(g, "blob %d\x00", want.Size)
		w = io.MultiWriter(h, g)
	}
	if _, err := io.Copy(w, &ctxReader{ctx, f}); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if want.SHA256 != "" && !strings.EqualFold(sum, want.SHA256) {
		return "", fmt.Errorf("%s 校验不通过：sha256 应为 %s，实际 %s", want.Path, want.SHA256, sum)
	}
	if useGit && hex.EncodeToString(g.Sum(nil)) != want.GitSHA1 {
		return "", fmt.Errorf("%s 校验不通过：与仓库记录的哈希不一致", want.Path)
	}
	return sum, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}

func bytesText(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d 字节", n)
}

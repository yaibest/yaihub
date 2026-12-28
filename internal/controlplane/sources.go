// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	defaultHF = "https://huggingface.co"
	defaultMS = "https://modelscope.cn"
)

var commitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// source 是访问某个模型源所需的信息。
type source struct {
	kind            api.ModelSource
	endpoint, token string
}

// modelSource 按环境配置得到模型源的地址和令牌。
func (s *Server) modelSource(ctx context.Context, ref api.ModelRef, env api.EnvSettings) (source, error) {
	src := source{kind: ref.Source, endpoint: defaultHF}
	set := env.Huggingface
	if ref.Source == api.SourceModelScope {
		src.endpoint, set = defaultMS, env.Modelscope
	}
	if set.Endpoint != "" {
		src.endpoint = strings.TrimRight(set.Endpoint, "/")
	}
	sec := ref.TokenSecret
	if sec == "" {
		sec = set.TokenSecret
	}
	if sec != "" {
		_, v, err := s.openSecret(ctx, s.db, sec)
		if err != nil {
			return src, err
		}
		src.token = v
	}
	return src, nil
}

type sourceError struct {
	status int
	url    string
	err    error
}

func (e *sourceError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("%s 返回 HTTP %d", e.url, e.status)
}

func (s *Server) fetch(ctx context.Context, src source, path string, v any) error {
	body, err := s.open(ctx, src, path)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	return json.NewDecoder(io.LimitReader(body, 32<<20)).Decode(v)
}

// open 读模型源上的一个地址，调用方负责关掉。
func (s *Server) open(ctx context.Context, src source, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.endpoint+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "model-deployer")
	if src.token != "" {
		req.Header.Set("Authorization", "Bearer "+src.token)
	}
	resp, err := s.hub.Do(req)
	if err != nil {
		return nil, &sourceError{err: err}
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, &sourceError{status: resp.StatusCode, url: src.endpoint}
	}
	return resp.Body, nil
}

// modelInfo 是从模型源读到的信息。
type modelInfo struct {
	Revision string
	Task     string
	Arch     string
	weights
}

// weights 是由文件列表看出来的权重情况。
type weights struct {
	Size     int64
	Denoiser int64 // 组件式仓库里反复计算的生成部分
	GGUF     bool  // 只有 GGUF 权重
	Pipeline bool  // 由几个组件组成，见 wire.PipelineIndex
}

func escapeRepo(id string) string {
	parts := strings.Split(id, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

// lookup 把分支名解析成提交哈希，并读取类型和大小。
func (s *Server) lookup(ctx context.Context, src source, ref api.ModelRef) (modelInfo, error) {
	if src.kind == api.SourceModelScope {
		return s.lookupMS(ctx, src, ref)
	}
	rev := ref.Revision
	if rev == "" {
		rev = "main"
	}
	var d struct {
		Sha      string `json:"sha"`
		Pipeline string `json:"pipeline_tag"`
		Config   struct {
			Architectures []string `json:"architectures"`
		} `json:"config"`
		Siblings []struct {
			Name string `json:"rfilename"`
			Size int64  `json:"size"`
		} `json:"siblings"`
	}
	if err := s.fetch(ctx, src, "/api/models/"+escapeRepo(ref.Id)+"/revision/"+url.PathEscape(rev)+"?blobs=true", &d); err != nil {
		return modelInfo{}, err
	}
	out := modelInfo{Revision: d.Sha, Task: d.Pipeline}
	if len(d.Config.Architectures) > 0 {
		out.Arch = d.Config.Architectures[0]
	}
	files := map[string]int64{}
	for _, f := range d.Siblings {
		files[f.Name] = f.Size
	}
	out.weights = weightSize(files)
	return out, nil
}

func (s *Server) lookupMS(ctx context.Context, src source, ref api.ModelRef) (modelInfo, error) {
	rev := ref.Revision
	if rev == "" {
		rev = "master"
	}
	base := "/api/v1/models/" + escapeRepo(ref.Id)
	out := modelInfo{Revision: rev}
	if !commitRe.MatchString(rev) {
		type named struct{ Revision, Sha string }
		var d struct {
			Data struct {
				RevisionMap struct{ Branches, Tags []named }
			}
		}
		if err := s.fetch(ctx, src, base+"/revisions", &d); err != nil {
			return out, err
		}
		i := slices.IndexFunc(d.Data.RevisionMap.Branches, func(n named) bool { return n.Revision == rev })
		j := slices.IndexFunc(d.Data.RevisionMap.Tags, func(n named) bool { return n.Revision == rev })
		switch {
		case i >= 0:
			out.Revision = d.Data.RevisionMap.Branches[i].Sha
		case j >= 0:
			out.Revision = d.Data.RevisionMap.Tags[j].Sha
		default:
			return out, &sourceError{err: fmt.Errorf("仓库里没有名为 %q 的分支或标签", rev)}
		}
	}
	var m struct {
		Data struct {
			Architectures []string
			Tasks         []struct{ Name string }
			StorageSize   int64
		}
	}
	// 类型和大小只用于提示，读不到不影响部署。
	if err := s.fetch(ctx, src, base, &m); err == nil {
		out.Size = m.Data.StorageSize
		if len(m.Data.Architectures) > 0 {
			out.Arch = m.Data.Architectures[0]
		}
		if len(m.Data.Tasks) > 0 {
			out.Task = m.Data.Tasks[0].Name
		}
	}
	// StorageSize 是整个仓库的大小，几种格式的权重会重复算，所以优先按文件算。
	var l struct {
		Data struct {
			Files []struct {
				Path string
				Size int64
			}
		}
	}
	if err := s.fetch(ctx, src, base+"/repo/files?Recursive=true&Revision="+url.QueryEscape(out.Revision), &l); err == nil {
		files := map[string]int64{}
		for _, f := range l.Data.Files {
			files[f.Path] = f.Size
		}
		if x := weightSize(files); x.Size > 0 || x.GGUF {
			out.weights = x
		}
	}
	return out, nil
}

// weightSize 估算权重大小：有 safetensors 时只算它，避免把重复的格式和精度算两遍。
// 子目录里自带 config.json 的是模型的另一个组件，例如语音合成的 speech_tokenizer/，要一起加载。
// 下载时跳过的目录不算，例如 gpt-oss 的 original/ 也带 config.json，里面是同一份权重。
// 只有 GGUF 时大小是 0：里面通常是多种量化，加起来没有意义。
func weightSize(files map[string]int64) (w weights) {
	var st, variant, other int64
	twice := wire.PipelineDuplicates(slices.Collect(maps.Keys(files)))
	w.Pipeline = twice != nil
	for n, sz := range files {
		if twice[n] {
			continue
		}
		if top, _, nested := strings.Cut(n, "/"); nested && slices.Contains(wire.DuplicateWeightDirs, top) {
			continue
		}
		switch {
		case strings.HasSuffix(n, ".safetensors") && (path.Dir(n) == "." || files[path.Dir(n)+"/config.json"] > 0):
			if wire.VariantRe.MatchString(n) {
				variant += sz
			} else {
				st += sz
			}
			if d := path.Dir(n); w.Pipeline && (strings.HasPrefix(d, "transformer") || strings.HasPrefix(d, "unet")) {
				w.Denoiser += sz
			}
		case strings.HasSuffix(n, ".safetensors"), strings.HasSuffix(n, ".bin"), strings.HasSuffix(n, ".pt"), strings.HasSuffix(n, ".pth"):
			other += sz
		case strings.HasSuffix(n, ".gguf"):
			w.GGUF = true
		}
	}
	w.Size = cmp.Or(st, variant, other)
	w.GGUF = w.GGUF && w.Size == 0
	return w
}

// pinModel 固定模型版本。已经是提交哈希时不需要联网。
func (s *Server) pinModel(ctx context.Context, ref api.ModelRef, env api.EnvSettings) (api.ModelRef, modelInfo, error) {
	switch ref.Source {
	case api.SourceLocal:
		return ref, modelInfo{}, nil
	case api.SourceImported:
		var found bool
		if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM models WHERE id=$1)`, wire.ModelID(ref)).Scan(&found); err != nil {
			return ref, modelInfo{}, err
		}
		if !found {
			return ref, modelInfo{}, invalid("没有导入过 %s 的版本 %q。请先运行 yaihub model import", ref.Id, ref.Revision)
		}
		return ref, modelInfo{Revision: ref.Revision}, nil
	}
	if commitRe.MatchString(ref.Revision) {
		return ref, modelInfo{Revision: ref.Revision}, nil
	}
	src, err := s.modelSource(ctx, ref, env)
	if err != nil {
		return ref, modelInfo{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	info, err := s.lookup(ctx, src, ref)
	if err != nil {
		return ref, info, explainSource(ref, src, err)
	}
	if !commitRe.MatchString(info.Revision) {
		return ref, info, invalid("%s 没有返回提交哈希，无法固定模型版本；请在 revision 里直接填写提交哈希", src.endpoint)
	}
	ref.Revision = info.Revision
	return ref, info, nil
}

func explainSource(ref api.ModelRef, src source, err error) error {
	var e *sourceError
	if errors.As(err, &e) {
		switch e.status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return invalid("没有权限访问模型 %s，或模型不存在。请检查名字；需要授权的模型请把访问令牌存为凭据，并在 model.tokenSecret 里引用", ref.Id)
		case http.StatusNotFound:
			if ref.Revision == "" {
				return invalid("在 %s 上找不到模型 %s。同一个模型在 Hugging Face 和 ModelScope 上的组织名有时不同，也可以换一个来源", src.endpoint, ref.Id)
			}
			return invalid("在 %s 上找不到模型 %s 的版本 %q", src.endpoint, ref.Id, ref.Revision)
		}
	}
	other := ""
	if ref.Source == api.SourceHuggingFace {
		other = "，或把来源改成 modelscope"
	}
	return invalid("控制面无法从 %s 查询模型版本：%v。可以在 revision 里直接填写 40 位提交哈希跳过查询，或配置镜像站%s", src.endpoint, err, other)
}

// ---------- 镜像 ----------

// RewriteImage 按规则改写镜像地址，前缀最长的规则优先。
func RewriteImage(ref string, rules []api.ImageRewrite) string {
	full := ref
	first, _, hasSlash := strings.Cut(ref, "/")
	if !hasSlash {
		full = "docker.io/library/" + ref
	} else if !strings.ContainsAny(first, ".:") && first != "localhost" {
		full = "docker.io/" + ref
	}
	best := -1
	for i, r := range rules {
		from := strings.TrimSuffix(strings.TrimSuffix(r.From, "*"), "/")
		if strings.HasPrefix(full, from+"/") && (best < 0 || len(from) > len(strings.TrimSuffix(strings.TrimSuffix(rules[best].From, "*"), "/"))) {
			best = i
		}
	}
	if best < 0 {
		return ref
	}
	from := strings.TrimSuffix(strings.TrimSuffix(rules[best].From, "*"), "/")
	to := strings.TrimSuffix(strings.TrimSuffix(rules[best].To, "*"), "/")
	return to + strings.TrimPrefix(full, from)
}

// pinImage 把标签解析成摘要，返回“仓库:标签@摘要”。解析不了时原样返回并说明原因，不拦截部署。
func (s *Server) pinImage(ctx context.Context, image string, env api.EnvSettings) (string, string) {
	if strings.Contains(image, "@sha256:") {
		return image, ""
	}
	actual := RewriteImage(image, env.ImageRewrites)
	digest, err := firstOK(ctx, nodeLookupDelay, func(c context.Context) (string, error) {
		c, cancel := context.WithTimeout(c, 10*time.Second)
		defer cancel()
		return s.imageDigest(c, actual, env)
	}, func(c context.Context) (string, error) { return s.nodes.resolveImage(c, image) })
	if err != nil {
		return image, fmt.Sprintf("无法把镜像 %s 固定到摘要（%v），各节点会按标签拉取，内容可能不一致", image, err)
	}
	return image + "@" + digest, ""
}

// nodeLookupDelay 是控制面自己查多久没有结果，就同时请节点代查：控制面可能不能访问外网，干等会让部署卡住很久。
const nodeLookupDelay = 2 * time.Second

// firstOK 先运行 main；它失败或过了 delay 还没有结果时，同时运行 backup。返回先成功的结果；都失败时返回 main 的错误。
func firstOK(ctx context.Context, delay time.Duration, main, backup func(context.Context) (string, error)) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		main bool
		v    string
		err  error
	}
	out := make(chan result, 2)
	run := func(isMain bool, f func(context.Context) (string, error)) {
		go func() {
			v, err := f(ctx)
			out <- result{isMain, v, err}
		}()
	}
	run(true, main)
	t := time.NewTimer(delay)
	defer t.Stop()
	var mainErr error
	started := false
	start := func() {
		if !started {
			started = true
			run(false, backup)
		}
	}
	for left := 2; left > 0; {
		select {
		case <-t.C:
			start()
		case r := <-out:
			if r.err == nil {
				return r.v, nil
			}
			if r.main {
				mainErr = r.err
				start()
			}
			left--
		}
	}
	return "", mainErr
}

func (s *Server) imageDigest(ctx context.Context, image string, env api.EnvSettings) (string, error) {
	ref, err := name.ParseReference(image)
	if err != nil {
		return "", err
	}
	auth := authn.Anonymous
	for _, sec := range env.RegistrySecrets {
		x, v, err := s.openSecret(ctx, s.db, sec)
		if err != nil {
			return "", err
		}
		if x.Registry == ref.Context().RegistryStr() || (x.Registry == "docker.io" && ref.Context().RegistryStr() == name.DefaultRegistry) {
			auth = &authn.Basic{Username: x.Username, Password: v}
		}
	}
	d, err := remote.Head(ref, remote.WithContext(ctx), remote.WithAuth(auth), remote.WithUserAgent("model-deployer"))
	if err != nil {
		return "", err
	}
	return d.Digest.String(), nil
}

// ---------- 模型识别 ----------

// notPipeline 用在搜索结果和部署前的提示里。
const notPipeline = "多半是给 ComfyUI 等工具用的单个文件，或只是 LoRA，可能不能直接部署"

var taskTypes = map[string]api.ModelHintsType{
	"text-generation": "chat", "image-text-to-text": "chat", "any-to-any": "chat", "audio-text-to-text": "chat", "video-text-to-text": "chat",
	"feature-extraction": "embedding", "sentence-similarity": "embedding", "sentence-embedding": "embedding",
	"text-ranking": "rerank", "text-classification": "rerank",
	"automatic-speech-recognition": "asr", "auto-speech-recognition": "asr",
	"text-to-speech": "tts", "text-to-audio": "tts",
	"text-to-image": "image", "text-to-image-synthesis": "image", "image-to-image": "image", "image-text-to-image": "image",
}

// identify 读取模型元数据。只用于提示和预填，任何一步失败都不影响部署。
func (s *Server) identify(ctx context.Context, ref api.ModelRef, env api.EnvSettings, node string) api.ModelHints {
	h := api.ModelHints{Warnings: []string{}}
	fail := func(err error) api.ModelHints {
		h.Warnings = append(h.Warnings, "无法识别模型："+err.Error()+"。仍可以继续部署")
		return h
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	file := ""
	if ref.Source != api.SourceLocal && ref.Source != api.SourceImported {
		src, err := s.modelSource(ctx, ref, env)
		if err != nil {
			return fail(err)
		}
		info, err := s.lookup(ctx, src, ref)
		if err != nil {
			return fail(explainSource(ref, src, err))
		}
		h.Revision, h.Architecture, h.SizeBytes, h.DenoiserBytes, h.Type = info.Revision, info.Arch, info.Size, info.Denoiser, taskTypes[info.Task]
		file = "config.json"
		if info.Pipeline {
			file = wire.PipelineIndex
		} else if h.Type == "image" {
			h.Warnings = append(h.Warnings, "仓库里没有 "+wire.PipelineIndex+"："+notPipeline)
		}
		if info.GGUF {
			h.Warnings = append(h.Warnings, "这个仓库只有 GGUF 权重，通常放着多种量化，算不出要用多少显存。建议换成 safetensors 权重的仓库")
		}
		ref.Revision = info.Revision
	}
	raw, err := s.modelConfig(ctx, ref, file, env, node)
	switch {
	case err == nil:
	case h.Type == "image" && file != wire.PipelineIndex:
		return h // 上面已经说明了
	case ref.Source == api.SourceLocal, ref.Source == api.SourceImported:
		return fail(err)
	default:
		h.Warnings = append(h.Warnings, "读不到 "+file+"，无法核对架构和注意力头数。仍可以继续部署")
		return h
	}
	readConfig(raw, &h)
	return h
}

// modelConfig 读模型的配置文件。上游仓库的 ref 要写明版本；本地和导入的模型不看 file，由节点挑。
func (s *Server) modelConfig(ctx context.Context, ref api.ModelRef, file string, env api.EnvSettings, node string) (json.RawMessage, error) {
	if ref.Source == api.SourceLocal || ref.Source == api.SourceImported {
		return s.nodes.readModelMeta(ctx, ref, node)
	}
	src, err := s.modelSource(ctx, ref, env)
	if err != nil {
		return nil, err
	}
	p := "/" + escapeRepo(ref.Id) + "/resolve/" + url.PathEscape(ref.Revision) + "/" + file
	if ref.Source == api.SourceModelScope {
		p = "/models" + p
	}
	var m json.RawMessage
	err = s.fetch(ctx, src, p, &m)
	return m, err
}

// seesImages 判断模型能不能看图，读不到时返回 nil。只影响界面，所以等得很短，也不报错。
func (s *Server) seesImages(ctx context.Context, ref api.ModelRef, env api.EnvSettings) *bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	raw, err := s.modelConfig(ctx, ref, "config.json", env, "")
	if err != nil {
		return nil
	}
	var h api.ModelHints
	readConfig(raw, &h)
	return h.Vision
}

// hasVision 看 config.json 的前两层有没有视觉部分。各家叫法不一：vision_config、visual、vision_tower，全模态模型放在 thinker_config 里。
func hasVision(raw []byte, depth int) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	for k, v := range m {
		if x := string(v); (strings.Contains(k, "vision") || strings.Contains(k, "visual")) && x != "null" && x != "false" && x != "{}" {
			return true
		}
		if depth > 1 && hasVision(v, depth-1) {
			return true
		}
	}
	return false
}

// configFields 是 config.json 里用得到的字段。
type configFields struct {
	Architectures []string `json:"architectures"`
	Heads         int      `json:"num_attention_heads"`
	Layers        int      `json:"num_hidden_layers"`
	Context       int      `json:"max_position_embeddings"`
	KVHeads       int      `json:"num_key_value_heads"`
	HeadDim       int      `json:"head_dim"`
	Hidden        int      `json:"hidden_size"`

	// 下面这些说明 KV 缓存不是“每层都存全部历史”，套公式会算错。
	LoraRank      int             `json:"kv_lora_rank"`
	SlidingWindow int             `json:"sliding_window"`
	UseSliding    *bool           `json:"use_sliding_window"`
	LayerTypes    []string        `json:"layer_types"`
	State         json.RawMessage `json:"state_size"`
	MambaState    json.RawMessage `json:"mamba_d_state"`
	Linear        json.RawMessage `json:"linear_attn_config"`
}

// kvBytes 估算每个 token 占多少 KV 缓存：2 × 层数 × KV 头数 × 每头维度 × 2 字节。结构特殊时返回 0。
func (c *configFields) kvBytes() int64 {
	sliding := c.SlidingWindow > 0 && deref(c.UseSliding) || c.SlidingWindow > 0 && c.UseSliding == nil
	special := slices.ContainsFunc(c.LayerTypes, func(t string) bool { return t != "full_attention" })
	if c.LoraRank > 0 || sliding || special || len(c.State)+len(c.MambaState)+len(c.Linear) > 0 {
		return 0
	}
	kv, dim := cmp.Or(c.KVHeads, c.Heads), c.HeadDim
	if dim == 0 && c.Heads > 0 {
		dim = c.Hidden / c.Heads
	}
	return 2 * int64(c.Layers) * int64(kv) * int64(dim) * 2
}

// readConfig 从 config.json 补充提示信息。多模态模型的参数在 text_config 里。
func readConfig(raw []byte, h *api.ModelHints) {
	var c struct {
		configFields
		Text       configFields   `json:"text_config"`
		Dtype      string         `json:"dtype"`
		TorchDtype string         `json:"torch_dtype"` // 旧名字
		Auto       map[string]any `json:"auto_map"`    // 指向仓库里的 .py 文件
		Pipeline   string         `json:"_class_name"` // 组件式仓库的 model_index.json 才有
	}
	if json.Unmarshal(raw, &c) != nil {
		h.Warnings = append(h.Warnings, "config.json 不是合法的 JSON")
		return
	}
	if c.Pipeline != "" {
		h.Architecture = c.Pipeline
		if h.Type == "" && strings.Contains(strings.ToLower(c.Pipeline), "image") {
			h.Type = "image"
		}
		return
	}
	h.Dtype = cmp.Or(c.Dtype, c.TorchDtype)
	vision := hasVision(raw, 2)
	h.Vision = &vision
	if h.RemoteCode = len(c.Auto) > 0; h.RemoteCode {
		h.Warnings = append(h.Warnings, "这个仓库带有自己的代码。引擎没有内置支持它时，要打开“远程代码”才能启动；只对信任的来源打开")
	}
	pick := func(a, b int) int {
		if a > 0 {
			return a
		}
		return b
	}
	h.AttentionHeads, h.Layers, h.ContextLength = pick(c.Heads, c.Text.Heads), pick(c.Layers, c.Text.Layers), pick(c.Context, c.Text.Context)
	if h.KvBytesPerToken = c.kvBytes(); c.Text.Layers > 0 {
		h.KvBytesPerToken = c.Text.kvBytes()
	}
	if len(c.Architectures) > 0 {
		h.Architecture = c.Architectures[0]
	}
	if h.Type == "" {
		switch a := strings.ToLower(h.Architecture); {
		case strings.Contains(a, "whisper"), strings.Contains(a, "asr"), strings.Contains(a, "speechseq2seq"):
			h.Type = "asr"
		case strings.Contains(a, "tts"):
			h.Type = "tts"
		case strings.Contains(a, "sequenceclassification"):
			h.Type = "rerank"
		case strings.HasSuffix(a, "forcausallm"), strings.HasSuffix(a, "forconditionalgeneration"):
			h.Type = "chat"
		case strings.HasSuffix(a, "model"):
			h.Type = "embedding"
		}
	}
}

// suggestDevices 按权重大小和现有的卡估算每副本需要几张卡，取 2 的幂。图片模型不拆到几张卡上，不估。
func suggestDevices(h *api.ModelHints, w *World) int {
	size := h.SizeBytes
	if size <= 0 || h.Type == "image" {
		return 0
	}
	count := map[int64]int{}
	for _, n := range w.Nodes {
		for _, d := range n.Devices {
			count[d.Info.MemoryBytes]++
		}
	}
	var mem int64
	for m, c := range count {
		if m > 0 && (mem == 0 || c > count[mem] || (c == count[mem] && m > mem)) {
			mem = m
		}
	}
	if mem == 0 {
		return 0
	}
	// 权重之外留 30% 给 KV 缓存和运行时开销。
	n := 1
	for float64(n)*float64(mem)*0.9 < float64(size)*1.3 && n < 1024 {
		n *= 2
	}
	return n
}

// modelHints 是针对具体配置的提示。
func modelHints(h api.ModelHints, ev *api.EngineVersionSpec, l catalog.Layout, w *World) []api.Hint {
	var out []api.Hint
	for _, x := range h.Warnings {
		out = append(out, api.Hint{Level: api.LevelInfo, Message: x})
	}
	if h.Architecture != "" && len(ev.Architectures) > 0 && !slices.Contains(ev.Architectures, h.Architecture) {
		out = append(out, api.Hint{Level: api.LevelWarn, Message: fmt.Sprintf("%s %s 的已知架构里没有 %s，可能不支持，仍可尝试启动", ev.Engine, ev.Name, h.Architecture)})
	}
	if h.AttentionHeads > 0 && h.AttentionHeads%l.TP != 0 {
		out = append(out, api.Hint{Level: api.LevelWarn, Message: fmt.Sprintf("模型有 %d 个注意力头，不能被张量并行度 %d 整除，大概率启动失败", h.AttentionHeads, l.TP)})
	}
	if n := suggestDevices(&h, w); n > l.Devices() {
		out = append(out, api.Hint{Level: api.LevelWarn, Message: fmt.Sprintf("模型权重约 %.0f GB，按现有加速卡估算每副本需要 %d 张，当前配置是 %d 张，可能显存不足", float64(h.SizeBytes)/1e9, n, l.Devices())})
	}
	return out
}

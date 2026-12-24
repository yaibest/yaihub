// SPDX-License-Identifier: Apache-2.0

package bench

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"

	catalogdata "github.com/yaibest/yaihub/catalog"
	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/yamlx"
)

// Tool 是 catalog/benchmarks 里的一个压测工具：镜像、参数模板和输出格式。换工具或换版本只改数据。
type Tool struct {
	Kind        string              `json:"kind"`
	Name        string              `json:"name"`
	Title       string              `json:"title"`
	Version     string              `json:"version"`
	Image       string              `json:"image"`
	Entrypoint  []string            `json:"entrypoint"` // 空表示用镜像自带的
	Types       []string            `json:"types"`      // 能压的模型类型
	Shapes      []string            `json:"shapes"`     // 能按流量形状压的模型类型
	Endpoints   map[string]string   `json:"endpoints"`
	Tokenizer   bool                `json:"tokenizer"`
	Format      string              `json:"format"`
	Result      string              `json:"result"`
	KeyFile     bool                `json:"keyFile"` // 密钥写进 in/key
	KeyEnv      string              `json:"keyEnv"`
	Counted     bool                `json:"counted"` // 只能指定请求数，不能指定时长
	Env         map[string]string   `json:"env"`
	Args        []string            `json:"args"`
	Concurrency []string            `json:"concurrency"`
	Rate        []string            `json:"rate"`
	Synthetic   []string            `json:"synthetic"`
	Shape       []string            `json:"shape"`
	TypeArgs    map[string][]string `json:"typeArgs"` // 某个类型专用的参数；有它就不用 synthetic
}

// Tools 加载内置的压测工具。
func Tools() ([]Tool, error) {
	files, err := fs.Glob(catalogdata.FS, "benchmarks/*.yaml")
	if err != nil {
		return nil, err
	}
	var out []Tool
	for _, f := range files {
		b, err := catalogdata.FS.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var t Tool
		if _, err := yamlx.Decode(b, &t); err != nil {
			return nil, fmt.Errorf("%s：%w", f, err)
		}
		if t.Kind != "BenchmarkTool" || t.Name == "" || t.Image == "" || len(t.Types) == 0 || t.Result == "" || len(t.Concurrency) == 0 || len(t.Rate) == 0 {
			return nil, fmt.Errorf("%s：缺少 kind、name、image、types、result、concurrency 或 rate", f)
		}
		out = append(out, t)
	}
	return out, nil
}

// ToolFor 选出能压这种模型的工具。
func ToolFor(tools []Tool, kind string) (*Tool, error) {
	for i := range tools {
		if slices.Contains(tools[i].Types, kind) {
			return &tools[i], nil
		}
	}
	return nil, fmt.Errorf("没有能压测 %s 模型的工具", kind)
}

// Plan 是一次运行的要求。
type Plan struct {
	Type, Target, Model    string
	Rate                   bool // Load 是请求率而不是并发
	Load, Seconds          float64
	Count                  int
	Seed                   int
	Input, Output, Prefix  int
	Shape                  []Length // 非空时按流量形状
	Language, Voice, Token string   // Token 是临时密钥
}

// Length 是线上一个请求的输入和输出长度。
type Length struct {
	In  int `db:"input_tokens"`
	Out int `db:"output_tokens"`
}

// Job 是要在节点上运行的容器：镜像、命令和输入文件。
type Job struct {
	Image      string            `json:"image"`
	Entrypoint []string          `json:"entrypoint,omitempty"`
	Args       []string          `json:"args"`
	Env        map[string]string `json:"env,omitempty"`
	Files      map[string][]byte `json:"files,omitempty"` // 写进只读挂载的 /bench/in
	Result     string            `json:"result"`
	Format     string            `json:"format"`
	Audio      []float64         `json:"audio,omitempty"`
}

var placeholder = regexp.MustCompile(`\{\{(\w+)\}\}`)

func expand(in []string, vars map[string]string) ([]string, error) {
	var err error
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, placeholder.ReplaceAllStringFunc(s, func(m string) string {
			v, ok := vars[m[2:len(m)-2]]
			if !ok && err == nil {
				err = fmt.Errorf("压测工具的参数 %q 里有未知的占位符 %s", s, m)
			}
			return v
		}))
	}
	return out, err
}

// Build 按模板生成容器的命令和输入文件。
func (t *Tool) Build(p *Plan) (*Job, error) {
	extra := map[string]string{}
	if p.Voice != "" {
		extra["voice"] = p.Voice
	}
	body, _ := json.Marshal(extra)
	num := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	vars := map[string]string{"target": p.Target, "model": p.Model, "endpoint": t.Endpoints[p.Type], "load": num(p.Load), "seconds": num(p.Seconds), "count": strconv.Itoa(p.Count),
		"seed": strconv.Itoa(p.Seed), "input_tokens": strconv.Itoa(p.Input), "output_tokens": strconv.Itoa(p.Output), "prefix_tokens": strconv.Itoa(p.Prefix), "language": p.Language, "extra_body": string(body)}
	for _, v := range []string{p.Target, p.Model} { // 会写进 JSON 参数
		if strings.ContainsAny(v, "\"\\\n") {
			return nil, fmt.Errorf("%q 里有不能用在压测参数里的字符", v)
		}
	}
	args := slices.Clone(t.Args)
	if p.Rate {
		args = append(args, t.Rate...)
	} else {
		args = append(args, t.Concurrency...)
	}
	j := &Job{Image: t.Image, Entrypoint: t.Entrypoint, Env: map[string]string{}, Files: map[string][]byte{}, Result: t.Result, Format: t.Format}
	switch {
	case len(p.Shape) > 0:
		if !slices.Contains(t.Shapes, p.Type) {
			return nil, fmt.Errorf("%s 模型还不能按线上流量形状压测，请改用合成负载", p.Type)
		}
		args = append(args, t.Shape...)
		j.Files["shape.jsonl"] = shapeFile(p.Shape, max(1000, min(20000, p.Count*3/2)), p.Seed)
	case t.TypeArgs[p.Type] != nil:
		args = append(args, t.TypeArgs[p.Type]...)
	default:
		args = append(args, t.Synthetic...)
	}
	var err error
	if j.Args, err = expand(args, vars); err != nil {
		return nil, err
	}
	for k, v := range t.Env {
		j.Env[k] = v
	}
	if t.KeyFile {
		j.Files["key"] = []byte(p.Token)
	}
	if t.KeyEnv != "" {
		j.Env[t.KeyEnv] = p.Token
	}
	switch p.Type {
	case "tts":
		b, err := catalogdata.FS.ReadFile("benchmarks/texts/" + p.Language + ".lst")
		if err != nil {
			return nil, fmt.Errorf("没有语言 %q 的内置文本", p.Language)
		}
		j.Files["texts/"+p.Language+"/meta.lst"] = b
	case "asr":
		if err := j.clips(p.Count); err != nil {
			return nil, err
		}
	}
	return j, nil
}

// shapeFile 从线上的长度里有放回地抽样。到达间隔由并发数或请求率决定，这里的时间戳只表示顺序。
func shapeFile(from []Length, n, seed int) []byte {
	r := rand.New(rand.NewPCG(uint64(seed), 1)) //nolint:gosec // 只用于生成负载，要能复现
	var b strings.Builder
	for i := range n {
		x := from[r.IntN(len(from))]
		fmt.Fprintf(&b, "{\"timestamp\":%d,\"input_length\":%d,\"output_length\":%d}\n", i, max(1, x.In), max(1, x.Out))
	}
	return []byte(b.String())
}

func (j *Job) clips(count int) error {
	var in struct {
		Kind  string `json:"kind"`
		Clips []struct {
			File    string  `json:"file"`
			Seconds float64 `json:"seconds"`
			Tokens  int     `json:"tokens"`
		} `json:"clips"`
	}
	b, err := catalogdata.FS.ReadFile("benchmarks/clips/clips.yaml")
	if err != nil {
		return err
	}
	if _, err := yamlx.Decode(b, &in); err != nil {
		return err
	}
	var rows strings.Builder
	for i := range max(count, len(in.Clips)) {
		c := in.Clips[i%len(in.Clips)]
		fmt.Fprintf(&rows, "{\"prompt\":\"\",\"audio\":\"/bench/in/%s\",\"output_tokens\":%d}\n", c.File, c.Tokens)
	}
	for _, c := range in.Clips {
		if j.Files[c.File], err = catalogdata.FS.ReadFile("benchmarks/clips/" + c.File); err != nil {
			return err
		}
		j.Audio = append(j.Audio, c.Seconds)
	}
	j.Files["audio.jsonl"] = []byte(rows.String())
	return nil
}

// TokenizerFiles 是 tokenizer 需要的文件；压测只下载这些，不下载权重。
var TokenizerFiles = []string{"config.json", "generation_config.json", "tokenizer*", "special_tokens_map.json", "added_tokens.json", "vocab*", "merges.txt", "*.model", "*.tiktoken", "chat_template*"}

// ShapeOf 描述负载，也用作容量档案的键：长度按 2 的幂归类，稍有波动仍算同一种流量。
func ShapeOf(load *api.BenchmarkLoad, kind string, shape []Length) string {
	switch kind {
	case "asr":
		return "内置音频"
	case "tts":
		return "内置文本"
	}
	if len(shape) == 0 {
		if kind == "embedding" || kind == "rerank" {
			return fmt.Sprintf("合成 %d", load.InputTokens)
		}
		s := fmt.Sprintf("合成 %d → %d", load.InputTokens, load.OutputTokens)
		if load.SharedPrefixTokens > 0 {
			s += fmt.Sprintf("，相同前缀 %d", load.SharedPrefixTokens)
		}
		return s
	}
	in, out := make([]int, len(shape)), make([]int, len(shape))
	for i, x := range shape {
		in[i], out[i] = x.In, x.Out
	}
	slices.Sort(in)
	slices.Sort(out)
	return fmt.Sprintf("线上流量，中位数约 %d → %d", power(in[len(in)/2]), power(out[len(out)/2]))
}

func power(n int) int {
	p := 1
	for p*3/2 < n {
		p *= 2
	}
	return p
}

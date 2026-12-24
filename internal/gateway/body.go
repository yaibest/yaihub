// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"strings"
)

const (
	maxJSONBody   = 64 << 20
	maxUploadBody = 512 << 20
	maxFormValue  = 64 << 10
	spoolInMemory = 1 << 20
)

// payload 是读完并解析过的请求体。每次转发都能重新生成，供重试使用。
type payload struct {
	model  string
	stream bool
	// addedUsage 表示用量选项是网关加上的，响应里要去掉多出的用量块。
	addedUsage bool
	voice      string // 语音合成的音色名
	previous   string // Responses 接口的 previous_response_id
	estimate   int64  // 大致的输入 token 数，用于按负载选副本
	// open 按 names 改写后生成请求体。
	open  func(names) (body io.Reader, size int64)
	close func()
}

// names 是转发时要换掉的名字。voice 和 previous 为空表示不改。
type names struct{ model, voice, previous string }

// span 是 JSON 原文里的一段。
type span struct{ from, to int }

// member 是顶层对象的一个成员。
type member struct {
	key, value span
	name       string
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\n' || b[i] == '\t' || b[i] == '\r') {
		i++
	}
	return i
}

// skipValue 跳过一个值。b 必须是合法的 JSON。
func skipValue(b []byte, i int) int {
	depth := 0
	for i < len(b) {
		switch b[i] {
		case '"':
			for i++; b[i] != '"'; i++ {
				if b[i] == '\\' {
					i++
				}
			}
			i++
		case '{', '[':
			depth++
			i++
			continue
		case '}', ']':
			depth--
			i++
		case ',', ':', ' ', '\n', '\t', '\r':
			i++
			continue
		default:
			for i < len(b) && !strings.ContainsRune(",]} \n\t\r", rune(b[i])) {
				i++
			}
		}
		if depth == 0 {
			return i
		}
	}
	return i
}

// members 列出顶层对象的成员在原文里的位置。
func members(b []byte) ([]member, error) {
	if !json.Valid(b) {
		return nil, errors.New("请求体不是合法的 JSON")
	}
	i := skipSpace(b, 0)
	if b[i] != '{' {
		return nil, errors.New("请求体应为 JSON 对象")
	}
	var out []member
	for i++; ; {
		i = skipSpace(b, i)
		if b[i] == '}' {
			return out, nil
		}
		if b[i] == ',' {
			i++
			continue
		}
		var m member
		m.key.from = i
		i = skipValue(b, i)
		m.key.to = i
		if err := json.Unmarshal(b[m.key.from:m.key.to], &m.name); err != nil {
			return nil, err
		}
		i = skipSpace(b, skipSpace(b, i)+1) // 冒号
		m.value.from = i
		i = skipValue(b, i)
		m.value.to = i
		out = append(out, m)
	}
}

// parseJSON 找出模型名并准备改写。除了模型名和用量选项，其他内容一个字节都不动。
// 字段重复时引擎以最后一个为准，这里也一样，并且每一处都改写。
func parseJSON(b []byte, wantUsage bool) (*payload, error) {
	ms, err := members(b)
	if err != nil {
		return nil, err
	}
	p := &payload{close: func() {}}
	type edit struct {
		at   span
		text string
		kind string // 要替换的字段；为空时用 text
	}
	var edits []edit
	found, include := false, false
	var options []member
	for _, m := range ms {
		v := b[m.value.from:m.value.to]
		switch m.name {
		case "model":
			if json.Unmarshal(v, &p.model) != nil || v[0] != '"' {
				return nil, errors.New("model 应为字符串，填写服务名")
			}
			found = true
			edits = append(edits, edit{at: m.value, kind: m.name})
		case "stream":
			p.stream = string(v) == "true"
		case "voice", "previous_response_id":
			var s string
			if json.Unmarshal(v, &s) != nil || s == "" {
				continue
			}
			if m.name == "voice" {
				p.voice = s
			} else {
				p.previous = s
			}
			edits = append(edits, edit{at: m.value, kind: m.name})
		case "stream_options":
			var o struct {
				IncludeUsage bool `json:"include_usage"`
			}
			include = json.Unmarshal(v, &o) == nil && o.IncludeUsage
			options = append(options, m)
		}
	}
	if !found || p.model == "" {
		return nil, errors.New("缺少 model 字段，应填写服务名")
	}
	if wantUsage && p.stream && !include {
		p.addedUsage = true
		const on = `{"include_usage":true}`
		for _, m := range options {
			edits = append(edits, edit{at: m.value, text: on})
		}
		if len(options) == 0 {
			i := skipSpace(b, 0) + 1
			edits = append(edits, edit{at: span{i, i}, text: `"stream_options":` + on + `,`})
		}
	}
	for i := 1; i < len(edits); i++ { // 数量很少，插入排序即可
		for j := i; j > 0 && edits[j].at.from < edits[j-1].at.from; j-- {
			edits[j], edits[j-1] = edits[j-1], edits[j]
		}
	}
	p.estimate = estimateTokens(b)
	p.open = func(n names) (io.Reader, int64) {
		out := make([]byte, 0, len(b)+len(edits)*(len(n.model)+len(n.voice)+len(n.previous)+48))
		last := 0
		for _, e := range edits {
			out = append(out, b[last:e.at.from]...)
			text := e.text
			if e.kind != "" {
				to := map[string]string{"model": n.model, "voice": n.voice, "previous_response_id": n.previous}[e.kind]
				text = string(b[e.at.from:e.at.to])
				if to != "" {
					q, _ := json.Marshal(to)
					text = string(q)
				}
			}
			out = append(out, text...)
			last = e.at.to
		}
		out = append(out, b[last:]...)
		return bytes.NewReader(out), int64(len(out))
	}
	return p, nil
}

var base64Mark = []byte(";base64,")

const (
	bytesPerToken = 4
	mediaTokens   = 1000 // 一张图片或一段音频的大致 token 数
)

// estimateTokens 按长度粗略估算输入 token 数。内嵌的图片和音频不按长度算。
func estimateTokens(b []byte) int64 {
	size, media := len(b), 0
	for at := 0; ; {
		i := bytes.Index(b[at:], base64Mark)
		if i < 0 {
			break
		}
		at += i + len(base64Mark)
		n := bytes.IndexByte(b[at:], '"')
		if n < 0 {
			break
		}
		size -= n
		media++
		at += n
	}
	return int64(size/bytesPerToken + media*mediaTokens)
}

// spool 先写内存，超过上限后转到临时文件，这样大文件上传也能重试。
type spool struct {
	dir  string
	buf  bytes.Buffer
	file *os.File
	n    int64
}

func (s *spool) Write(p []byte) (int, error) {
	if s.file == nil && s.n+int64(len(p)) > spoolInMemory {
		f, err := os.CreateTemp(s.dir, "upload-*")
		if err != nil {
			return 0, err
		}
		_ = os.Remove(f.Name()) // 只留句柄，进程退出时自动清掉
		s.file = f
		if _, err := f.Write(s.buf.Bytes()); err != nil {
			return 0, err
		}
		s.buf = bytes.Buffer{}
	}
	s.n += int64(len(p))
	if s.file != nil {
		return s.file.Write(p)
	}
	return s.buf.Write(p)
}

func (s *spool) section(from, to int64) io.Reader {
	if s.file != nil {
		return io.NewSectionReader(s.file, from, to-from)
	}
	return bytes.NewReader(s.buf.Bytes()[from:to])
}

func (s *spool) close() {
	if s.file != nil {
		_ = s.file.Close()
	}
}

// parseForm 读取文件上传的表单，记下模型名的位置。分隔符和各部分的顺序保持不变。
func parseForm(r io.Reader, boundary, dir string) (_ *payload, err error) {
	s := &spool{dir: dir}
	defer func() {
		if err != nil {
			s.close()
		}
	}()
	in, out := multipart.NewReader(r, boundary), multipart.NewWriter(s)
	if err := out.SetBoundary(boundary); err != nil {
		return nil, fmt.Errorf("表单分隔符不合法：%w", err)
	}
	p := &payload{close: s.close}
	at := int64(-1)
	for {
		part, err := in.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("读取表单失败：%w", err)
		}
		w, err := out.CreatePart(part.Header)
		if err != nil {
			return nil, err
		}
		name := part.FormName()
		if part.FileName() != "" || (name != "model" && name != "stream") {
			if _, err := io.Copy(w, part); err != nil {
				return nil, fmt.Errorf("读取表单失败：%w", err)
			}
			continue
		}
		v, err := io.ReadAll(io.LimitReader(part, maxFormValue+1))
		if err != nil {
			return nil, fmt.Errorf("读取表单失败：%w", err)
		}
		if len(v) > maxFormValue {
			return nil, fmt.Errorf("表单字段 %s 过长", name)
		}
		if name == "model" {
			if at >= 0 {
				return nil, errors.New("表单里有多个 model 字段")
			}
			p.model, at = string(v), s.n
			continue
		}
		p.stream = strings.EqualFold(string(v), "true") || string(v) == "1"
		if _, err := w.Write(v); err != nil {
			return nil, err
		}
	}
	if err := out.Close(); err != nil {
		return nil, err
	}
	if p.model == "" {
		return nil, errors.New("表单缺少 model 字段，应填写服务名")
	}
	p.estimate = mediaTokens
	p.open = func(n names) (io.Reader, int64) {
		return io.MultiReader(s.section(0, at), strings.NewReader(n.model), s.section(at, s.n)), s.n + int64(len(n.model))
	}
	return p, nil
}

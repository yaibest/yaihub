// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
)

// tokens 是一个请求的 token 数。cached 是输入里命中缓存的，reasoning 是输出里用于推理的，引擎给了才有。
type tokens struct{ in, out, cached, reasoning int64 }

// usageJSON 兼容 OpenAI 和 Anthropic 两种写法。
type usageJSON struct {
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	Total      int64 `json:"total_tokens"`
	// Anthropic 的 input_tokens 不含缓存命中和写入的部分。
	CacheWrite int64 `json:"cache_creation_input_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	// 对话接口和 Responses 接口的字段名不同。
	PromptDetails     tokenDetails `json:"prompt_tokens_details"`
	InputDetails      tokenDetails `json:"input_tokens_details"`
	CompletionDetails tokenDetails `json:"completion_tokens_details"`
	OutputDetails     tokenDetails `json:"output_tokens_details"`
}

type tokenDetails struct {
	Cached    int64 `json:"cached_tokens"`
	Reasoning int64 `json:"reasoning_tokens"`
}

func (u *usageJSON) empty() bool { return *u == usageJSON{} }

func (t *tokens) add(u *usageJSON) {
	if u == nil {
		return
	}
	in, out := max(u.Prompt, u.Input+u.CacheWrite+u.CacheRead), max(u.Completion, u.Output)
	if in == 0 && u.Total > out {
		in = u.Total - out
	}
	// 流式响应可能多次给出累计值，取最大的。
	t.in, t.out = max(t.in, in), max(t.out, out)
	t.cached = min(t.in, max(t.cached, u.CacheRead, u.PromptDetails.Cached, u.InputDetails.Cached))
	t.reasoning = min(t.out, max(t.reasoning, u.CompletionDetails.Reasoning, u.OutputDetails.Reasoning))
}

var (
	usageKey  = []byte(`"usage"`)
	dataField = []byte("data:")
	doneEvent = []byte("data: [DONE]")
)

// maxEvent 是单个流式事件的上限，超过后不再缓冲，原样转发。
const maxEvent = 4 << 20

// sseFilter 从流式响应里读出用量；strip 为真时去掉网关自己要来的用量块，其余字节原样通过。
type sseFilter struct {
	strip   bool
	edit    func(event []byte) []byte // 不为空时逐个改写事件
	tokens  tokens
	pending []byte
	raw     bool  // 遇到过长的事件，放弃解析
	chunks  int64 // 返回了多少块；大多数引擎一块就是一个 token
}

// feed 处理一段数据，返回可以立即转发的部分。返回值在下一次调用前有效。
func (f *sseFilter) feed(p []byte) []byte {
	if f.raw {
		f.chunks += int64(len(p) / bytesPerToken)
		return p
	}
	hold := f.strip || f.edit != nil // 要等事件完整才能转发
	if len(f.pending) == 0 && !hold {
		// 常见情况：一次读到的就是完整的事件，不用复制。
		rest := f.scan(p, nil)
		f.pending = append(f.pending, rest...)
		return p
	}
	buf := append(f.pending, p...)
	var out []byte
	rest := f.scan(buf, &out)
	if len(rest) > maxEvent {
		f.raw, f.pending = true, nil
		if hold {
			return append(out, rest...)
		}
		return p
	}
	if !hold {
		f.pending = append(f.pending[:0], rest...)
		return p
	}
	// out 与 rest 都可能指向 buf，先复制出来。
	f.pending = append([]byte(nil), rest...)
	return out
}

// scan 逐个处理完整的事件，返回剩下的不完整部分；out 不为空时收集要转发的事件。
func (f *sseFilter) scan(b []byte, out *[]byte) []byte {
	start, keep := 0, 0
	for {
		n := eventEnd(b[start:])
		if n == 0 {
			break
		}
		ev := b[start : start+n]
		if bytes.Contains(ev, dataField) && !bytes.Contains(ev, doneEvent) {
			f.chunks++
		}
		if bytes.Contains(ev, usageKey) && f.event(ev) && f.strip && out != nil {
			*out = append(*out, b[keep:start]...)
			keep = start + n
		} else if f.edit != nil && out != nil {
			if to := f.edit(ev); !bytes.Equal(to, ev) {
				*out = append(append(*out, b[keep:start]...), to...)
				keep = start + n
			}
		}
		start += n
	}
	if out != nil {
		if len(*out) == 0 {
			*out = b[keep:start:start]
		} else {
			*out = append(*out, b[keep:start]...)
		}
	}
	return b[start:]
}

// eventEnd 返回第一个事件的长度，含结尾的空行；没有完整事件时返回 0。
func eventEnd(b []byte) int {
	for i := 0; ; {
		n := bytes.IndexByte(b[i:], '\n')
		if n < 0 {
			return 0
		}
		i += n + 1
		if i < len(b) && b[i] == '\n' {
			return i + 1
		}
		if i+1 < len(b) && b[i] == '\r' && b[i+1] == '\n' {
			return i + 2
		}
	}
}

// event 读出用量，并判断这是不是只含用量的块。
func (f *sseFilter) event(ev []byte) bool {
	only := false
	for line := range bytes.Lines(ev) {
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		var m struct {
			Choices  *[]json.RawMessage `json:"choices"`
			Usage    *usageJSON         `json:"usage"`
			Response *struct {
				Usage *usageJSON `json:"usage"`
			} `json:"response"`
			Message *struct {
				Usage *usageJSON `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		f.tokens.add(m.Usage)
		if m.Response != nil {
			f.tokens.add(m.Response.Usage)
		}
		if m.Message != nil {
			f.tokens.add(m.Message.Usage)
		}
		only = m.Usage != nil && m.Choices != nil && len(*m.Choices) == 0
	}
	return only
}

// rest 返回还没转发的尾巴。
func (f *sseFilter) rest() []byte {
	if (f.strip || f.edit != nil) && !f.raw {
		return f.pending
	}
	return nil
}

const edgeSize = 64 << 10

// edges 保留响应的开头和结尾，用来从很大的非流式响应里找用量，而不必缓存整个响应。
type edges struct {
	head, tail []byte
	size       int64
}

func (e *edges) write(p []byte) {
	e.size += int64(len(p))
	if n := edgeSize - len(e.head); n > 0 {
		n = min(n, len(p))
		e.head = append(e.head, p[:n]...)
		p = p[n:]
	}
	e.tail = append(e.tail, p...)
	if len(e.tail) > 4*edgeSize {
		e.tail = append(e.tail[:0], e.tail[len(e.tail)-edgeSize:]...)
	}
}

// tokens 找最后一个有数字的 "usage" 对象；工具定义里也可能有同名的字段。字符串内容里的引号带反斜杠，不会误认。
func (e *edges) tokens() (t tokens) {
	for _, b := range [][]byte{append(e.head[:len(e.head):len(e.head)], e.tail...), e.head} {
		for {
			i := bytes.LastIndex(b, usageKey)
			if i < 0 {
				break
			}
			rest := bytes.TrimLeft(b[i+len(usageKey):], " \t\r\n:")
			b = b[:i]
			var u usageJSON
			if len(rest) > 0 && rest[0] == '{' && json.NewDecoder(bytes.NewReader(rest)).Decode(&u) == nil && !u.empty() {
				t.add(&u)
				return t
			}
		}
	}
	return t
}

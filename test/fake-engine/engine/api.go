// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	pathVoices     = "/v1/audio/voices"
	maxVoiceSample = 10 << 20
)

// voice 是上传到引擎的音色。
type voice struct {
	Size    int
	Consent string
	Text    string
}

// tool 兼容三种接口的工具定义：名字在最外层，或在 function 里。
type tool struct {
	Name     string `json:"name"`
	Function struct {
		Name string `json:"name"`
	} `json:"function"`
}

func (q *request) size() int {
	return max(1, (len(q.Messages)+len(q.Prompt)+len(q.Input)+len(q.Query)+len(q.System))/4)
}

func (e *Engine) serves(model string) bool {
	return model == e.cfg.Served || slices.Contains(e.cfg.Adapters, model)
}

// process 模拟提示词处理：一次只处理一个，耗时与长度成正比。
func (e *Engine) process(ctx context.Context, tokens int) bool {
	if e.cfg.PrefillPerToken <= 0 {
		return true
	}
	e.running.Add(-1)
	e.waiting.Add(1)
	back := func() { e.waiting.Add(-1); e.running.Add(1) }
	select {
	case e.prefill <- struct{}{}:
	case <-ctx.Done():
		back()
		return false
	}
	back()
	defer func() { <-e.prefill }()
	return e.pause(ctx, time.Duration(tokens)*e.cfg.PrefillPerToken)
}

// answer 是不按固定文字回答的情况：调用工具，或复述工具的结果。
type answer struct {
	tool, args string
	text       string
}

// toolMark 写在用户消息里，让假引擎调用指定的工具：[[tool:名字 {"参数":1}]]。
var toolMark = regexp.MustCompile(`(?s)\[\[tool:([\w.-]+)\s+(\{.*?\})\s*\]\]`)

// answer 看最后一条内容：是工具结果就复述它，是带标记的文字就调用工具。
func (q *request) answer(raw json.RawMessage) *answer {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		items = []json.RawMessage{raw}
	}
	var last *answer
	for _, x := range items {
		q.scan(x, &last)
	}
	return last
}

func (q *request) scan(raw json.RawMessage, last **answer) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		q.words(s, last)
		return
	}
	var m struct {
		Role, Type, Text string
		Content, Output  json.RawMessage
	}
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	switch {
	case m.Role == "tool" || m.Type == "tool_result":
		*last = &answer{text: "工具结果：" + flat(m.Content)}
	case m.Type == "function_call_output":
		*last = &answer{text: "工具结果：" + flat(m.Output)}
	case m.Role == "assistant":
		*last = nil
	case m.Text != "":
		q.words(m.Text, last)
	default:
		var parts []json.RawMessage
		if json.Unmarshal(m.Content, &parts) != nil {
			parts = []json.RawMessage{m.Content}
		}
		for _, p := range parts {
			if len(p) > 0 {
				q.scan(p, last)
			}
		}
	}
}

func (q *request) words(s string, last **answer) {
	m := toolMark.FindStringSubmatch(s)
	if m == nil || !json.Valid([]byte(m[2])) {
		return
	}
	for _, t := range q.Tools {
		if t.Name == m[1] || t.Function.Name == m[1] {
			*last = &answer{tool: m[1], args: m[2]}
		}
	}
}

// flat 取出字符串，或内容数组里的文字。
func flat(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct{ Text string }
	_ = json.Unmarshal(raw, &parts)
	for _, p := range parts {
		s += p.Text
	}
	return s
}

// stream 准备发送流式事件。named 表示带 event 行。
func stream(w http.ResponseWriter) func(event string, v any) bool {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	rc := http.NewResponseController(w)
	return func(event string, v any) bool {
		b, _ := json.Marshal(v)
		s := "data: " + string(b) + "\n\n"
		if event != "" {
			s = "event: " + event + "\n" + s
		}
		_, err := io.WriteString(w, s)
		return err == nil && rc.Flush() == nil
	}
}

func (e *Engine) completeTool(w http.ResponseWriter, q *request, a *answer, id string, now int64, usage string) {
	msg, reason := object{"role": "assistant", "content": a.text}, "stop"
	if a.tool != "" {
		msg, reason = object{"role": "assistant", "content": nil, "tool_calls": []object{{"index": 0, "id": "call_" + id, "type": "function", "function": object{"name": a.tool, "arguments": a.args}}}}, "tool_calls"
	}
	e.generated.Add(1)
	if !q.Stream {
		reply(w, http.StatusOK, object{"id": id, "object": "chat.completion", "created": now, "model": q.Model, "choices": []object{{"index": 0, "message": msg, "finish_reason": reason}}, "usage": json.RawMessage(usage)})
		return
	}
	send := stream(w)
	chunk := func(choices []object, extra object) bool {
		v := object{"id": id, "object": "chat.completion.chunk", "created": now, "model": q.Model, "choices": choices}
		for k, x := range extra {
			v[k] = x
		}
		return send("", v)
	}
	_ = chunk([]object{{"index": 0, "delta": msg, "finish_reason": nil}}, nil)
	_ = chunk([]object{{"index": 0, "delta": object{}, "finish_reason": reason}}, nil)
	if q.StreamOptions != nil && q.StreamOptions.IncludeUsage {
		_ = chunk([]object{}, object{"usage": json.RawMessage(usage)})
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

// respond 是 Responses 接口。
func (e *Engine) respond(w http.ResponseWriter, ctx context.Context, q *request, id string, now int64, in int) { //nolint:revive // 与其他处理函数一致，w 在前
	id = "resp_" + id
	var items []json.RawMessage
	if json.Unmarshal(q.Input, &items) != nil {
		items = []json.RawMessage{q.Input}
	}
	turns := 0
	if q.Previous != "" {
		e.mu.Lock()
		old, ok := e.history[q.Previous]
		e.mu.Unlock()
		if !ok {
			fail(w, http.StatusNotFound, "invalid_request_error", "response_id", fmt.Sprintf("Response with id '%s' not found.", q.Previous))
			return
		}
		turns, items = len(old), append(slices.Clone(old), items...)
	}
	all, _ := json.Marshal(items)
	a, n := q.answer(all), 1
	if a == nil {
		n = e.count(q)
		a = &answer{text: text(n)}
		if turns > 0 {
			a.text = fmt.Sprintf("（接着前面 %d 条）", turns) + a.text
		}
	}
	usage := object{"input_tokens": in, "output_tokens": n, "total_tokens": in + n, "input_tokens_details": object{"cached_tokens": 0}, "output_tokens_details": object{"reasoning_tokens": 0}}
	body := func(status string, output []object, u any) object {
		var prev any
		if q.Previous != "" {
			prev = q.Previous
		}
		return object{"id": id, "object": "response", "created_at": now, "model": q.Model, "status": status, "output": output, "usage": u, "previous_response_id": prev,
			"error": nil, "incomplete_details": nil, "instructions": nil, "metadata": object{}, "parallel_tool_calls": true, "temperature": 1, "top_p": 1, "tool_choice": "auto", "tools": []object{}}
	}
	part := object{"type": "output_text", "text": a.text, "annotations": []object{}, "logprobs": []object{}}
	item := object{"id": "msg_" + id, "type": "message", "role": "assistant", "status": "completed", "content": []object{part}}
	if a.tool != "" {
		item = object{"id": "fc_" + id, "type": "function_call", "call_id": "call_" + id, "name": a.tool, "arguments": a.args, "status": "completed"}
	}
	save := func() {
		if e.cfg.ResponseStore && (q.Store == nil || *q.Store) {
			b, _ := json.Marshal(item)
			e.mu.Lock()
			e.history[id] = append(items, b)
			e.mu.Unlock()
		}
	}
	if !q.Stream {
		if e.generate(ctx, n, nil) {
			save()
			reply(w, http.StatusOK, body("completed", []object{item}, usage))
		}
		return
	}
	raw, seq := stream(w), 0
	send := func(kind string, v object) bool {
		v["type"], v["sequence_number"] = kind, seq
		seq++
		return raw(kind, v)
	}
	send("response.created", object{"response": body("in_progress", []object{}, nil)})
	send("response.in_progress", object{"response": body("in_progress", []object{}, nil)})
	if a.tool != "" {
		send("response.output_item.added", object{"output_index": 0, "item": object{"id": item["id"], "type": "function_call", "call_id": item["call_id"], "name": a.tool, "arguments": "", "status": "in_progress"}})
		send("response.function_call_arguments.delta", object{"output_index": 0, "item_id": item["id"], "delta": a.args})
		send("response.function_call_arguments.done", object{"output_index": 0, "item_id": item["id"], "arguments": a.args, "name": a.tool})
	} else {
		at := object{"output_index": 0, "content_index": 0, "item_id": item["id"]}
		with := func(k string, x any) object {
			return object{"output_index": 0, "content_index": 0, "item_id": at["item_id"], k: x}
		}
		send("response.output_item.added", object{"output_index": 0, "item": object{"id": item["id"], "type": "message", "role": "assistant", "status": "in_progress", "content": []object{}}})
		send("response.content_part.added", with("part", object{"type": "output_text", "text": "", "annotations": []object{}, "logprobs": []object{}}))
		words := pieces(a.text, n)
		if !e.generate(ctx, n, func(i int) bool {
			d := with("delta", words[i])
			d["logprobs"] = []object{}
			return send("response.output_text.delta", d)
		}) {
			return
		}
		d := with("text", a.text)
		d["logprobs"] = []object{}
		send("response.output_text.done", d)
		send("response.content_part.done", with("part", part))
	}
	send("response.output_item.done", object{"output_index": 0, "item": item})
	save()
	send("response.completed", object{"response": body("completed", []object{item}, usage)})
}

// message 是 Anthropic 的 Messages 接口。
func (e *Engine) message(w http.ResponseWriter, ctx context.Context, q *request, id string, in int) { //nolint:revive // 同上
	a, n := q.answer(q.Messages), 1
	if a == nil {
		n = e.count(q)
		a = &answer{text: text(n)}
	}
	block, reason := object{"type": "text", "text": a.text}, "end_turn"
	if a.tool != "" {
		block, reason = object{"type": "tool_use", "id": "toolu_" + id, "name": a.tool, "input": json.RawMessage(a.args)}, "tool_use"
	}
	msg := object{"id": "msg_" + id, "type": "message", "role": "assistant", "model": q.Model, "content": []object{block}, "stop_reason": reason, "stop_sequence": nil, "usage": object{"input_tokens": in, "output_tokens": n}}
	if !q.Stream {
		if e.generate(ctx, n, nil) {
			reply(w, http.StatusOK, msg)
		}
		return
	}
	raw := stream(w)
	send := func(kind string, v object) bool { v["type"] = kind; return raw(kind, v) }
	msg["content"], msg["stop_reason"], msg["usage"] = []object{}, nil, object{"input_tokens": in, "output_tokens": 0}
	send("message_start", object{"message": msg})
	if a.tool != "" {
		send("content_block_start", object{"index": 0, "content_block": object{"type": "tool_use", "id": block["id"], "name": a.tool, "input": object{}}})
		send("content_block_delta", object{"index": 0, "delta": object{"type": "input_json_delta", "partial_json": a.args}})
	} else {
		send("content_block_start", object{"index": 0, "content_block": object{"type": "text", "text": ""}})
		words := pieces(a.text, n)
		if !e.generate(ctx, n, func(i int) bool {
			return send("content_block_delta", object{"index": 0, "delta": object{"type": "text_delta", "text": words[i]}})
		}) {
			return
		}
	}
	send("content_block_stop", object{"index": 0})
	send("message_delta", object{"delta": object{"stop_reason": reason, "stop_sequence": nil}, "usage": object{"output_tokens": n}})
	send("message_stop", object{})
}

// pieces 把文字分成 n 段。
func pieces(s string, n int) []string {
	out, r := make([]string, n), []rune(s)
	for i := range n {
		out[i] = string(r[i*len(r)/n : (i+1)*len(r)/n])
	}
	return out
}

func (e *Engine) hasVoice(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.voices[strings.ToLower(name)]
	return ok || name == "" || name == "default"
}

// Voices 列出已上传的音色，供测试检查。
func (e *Engine) Voices() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for k := range e.voices {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// manageVoices 与 vLLM-Omni 的音色接口一致，见 docs/spikes/s08-voices.md。
func (e *Engine) manageVoices(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, pathVoices), "/"))
	switch {
	case r.Method == http.MethodGet && name == "":
		list, all := []object{}, []string{"default"}
		for _, v := range e.Voices() {
			list, all = append(list, object{"id": v, "name": v}), append(all, v)
		}
		reply(w, http.StatusOK, object{"voices": all, "uploaded_voices": list})
	case r.Method == http.MethodDelete && name != "":
		e.mu.Lock()
		_, ok := e.voices[name]
		delete(e.voices, name)
		e.mu.Unlock()
		if !ok {
			fail(w, http.StatusNotFound, "NotFoundError", "", fmt.Sprintf("Voice '%s' not found", name))
			return
		}
		reply(w, http.StatusOK, object{"success": true, "message": fmt.Sprintf("Voice '%s' deleted successfully", name)})
	case r.Method == http.MethodPost && name == "":
		if err := r.ParseMultipartForm(maxVoiceSample); err != nil {
			fail(w, http.StatusBadRequest, "BadRequestError", "", err.Error())
			return
		}
		name, consent := strings.ToLower(r.FormValue("name")), r.FormValue("consent")
		f, h, err := r.FormFile("audio_sample")
		if err != nil || name == "" || consent == "" {
			reply(w, http.StatusUnprocessableEntity, object{"detail": "audio_sample, consent and name are required"})
			return
		}
		_ = f.Close()
		if h.Size > maxVoiceSample || name == "default" {
			fail(w, http.StatusBadRequest, "BadRequestError", "", "invalid voice")
			return
		}
		e.mu.Lock()
		e.voices[name] = voice{Size: int(h.Size), Consent: consent, Text: r.FormValue("ref_text")}
		e.mu.Unlock()
		reply(w, http.StatusOK, object{"success": true, "voice": object{"id": name, "name": name, "consent": consent}})
	default:
		reply(w, http.StatusMethodNotAllowed, object{"detail": "Method Not Allowed"})
	}
}

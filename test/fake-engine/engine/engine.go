// SPDX-License-Identifier: Apache-2.0

// Package engine 是假引擎：行为、指标名和日志标志与 vLLM 一致，不需要显卡。
// 对照依据见 docs/spikes/s04-engines.md。
package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Config 是假引擎的行为。
type Config struct {
	Served string // --served-model-name
	APIKey string // --api-key

	TTFT          time.Duration // 首个 token 的延迟
	TokenInterval time.Duration // 两个 token 的间隔
	Tokens        int           // 默认生成多少个 token，默认 16；请求里的 max_tokens 更小时以请求为准
	MaxRunning    int           // 同时运行的请求数，超出的排队；0 表示不限
	KVUsage       float64       // 上报的 KV 缓存使用率
	Preemptions   float64       // 上报的抢占次数
	HangAfter     int           // 处理这么多请求后卡死；0 表示不会
	// PrefillPerToken 是每个输入 token 的处理时间。提示词逐个处理，长提示词会挡住后面的请求。
	PrefillPerToken time.Duration
	Adapters        []string // 已加载的 LoRA 适配器名
	ResponseStore   bool     // 保存 Responses 的历史，供 previous_response_id 使用；vLLM 默认关闭
	CacheReport     bool     // 在用量里写上命中前缀缓存的 token 数，和 vLLM 的 --enable-prompt-tokens-details 相同
	Reasoning       bool     // 用量里写上推理用掉的 token 数，当作输出的一半；vLLM 设了 --reasoning-parser 就有
	Stamp           bool     // 流式的每个 token 写成发出时刻的 Unix 纳秒，用于测量转发延迟

	// OnRequest 供测试检查引擎实际收到的内容。
	OnRequest func(r *http.Request, body []byte)
}

// Engine 实现 http.Handler。
type Engine struct {
	cfg         Config
	hang, busy  atomic.Bool
	served      atomic.Int64
	running     atomic.Int64
	waiting     atomic.Int64
	generated   atomic.Int64
	prompt      atomic.Int64
	seq         atomic.Int64
	slots       chan struct{}
	mu          sync.Mutex
	ttftBuckets []int64
	ttftSum     float64
	ttftCount   int64
	prefill     chan struct{}
	voices      map[string]voice
	history     map[string][]json.RawMessage
	seen        map[uint64]bool // 算过的提示词前缀
}

var bounds = []float64{0.001, 0.005, 0.01, 0.02, 0.04, 0.06, 0.08, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10, 20, 40, 80, 160, 640, 2560}

// New 新建假引擎。
func New(c Config) *Engine {
	if c.Tokens <= 0 {
		c.Tokens = 16
	}
	e := &Engine{cfg: c, ttftBuckets: make([]int64, len(bounds)), prefill: make(chan struct{}, 1), voices: map[string]voice{}, history: map[string][]json.RawMessage{}, seen: map[uint64]bool{}}
	if c.MaxRunning > 0 {
		e.slots = make(chan struct{}, c.MaxRunning)
	}
	return e
}

// SetHang 打开或关闭“卡死”：接受请求但不再产出 token，/health 仍然正常。
func (e *Engine) SetHang(on bool) { e.hang.Store(on) }

// Hanging 返回是否处于卡死状态。
func (e *Engine) Hanging() bool { return e.hang.Load() }

// SetBusy 打开后，推理接口一律返回 503。
func (e *Engine) SetBusy(on bool) { e.busy.Store(on) }

// Busy 返回是否处于 503 状态。
func (e *Engine) Busy() bool { return e.busy.Load() }

// Running 返回运行中的请求数。
func (e *Engine) Running() int { return int(e.running.Load()) }

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b, _ := json.Marshal(v)
	_, _ = w.Write(b)
}

func fail(w http.ResponseWriter, status int, typ, param, msg string) {
	var p any
	if param != "" {
		p = param
	}
	reply(w, status, map[string]any{"error": map[string]any{"message": msg, "type": typ, "param": p, "code": status}})
}

type object = map[string]any

// request 是各接口用到的字段的合集。
type request struct {
	Model         string          `json:"model"`
	Stream        bool            `json:"stream"`
	StreamOptions *streamOptions  `json:"stream_options"`
	MaxTokens     *int            `json:"max_tokens"`
	MaxCompletion *int            `json:"max_completion_tokens"`
	MaxOutput     *int            `json:"max_output_tokens"`
	Messages      json.RawMessage `json:"messages"`
	Prompt        json.RawMessage `json:"prompt"`
	Input         json.RawMessage `json:"input"`
	Query         string          `json:"query"`
	Documents     []any           `json:"documents"`
	System        json.RawMessage `json:"system"`
	Tools         []tool          `json:"tools"`
	Voice         string          `json:"voice"`
	Previous      string          `json:"previous_response_id"`
	Store         *bool           `json:"store"`
	N             int             `json:"n"`
	Size          string          `json:"size"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// ServeHTTP 分发请求。只有 /v1 开头的路径检查密钥，与 vLLM 相同。
func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/health", "/ping":
		w.WriteHeader(http.StatusOK)
		return
	case "/metrics":
		e.metrics(w)
		return
	case "/version":
		reply(w, http.StatusOK, object{"version": "0.35.0+fake"})
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/v1/") {
		// 管理接口，例如 /reset_prefix_cache：能访问到就说明网关或防火墙漏了。
		reply(w, http.StatusOK, object{"path": r.URL.Path})
		return
	}
	if e.cfg.APIKey != "" && r.Header.Get("Authorization") != "Bearer "+e.cfg.APIKey {
		reply(w, http.StatusUnauthorized, object{"error": "Unauthorized"})
		return
	}
	if r.URL.Path == "/v1/models" {
		var data []object
		for _, m := range append([]string{e.cfg.Served}, e.cfg.Adapters...) {
			data = append(data, object{"id": m, "object": "model", "created": time.Now().Unix(), "owned_by": "vllm"})
		}
		reply(w, http.StatusOK, object{"object": "list", "data": data})
		return
	}
	if e.busy.Load() {
		fail(w, http.StatusServiceUnavailable, "ServiceUnavailableError", "", "The engine is overloaded")
		return
	}
	if r.URL.Path == "/v1/realtime" {
		e.realtime(w, r)
		return
	}
	if r.URL.Path == pathVoices || strings.HasPrefix(r.URL.Path, pathVoices+"/") {
		e.manageVoices(w, r)
		return
	}
	if r.Method != http.MethodPost {
		reply(w, http.StatusMethodNotAllowed, object{"detail": "Method Not Allowed"})
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	if e.cfg.OnRequest != nil {
		e.cfg.OnRequest(r, body)
	}
	var q request
	if r.URL.Path == pathEdits {
		if q, err = readEdit(r, body); err != nil {
			fail(w, http.StatusUnprocessableEntity, "Unprocessable Entity", "", err.Error())
			return
		}
	} else if r.URL.Path == "/v1/audio/transcriptions" {
		r.Body = io.NopCloser(bytes.NewReader(body))
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			fail(w, http.StatusBadRequest, "BadRequestError", "", err.Error())
			return
		}
		if _, _, err := r.FormFile("file"); err != nil {
			fail(w, http.StatusBadRequest, "BadRequestError", "file", "Field required")
			return
		}
		q.Model, q.Stream = r.FormValue("model"), strings.EqualFold(r.FormValue("stream"), "true")
	} else if err := json.Unmarshal(body, &q); err != nil {
		fail(w, http.StatusBadRequest, "BadRequestError", "", err.Error())
		return
	}
	if !e.serves(q.Model) {
		fail(w, http.StatusNotFound, "NotFoundError", "model", fmt.Sprintf("The model `%s` does not exist.", q.Model))
		return
	}
	if q.StreamOptions != nil && !q.Stream {
		fail(w, http.StatusBadRequest, "BadRequestError", "stream_options", "Stream options can only be defined when `stream=True`.")
		return
	}
	if r.URL.Path == "/v1/messages/count_tokens" {
		reply(w, http.StatusOK, object{"input_tokens": q.size()})
		return
	}
	if r.URL.Path == "/v1/audio/speech" && !e.hasVoice(q.Voice) {
		fail(w, http.StatusBadRequest, "BadRequestError", "voice", fmt.Sprintf("Invalid voice '%s'.", q.Voice))
		return
	}
	done, ok := e.enter(r.Context())
	if !ok {
		return
	}
	defer done()
	e.infer(w, r, &q)
}

// enter 排队并占用一个运行名额。
func (e *Engine) enter(ctx context.Context) (func(), bool) {
	if n := e.served.Add(1); e.cfg.HangAfter > 0 && n > int64(e.cfg.HangAfter) {
		e.hang.Store(true)
	}
	if e.slots != nil {
		e.waiting.Add(1)
		select {
		case e.slots <- struct{}{}:
			e.waiting.Add(-1)
		case <-ctx.Done():
			e.waiting.Add(-1)
			return nil, false
		}
	}
	e.running.Add(1)
	return func() {
		e.running.Add(-1)
		if e.slots != nil {
			<-e.slots
		}
	}, true
}

// pause 等待一段时间；卡死时一直等到调用方断开。
func (e *Engine) pause(ctx context.Context, d time.Duration) bool {
	for e.hang.Load() {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (e *Engine) first(d time.Duration) {
	s := d.Seconds()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ttftSum += s
	e.ttftCount++
	for i, b := range bounds {
		if s <= b {
			e.ttftBuckets[i]++
		}
	}
}

func (e *Engine) count(q *request) int {
	n := e.cfg.Tokens
	for _, m := range []*int{q.MaxTokens, q.MaxCompletion, q.MaxOutput} {
		if m != nil && *m > 0 {
			n = min(n, *m)
		}
	}
	return n
}

// prefixBlock 是前缀缓存的一块有多少字节，前面全部相同才算命中，和引擎一样。
const prefixBlock = 64

// details 是用量里的明细，没有打开时为空。
func (e *Engine) details(q *request, in, out int) string {
	var s string
	if text := slices.Concat(q.Messages, q.Prompt); e.cfg.CacheReport && len(text) > 0 {
		h, hit, all := fnv.New64a(), 0, true
		e.mu.Lock()
		if len(e.seen) > 1<<20 { // 缓存满了
			clear(e.seen)
		}
		for b := range slices.Chunk(text, prefixBlock) {
			_, _ = h.Write(b)
			if all = all && len(b) == prefixBlock && e.seen[h.Sum64()]; all {
				hit += len(b)
			}
			e.seen[h.Sum64()] = true
		}
		e.mu.Unlock()
		s = fmt.Sprintf(`,"prompt_tokens_details":{"cached_tokens":%d}`, in*hit/len(text))
	}
	if e.cfg.Reasoning {
		s += fmt.Sprintf(`,"completion_tokens_details":{"reasoning_tokens":%d}`, out/2)
	}
	return s
}

func (e *Engine) token(i int) string {
	if e.cfg.Stamp {
		return fmt.Sprintf(" @%d", time.Now().UnixNano())
	}
	return word(i)
}

func word(i int) string { return fmt.Sprintf(" 词%d", i) }

func (e *Engine) infer(w http.ResponseWriter, r *http.Request, q *request) {
	start, ctx := time.Now(), r.Context()
	in := q.size()
	e.prompt.Add(int64(in))
	if !e.process(ctx, in) || !e.pause(ctx, e.cfg.TTFT) {
		return
	}
	e.first(time.Since(start))
	id, now := fmt.Sprintf("%016x", e.seq.Add(1)), start.Unix()
	switch r.URL.Path {
	case "/v1/chat/completions", "/v1/completions":
		e.complete(w, ctx, q, id, now, in, r.URL.Path == "/v1/chat/completions")
	case "/v1/embeddings":
		var many []json.RawMessage
		if json.Unmarshal(q.Input, &many) != nil {
			many = []json.RawMessage{q.Input}
		}
		var data []object
		for i := range many {
			data = append(data, object{"index": i, "object": "embedding", "embedding": []float64{0.1, 0.2, 0.3, 0.4}})
		}
		reply(w, http.StatusOK, object{"id": "embd-" + id, "object": "list", "created": now, "model": q.Model, "data": data, "usage": object{"prompt_tokens": in, "total_tokens": in, "completion_tokens": 0}})
	case "/v1/rerank":
		var results []object
		for i, d := range q.Documents {
			results = append(results, object{"index": i, "document": object{"text": d}, "relevance_score": 1 / float64(i+1)})
		}
		reply(w, http.StatusOK, object{"id": "score-" + id, "model": q.Model, "usage": object{"prompt_tokens": in, "total_tokens": in}, "results": results})
	case "/v1/audio/transcriptions":
		if q.Stream {
			e.transcribe(w, ctx, id, now)
			return
		}
		reply(w, http.StatusOK, object{"text": "这是假引擎的识别结果。", "usage": object{"type": "duration", "seconds": 1}})
	case "/v1/audio/speech":
		e.speech(w, ctx)
	case pathGenerations, pathEdits:
		drawImages(w, q, now)
	case "/v1/responses":
		e.respond(w, ctx, q, id, now, in)
	case "/v1/messages":
		e.message(w, ctx, q, id, in)
	default:
		reply(w, http.StatusNotFound, object{"detail": "Not Found"})
	}
}

// transcribe 流式返回识别结果，格式与 vLLM v0.35.0 相同。
func (e *Engine) transcribe(w http.ResponseWriter, ctx context.Context, id string, now int64) { //nolint:revive // 与其他处理函数一致，w 在前
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	rc := http.NewResponseController(w)
	head := fmt.Sprintf(`data: {"id":"trsc-%s","object":"transcription.chunk","created":%d,`, id, now)
	n := e.cfg.Tokens
	if !e.generate(ctx, n, func(i int) bool {
		_, err := io.WriteString(w, head+`"choices":[{"delta":{"content":"`+word(i)+`"},"finish_reason":null,"stop_reason":null}]}`+"\n\n")
		return err == nil && rc.Flush() == nil
	}) {
		return
	}
	_, _ = fmt.Fprintf(w, "%s\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d,\"total_tokens\":%d}}\n\ndata: [DONE]\n\n", head, 1, n, n+1)
}

func text(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(word(i))
	}
	return b.String()
}

// generate 逐个产出 token。
func (e *Engine) generate(ctx context.Context, n int, emit func(i int) bool) bool {
	for i := range n {
		if i > 0 && !e.pause(ctx, e.cfg.TokenInterval) {
			return false
		}
		if e.hang.Load() && !e.pause(ctx, 0) {
			return false
		}
		e.generated.Add(1)
		if emit != nil && !emit(i) {
			return false
		}
	}
	return true
}

func (e *Engine) complete(w http.ResponseWriter, ctx context.Context, q *request, id string, now int64, in int, chat bool) { //nolint:revive // 与其他处理函数一致，w 在前
	n := e.count(q)
	usage := fmt.Sprintf(`{"prompt_tokens":%d,"total_tokens":%d,"completion_tokens":%d%s}`, in, in+n, n, e.details(q, in, n))
	model, _ := json.Marshal(q.Model)
	prefix, kind := "chatcmpl-", "chat.completion"
	if !chat {
		prefix, kind = "cmpl-", "text_completion"
	}
	if a := q.answer(q.Messages); chat && a != nil {
		e.completeTool(w, q, a, prefix+id, now, usage)
		return
	}
	if !q.Stream {
		if !e.generate(ctx, n, nil) {
			return
		}
		choice := object{"index": 0, "finish_reason": "length", "logprobs": nil}
		if chat {
			choice["message"] = object{"role": "assistant", "content": text(n)}
		} else {
			choice["text"] = text(n)
		}
		reply(w, http.StatusOK, object{"id": prefix + id, "object": kind, "created": now, "model": q.Model, "choices": []object{choice}, "usage": json.RawMessage(usage), "kv_transfer_params": nil})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	rc := http.NewResponseController(w)
	if chat {
		kind = "chat.completion.chunk"
	}
	send := func(s string) bool {
		if _, err := io.WriteString(w, s); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	head := fmt.Sprintf(`data: {"id":"%s%s","object":"%s","created":%d,"model":%s,`, prefix, id, kind, now, model)
	if chat && !send(head+`"choices":[{"index":0,"delta":{"role":"assistant","content":""},"logprobs":null,"finish_reason":null}],"prompt_token_ids":null,"prompt_text":null}`+"\n\n") {
		return
	}
	if !e.generate(ctx, n, func(i int) bool {
		if chat {
			return send(head + `"choices":[{"index":0,"delta":{"content":"` + e.token(i) + `"},"logprobs":null,"finish_reason":null,"token_ids":null}],"kv_transfer_params":null}` + "\n\n")
		}
		return send(head + `"choices":[{"index":0,"text":"` + e.token(i) + `","logprobs":null,"finish_reason":null,"stop_reason":null}],"kv_transfer_params":null}` + "\n\n")
	}) {
		return
	}
	end := `"choices":[{"index":0,"delta":{"content":""},"logprobs":null,"finish_reason":"length","stop_reason":null,"token_ids":null}],"kv_transfer_params":null}`
	if !chat {
		end = `"choices":[{"index":0,"text":"","logprobs":null,"finish_reason":"length","stop_reason":null}],"kv_transfer_params":null}`
	}
	if !send(head + end + "\n\n") {
		return
	}
	if q.StreamOptions != nil && q.StreamOptions.IncludeUsage && !send(head+`"choices":[],"usage":`+usage+`,"system_fingerprint":"vllm-0.35.0-fake"}`+"\n\n") {
		return
	}
	send("data: [DONE]\n\n")
}

// speech 返回 1 秒 440 Hz 的 WAV，分块发送。
func (e *Engine) speech(w http.ResponseWriter, ctx context.Context) { //nolint:revive // 同上
	const rate = 16000
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+rate*2))
	b.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16)} {
		_ = binary.Write(&b, binary.LittleEndian, v)
	}
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate*2))
	for i := range rate {
		_ = binary.Write(&b, binary.LittleEndian, int16(8000*math.Sin(2*math.Pi*440*float64(i)/rate)))
	}
	w.Header().Set("Content-Type", "audio/wav")
	rc := http.NewResponseController(w)
	for b.Len() > 0 {
		if _, err := w.Write(b.Next(8000)); err != nil || rc.Flush() != nil || !e.pause(ctx, e.cfg.TokenInterval) {
			return
		}
		e.generated.Add(1)
	}
}

// realtime 与 vLLM 的实时语音识别协议一致：先用 session.update 指定模型，再发音频。
func (e *Engine) realtime(w http.ResponseWriter, r *http.Request) {
	if e.cfg.OnRequest != nil {
		e.cfg.OnRequest(r, nil)
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"realtime"}})
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(32 << 20)
	ctx := context.WithoutCancel(r.Context())
	done, _ := e.enter(ctx)
	defer done()
	send := func(v object) bool {
		b, _ := json.Marshal(v)
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return c.Write(wctx, websocket.MessageText, b) == nil
	}
	bad := func(msg, code string) bool { return send(object{"type": "error", "error": msg, "code": code}) }
	if !send(object{"type": "session.created", "id": fmt.Sprintf("sess-%d", e.seq.Add(1)), "created": time.Now().Unix()}) {
		return
	}
	ok, size := false, 0
	for {
		t, b, err := c.Read(ctx)
		if err != nil {
			return
		}
		if t == websocket.MessageBinary { // 真引擎没有这种消息；原样返回，用于测试透传
			if c.Write(ctx, t, b) != nil {
				return
			}
			continue
		}
		var m struct {
			Type, Model, Audio string
			Final              bool
		}
		if json.Unmarshal(b, &m) != nil {
			bad("Invalid JSON", "invalid_json")
			continue
		}
		switch m.Type {
		case "session.update":
			if ok = e.serves(m.Model); !ok {
				bad(fmt.Sprintf("The model `%s` does not exist.", m.Model), "model_not_found")
			}
		case "input_audio_buffer.append":
			size += len(m.Audio)
		case "input_audio_buffer.commit":
			if !ok {
				bad("Model not validated. Make sure to validate the model by sending a session.update event.", "model_not_validated")
				continue
			}
			if !m.Final {
				continue
			}
			s := fmt.Sprintf("收到 %d 字节音频", size)
			e.generated.Add(1)
			if !send(object{"type": "transcription.delta", "delta": s}) || !send(object{"type": "transcription.done", "text": s, "usage": object{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}}) {
				return
			}
		default:
			bad("Unknown event type: "+m.Type, "unknown_event")
		}
	}
}

func (e *Engine) metrics(w http.ResponseWriter) {
	e.mu.Lock()
	defer e.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	l := fmt.Sprintf(`engine="0",model_name=%q`, e.cfg.Served)
	var b strings.Builder
	one := func(name, kind, series string, v float64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n%s{%s} %v\n", name, name, name, kind, series, l, v)
	}
	one("vllm:num_requests_running", "gauge", "vllm:num_requests_running", float64(e.running.Load()))
	one("vllm:num_requests_waiting", "gauge", "vllm:num_requests_waiting", float64(e.waiting.Load()))
	one("vllm:kv_cache_usage_perc", "gauge", "vllm:kv_cache_usage_perc", e.cfg.KVUsage)
	one("vllm:num_preemptions", "counter", "vllm:num_preemptions_total", e.cfg.Preemptions)
	one("vllm:prompt_tokens", "counter", "vllm:prompt_tokens_total", float64(e.prompt.Load()))
	one("vllm:generation_tokens", "counter", "vllm:generation_tokens_total", float64(e.generated.Load()))
	const h = "vllm:time_to_first_token_seconds"
	fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s histogram\n", h, h, h)
	for i, x := range bounds {
		fmt.Fprintf(&b, "%s_bucket{%s,le=\"%v\"} %d\n", h, l, x, e.ttftBuckets[i])
	}
	fmt.Fprintf(&b, "%s_bucket{%s,le=\"+Inf\"} %d\n%s_count{%s} %d\n%s_sum{%s} %v\n", h, l, e.ttftCount, h, l, e.ttftCount, h, l, e.ttftSum)
	_, _ = io.WriteString(w, b.String())
}

// ErrExit 携带退出码。
type ErrExit struct{ Code int }

func (e ErrExit) Error() string { return fmt.Sprintf("退出码 %d", e.Code) }

// ExitCode 从错误里取退出码。
func ExitCode(err error) int {
	var x ErrExit
	switch {
	case err == nil:
		return 0
	case errors.As(err, &x):
		return x.Code
	}
	return 1
}

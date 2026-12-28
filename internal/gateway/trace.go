// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/version"
)

const (
	headerTrace      = "Traceparent"
	headerTraceState = "Tracestate"

	traceQueue   = 2048 // 等着发的请求数，每个请求十来段，一共十几 MB
	traceBatch   = 512  // 一次最多发多少个请求的
	traceEvery   = 2 * time.Second
	traceTimeout = 10 * time.Second
	traceTries   = 3
	traceLast    = 2 * time.Second // 网关退出时，最多再等这么久

	spanInternal, spanServer, spanClient = 1, 2, 3 // OTLP 里的编号
	spanFailed                           = 2

	stageForward = "forward" // 一次转发：连副本、等引擎返回、引擎陆续返回

	resultSent, resultDropped = "sent", "dropped"
)

// trace 是一个请求的追踪。为空表示这个请求不记。
type trace struct {
	id     string // 32 位十六进制
	parent string // 调用方的那一段，没有时为空
	state  string // 调用方带的 tracestate，原样带上
	root   string
	marks  []mark
}

// mark 记着某一刻进入了哪一步。
type mark struct {
	stage string
	at    time.Time
	send  *sending // 进入连副本这一步时，这次转发发给了谁
}

// sending 是一次转发。
type sending struct {
	span, deployment, replica string
	index                     int32
}

func hexID(n int) string {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:], rand.Uint64())  //nolint:gosec // 只用来区分，不要求猜不到
	binary.BigEndian.PutUint64(b[8:], rand.Uint64()) //nolint:gosec // 同上
	b[0] |= 1                                        // 全 0 不合规
	return hex.EncodeToString(b[:n])
}

// parseTrace 读调用方带来的 traceparent。写法不合规时当作没有带。
func parseTrace(h http.Header) (id, parent string, sampled, ok bool) {
	vs := h.Values(headerTrace)
	if len(vs) != 1 {
		return
	}
	p := strings.Split(strings.TrimSpace(vs[0]), "-")
	if len(p) < 4 || len(p[0]) != 2 || p[0] == "ff" || p[0] == "00" && len(p) != 4 || len(p[1]) != 32 || len(p[2]) != 16 || len(p[3]) != 2 {
		return
	}
	for _, s := range p[:4] {
		if strings.Trim(s, "0123456789abcdef") != "" {
			return
		}
	}
	if strings.Trim(p[1], "0") == "" || strings.Trim(p[2], "0") == "" {
		return
	}
	flags, _ := strconv.ParseUint(p[3], 16, 8)
	return p[1], p[2], flags&1 == 1, true
}

// startTrace 决定要不要记这个请求。调用方带了 traceparent 就听它的，没有带才抽样。
// 核对过密钥才调用：没有密钥的人不能让平台往收集器里写东西。
func (x *exchange) startTrace() {
	c := x.cfg.tracing
	if c == nil || x.benchmarking() {
		return
	}
	id, parent, sampled, ok := parseTrace(x.r.Header)
	if !ok {
		id, sampled = hexID(16), rand.Float64()*100 < c.Percent //nolint:gosec // 只是抽样
		x.r.Header.Del(headerTraceState)
		x.r.Header.Set(headerTrace, traceHeader(id, hexID(8), false)) // 没抽中的也告诉引擎，让它一起不记
	}
	if !sampled {
		return
	}
	x.steps.trace = &trace{id: id, parent: parent, state: x.r.Header.Get(headerTraceState), root: hexID(8), marks: []mark{{stage: x.steps.at, at: x.steps.since}}}
}

func traceHeader(id, span string, sampled bool) string {
	if sampled {
		return "00-" + id + "-" + span + "-01"
	}
	return "00-" + id + "-" + span + "-00"
}

// traceSend 记下这次转发发给谁，并让引擎的那几段接在它下面。这时在连副本这一步。
func (x *exchange) traceSend(h http.Header, l *lease) {
	t := x.steps.trace
	if t == nil {
		return
	}
	s := &sending{span: hexID(8), deployment: l.deployment, replica: l.recorded(), index: l.index}
	if t.marks[len(t.marks)-1].send != nil { // 上一个副本没连上，接着连这一个
		t.marks = append(t.marks, mark{stage: stageConnect, at: time.Now()})
	}
	t.marks[len(t.marks)-1].send = s
	if x.outside() == nil { // 公司外面的不用知道
		h.Set(headerTrace, traceHeader(t.id, s.span, true))
	}
}

type attr struct {
	Key   string    `json:"key"`
	Value attrValue `json:"value"`
}
type attrValue struct {
	String string `json:"stringValue,omitempty"`
	Int    string `json:"intValue,omitempty"` // OTLP 的 JSON 里 64 位整数写成字符串
	Bool   bool   `json:"boolValue,omitempty"`
}

type spanEvent struct {
	Time string `json:"timeUnixNano"`
	Name string `json:"name"`
}
type spanStatus struct {
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
}
type traceSpan struct {
	TraceID    string      `json:"traceId"`
	ID         string      `json:"spanId"`
	Parent     string      `json:"parentSpanId,omitempty"`
	State      string      `json:"traceState,omitempty"`
	Name       string      `json:"name"`
	Kind       int         `json:"kind"`
	Start      string      `json:"startTimeUnixNano"`
	End        string      `json:"endTimeUnixNano"`
	Attributes []attr      `json:"attributes,omitempty"`
	Events     []spanEvent `json:"events,omitempty"`
	Status     *spanStatus `json:"status,omitempty"`
}

func text(k, v string) attr        { return attr{k, attrValue{String: v}} }
func whole(k string, v int64) attr { return attr{k, attrValue{Int: strconv.FormatInt(v, 10)}} }
func nano(t time.Time) string      { return strconv.FormatInt(t.UnixNano(), 10) }

// spans 把请求经过的每一步写成一段，名字和请求记录里的一样。连副本、等引擎返回、引擎陆续返回，归在“转发”下面。
func (x *exchange) spans(r *pb.RequestLog, end time.Time) []traceSpan {
	t := x.steps.trace
	root := traceSpan{TraceID: t.id, ID: t.root, Parent: t.parent, State: t.state, Name: x.r.Method + " " + r.Endpoint, Kind: spanServer, Start: nano(x.start), End: nano(end), Attributes: []attr{
		text("http.request.method", x.r.Method), text("url.path", r.Endpoint), whole("http.response.status_code", int64(r.Status)), text("yaihub.request.id", x.id),
	}}
	if r.Service != "" {
		root.Attributes = append(root.Attributes, text("gen_ai.request.model", r.Service))
	}
	if r.Deployment != "" {
		root.Attributes = append(root.Attributes, text("yaihub.deployment", r.Deployment))
	}
	if n := x.who.key.GetName(); n != "" {
		root.Attributes = append(root.Attributes, text("yaihub.key.name", n))
	}
	if r.InputTokens > 0 {
		root.Attributes = append(root.Attributes, whole("gen_ai.usage.input_tokens", r.InputTokens))
	}
	if r.OutputTokens > 0 {
		root.Attributes = append(root.Attributes, whole("gen_ai.usage.output_tokens", r.OutputTokens))
	}
	if r.Code != "" {
		root.Attributes = append(root.Attributes, text("error.type", r.Code), text("yaihub.stage", r.Stage))
		if r.Status >= 500 { // 4xx 是调用方的问题，按约定不算这一段出错
			root.Status = &spanStatus{Code: spanFailed}
		}
	}
	out := []traceSpan{root}
	forward := -1 // 正在进行的转发在 out 里的位置
	for i, m := range t.marks {
		if m.stage == "" {
			continue
		}
		until := end
		if i+1 < len(t.marks) {
			until = t.marks[i+1].at
		}
		s := traceSpan{TraceID: t.id, ID: hexID(8), Parent: t.root, State: t.state, Name: m.stage, Kind: spanInternal, Start: nano(m.at), End: nano(until)}
		switch m.stage {
		case stageConnect:
			if forward = -1; m.send != nil {
				out = append(out, traceSpan{TraceID: t.id, ID: m.send.span, Parent: t.root, State: t.state, Name: stageForward, Kind: spanClient, Start: s.Start, End: s.End, Attributes: []attr{
					text("yaihub.deployment", m.send.deployment), text("yaihub.replica.id", m.send.replica), whole("yaihub.replica.index", int64(m.send.index)),
				}})
				forward = len(out) - 1
			}
			fallthrough
		case stageWait, stageGenerate:
			if forward < 0 {
				continue // 换下一个副本时，会短暂地回到出错的那一步
			}
			if s.Parent, out[forward].End = out[forward].ID, s.End; m.stage == stageGenerate {
				out[forward].Events = []spanEvent{{s.Start, "first_byte"}}
			}
		default:
			forward = -1
		}
		out = append(out, s)
	}
	return out
}

// tracer 把记下来的追踪成批发给收集器。发不出去就丢掉，不影响请求。
type tracer struct {
	gateway string
	cfg     func() *config
	queue   chan []traceSpan
	count   *prometheus.CounterVec
	warned  time.Time
}

func newTracer(gateway string, cfg func() *config) *tracer {
	return &tracer{gateway: gateway, cfg: cfg, queue: make(chan []traceSpan, traceQueue),
		count: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "yaihub_gateway_traces_total", Help: "记了追踪的请求数。result 是 sent（收集器收下了）或 dropped（发不出去，丢掉了）"}, []string{"result"})}
}

func (t *tracer) add(s []traceSpan) {
	select {
	case t.queue <- s:
	default: // 收集器太慢，积压满了
		t.count.WithLabelValues(resultDropped).Inc()
	}
}

// run 一直发到 ctx 结束，再试一次把剩下的发完。
func (t *tracer) run(ctx context.Context) {
	tick := time.NewTicker(traceEvery)
	defer tick.Stop()
	var batch [][]traceSpan
	flush := func(ctx context.Context, tries int) {
		if len(batch) > 0 {
			t.send(ctx, batch, tries)
			batch = nil
		}
	}
	for {
		select {
		case s := <-t.queue:
			if batch = append(batch, s); len(batch) >= traceBatch {
				flush(ctx, traceTries)
			}
		case <-tick.C:
			flush(ctx, traceTries)
		case <-ctx.Done():
			for len(t.queue) > 0 && len(batch) < traceQueue {
				batch = append(batch, <-t.queue)
			}
			flush(ctx, 1)
			return
		}
	}
}

func (t *tracer) send(ctx context.Context, batch [][]traceSpan, tries int) {
	c := t.cfg()
	if c.tracing == nil { // 刚关掉
		return
	}
	var all []traceSpan
	for _, s := range batch {
		all = append(all, s...)
	}
	b, err := json.Marshal(tracesBody(t.gateway, all))
	if err != nil {
		return // 都是普通的字段，不会发生
	}
	// 网关退出时，正在发的不马上断开，免得丢掉一整批。
	post, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(traceLast, cancel) })()
	for i := range tries {
		var again bool
		if again, err = postTraces(post, c, b); err == nil {
			t.count.WithLabelValues(resultSent).Add(float64(len(batch)))
			return
		}
		if !again || i == tries-1 || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second << i):
		}
	}
	t.count.WithLabelValues(resultDropped).Add(float64(len(batch)))
	if time.Since(t.warned) > time.Minute {
		t.warned = time.Now()
		slog.Warn("追踪发不出去，丢掉了一部分；请检查系统设置里收集器的地址，和这台机器能不能访问它", "address", c.tracing.Url, "error", err)
	}
}

func tracesBody(gateway string, spans []traceSpan) any {
	return map[string]any{"resourceSpans": []any{map[string]any{
		"resource":   map[string]any{"attributes": []attr{text("service.name", "yaihub-gateway"), text("service.version", version.Version), text("service.instance.id", gateway)}},
		"scopeSpans": []any{map[string]any{"scope": map[string]string{"name": "yaihub"}, "spans": spans}}}}}
}

// postTraces 发一批。again 表示过一会儿再发可能行。
func postTraces(ctx context.Context, c *config, body []byte) (again bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, traceTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tracing.Url, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "yaihub")
	if a := c.tracing.Authorization; a != "" {
		req.Header.Set("Authorization", a)
	}
	resp, err := c.outside.RoundTrip(req)
	if err != nil {
		return true, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch s := resp.StatusCode; {
	case s >= 200 && s < 300:
	case s == http.StatusTooManyRequests || s >= 502 && s <= 504:
		return true, fmt.Errorf("收集器返回 %d", s)
	default:
		return false, fmt.Errorf("收集器返回 %d：%s", s, clean(string(b)))
	}
	var r struct {
		Partial struct {
			Rejected json.Number `json:"rejectedSpans"`
			Message  string      `json:"errorMessage"`
		} `json:"partialSuccess"`
	}
	if json.Unmarshal(b, &r) == nil && cmp.Or(r.Partial.Rejected, "0") != "0" { // 规范要求这种情况不重发
		return false, fmt.Errorf("收集器拒收了 %s 段：%s", r.Partial.Rejected, clean(r.Partial.Message))
	}
	return false, nil
}

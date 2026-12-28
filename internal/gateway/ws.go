// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync/atomic"
	"time"
)

const (
	wsHandshake = 30 * time.Second
	// wsMaxText 是一条文本消息的上限。文本消息要读完整才能检查内容。
	wsMaxText  = 16 << 20
	wsText     = 1
	wsControl  = 8 // 这个和更大的操作码是控制帧
	wsPolicy   = 1008
	wsTooLarge = 1009
)

// websocket 在建连时选副本，之后固定在这个副本上。
// 握手之后直接搬运字节：ping、关闭码和二进制消息都由两端自己处理。文本消息读完整后再转发，网关在里面改写服务名、检查地址。
func (x *exchange) websocket() {
	service := x.r.URL.Query().Get("model")
	if x.who.service != "" { // 短期令牌只能用于签发时的服务
		if service != "" && service != x.who.service {
			x.reject(&apiError{status: http.StatusForbidden, typ: "invalid_request_error", code: "token_service_mismatch", text: "这个短期令牌不能用于服务 " + service + "。请用 API 密钥为它另外换取令牌"})
			return
		}
		service = x.who.service
	}
	if e := x.open(service); e != nil {
		x.reject(e)
		return
	}
	status := x.wsServe(service)
	x.finish(status, tokens{}, true)
}

// pickSession 选会话最少的副本，并占用一个会话名额。
func (x *exchange) pickSession(tried map[string]bool) (*lease, *apiError) {
	full := map[string]bool{}
	for {
		skip := maps.Clone(tried)
		maps.Copy(skip, full)
		l, e := x.pick(x.r.Context(), skip, 0)
		if e != nil {
			if len(full) > 0 {
				e = sessionsFull("服务 " + x.service)
			}
			return nil, e
		}
		q := quota{subject: replicaSubject + l.replicaID, title: "副本", sessions: l.maxSessions}
		if l.session, _, e = x.p.limits.enter(x.r.Context(), []quota{q}, takeSession, x.cfg.fleet); e == nil {
			return l, nil
		}
		l.release()
		if e.status == statusClientClosed {
			return nil, e
		}
		full[l.replicaID] = true // 刚被别的会话占满
	}
}

func (x *exchange) wsServe(service string) int {
	x.enter(stagePick)
	tried := map[string]bool{}
	l, e := x.pickSession(tried)
	if e != nil {
		return x.reject(e)
	}
	defer func() { l.release() }()
	for {
		x.lease = l
		x.attempts++
		x.tries++
		tried[l.replicaID] = true
		resp, sent, err := x.wsDial(l)
		if err == nil {
			up, upgraded := resp.Body.(io.ReadWriteCloser)
			switch {
			case resp.StatusCode == http.StatusSwitchingProtocols && upgraded:
				x.answered(l)
				status := x.wsRelay(up, resp.Header, l.model, service)
				_ = up.Close()
				return status
			case resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusBadGateway:
				// 引擎拒绝握手，原样告诉调用方。
				l.ok()
				if t := resp.Header.Get("Content-Type"); t != "" {
					x.w.Header().Set("Content-Type", t)
				}
				x.w.WriteHeader(resp.StatusCode)
				_, _ = io.Copy(x.w, io.LimitReader(resp.Body, 64<<10))
				_ = resp.Body.Close()
				return resp.StatusCode
			}
			_ = resp.Body.Close()
			sent, err = false, fmt.Errorf("副本返回 %d", resp.StatusCode)
		}
		if x.r.Context().Err() != nil {
			x.code = codeClientClosed
			return statusClientClosed
		}
		l.fail()
		slog.Warn("建立 WebSocket 失败，已暂时摘除副本", "request", x.id, "deployment", l.deployment, "replica", l.index, "address", l.addr, "error", err)
		if !sent {
			if n, _ := x.pickSession(tried); n != nil {
				l.release()
				l = n
				continue
			}
		}
		return x.reject(&apiError{status: http.StatusBadGateway, typ: "server_error", code: "replica_unreachable", retryAfter: "10", text: "连接不上副本。请稍后重试，或在控制台查看副本状态"})
	}
}

// wsDial 把握手转给副本。不转发扩展协商，这样双方都不会压缩，网关才能读懂文本消息。
func (x *exchange) wsDial(l *lease) (*http.Response, bool, error) {
	x.enter(stageConnect)
	ctx, cancel := context.WithCancel(x.r.Context())
	timer := time.AfterFunc(wsHandshake, cancel)
	defer timer.Stop()
	var connected atomic.Pointer[time.Time]
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
		now := time.Now()
		connected.Store(&now)
	}})
	head, q := outHeader(x.r.Header, l), x.r.URL.Query()
	hideToken(head, q)
	if q.Has("model") || x.who.service != "" {
		q.Set("model", l.model)
	}
	u := url.URL{Scheme: "http", Host: l.addr, Path: x.r.URL.Path, RawQuery: q.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		cancel()
		return nil, false, err
	}
	req.Header = head
	x.traceSend(head, l)
	req.Header.Del("Sec-Websocket-Extensions")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	resp, err := x.p.transport.RoundTrip(req)
	at := connected.Load()
	if at != nil {
		x.steps.enter(stageWait, *at)
	}
	if err != nil {
		cancel()
		return nil, at != nil, err
	}
	if rw, ok := resp.Body.(io.ReadWriteCloser); ok {
		resp.Body = &upgradedBody{rw, cancel}
	} else {
		resp.Body = &cancelBody{resp.Body, cancel}
	}
	return resp, true, nil
}

// cancelBody 在关闭时顺便释放请求的 context。
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error { defer b.cancel(); return b.ReadCloser.Close() }

type upgradedBody struct {
	io.ReadWriteCloser
	cancel context.CancelFunc
}

func (b *upgradedBody) Close() error { defer b.cancel(); return b.ReadWriteCloser.Close() }

// wsRelay 双向搬运，任何一边断开就结束。
func (x *exchange) wsRelay(up io.ReadWriteCloser, h http.Header, model, service string) int {
	down, buf, err := http.NewResponseController(x.w).Hijack()
	if err != nil {
		return x.reject(invalid("这个连接不能升级为 WebSocket，请使用 HTTP/1.1"))
	}
	x.wrote, x.firstByte = true, time.Now()
	x.steps.enter(stageGenerate, x.firstByte)
	defer func() { _ = down.Close() }()
	_ = down.SetDeadline(time.Time{})
	var head bytes.Buffer
	head.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	h.Del(headerReplica)
	h.Set(headerRequest, x.id)
	h.Set(headerTarget, x.lease.deployment)
	if x.who.person != nil {
		h.Set(headerReplica, x.lease.title())
	}
	chooseProtocol(protocols(x.r.Header), h)
	_ = h.Write(&head)
	head.WriteString("\r\n")
	if _, err := down.Write(head.Bytes()); err != nil {
		x.code = codeClientClosed
		return statusClientClosed
	}
	done := make(chan error, 2)
	s := &wsSession{down: down, replica: x.lease.replicaID, service: x.service, end: done}
	defer x.p.sessions.add(s)()
	go func() {
		b, last := make([]byte, 16<<10), time.Time{}
		for {
			n, err := up.Read(b)
			if n > 0 {
				if now := time.Now(); now.Sub(last) > writeStall/2 { // 不必每块都改
					last = now
					_ = down.SetWriteDeadline(now.Add(2 * writeStall))
				}
				if werr := s.write(b[:n]); werr != nil {
					done <- werr
					return
				}
			}
			if err != nil {
				if !s.goodbye() {
					err = errReplicaGone
				}
				done <- err
				return
			}
		}
	}()
	go func() {
		err := pumpFrames(up, buf.Reader, func(b []byte) ([]byte, error) {
			if json.Valid(b) {
				if e := x.cfg.checkMedia(b); e != nil {
					return nil, &wsRefused{wsPolicy, "media_url_not_allowed: 不允许下载网上的文件，请把内容转成 base64"}
				}
			}
			return rewriteSession(b, service, model), nil
		}, s.leave)
		var refused *wsRefused
		if errors.As(err, &refused) {
			s.closeWith(refused.code, refused.reason) // 对方应答或等待到期后断开
			return
		}
		done <- err
	}()
	if err := <-done; errors.Is(err, errReplicaGone) {
		x.code = codeDisconnected
		slog.Warn("实时会话中断：副本断开了连接", "request", x.id, "deployment", x.lease.deployment, "replica", x.lease.index)
	} else if err != nil && !errors.Is(err, io.EOF) {
		slog.Debug("WebSocket 结束", "request", x.id, "deployment", x.lease.deployment, "replica", x.lease.index, "reason", err)
	}
	return http.StatusSwitchingProtocols
}

// wsRefused 表示网关拒绝了调用方的消息，要用这个关闭码断开。
type wsRefused struct {
	code   uint16
	reason string
}

func (e *wsRefused) Error() string { return e.reason }

// pumpFrames 逐帧搬运调用方发来的数据。文本消息拼完整后交给 rewrite，再作为一帧转发；
// 分片也要拼起来，否则拆开发送就能绕过检查。其他帧原样通过。
func pumpFrames(dst io.Writer, src *bufio.Reader, rewrite func([]byte) ([]byte, error), leaving func()) error {
	buf := make([]byte, 16<<10)
	var text bytes.Buffer // 正在拼的文本消息，已去掉掩码
	inText := false
	for {
		if _, err := io.ReadFull(src, buf[:2]); err != nil {
			return err
		}
		fin, op := buf[0]&0x80 != 0, buf[0]&0x0f
		size, head := uint64(buf[1]&0x7f), 2
		switch size {
		case 126:
			head = 4
		case 127:
			head = 10
		}
		masked := buf[1]&0x80 != 0
		if masked {
			head += 4
		}
		if _, err := io.ReadFull(src, buf[2:head]); err != nil {
			return err
		}
		switch size {
		case 126:
			size = uint64(binary.BigEndian.Uint16(buf[2:]))
		case 127:
			size = binary.BigEndian.Uint64(buf[2:])
		}
		if op == wsText || (op == 0 && inText) {
			if !masked {
				return errors.New("调用方发来的帧没有掩码")
			}
			if op == wsText {
				text.Reset()
			}
			if size > wsMaxText-uint64(text.Len()) { //nolint:gosec // 长度不会是负数
				return &wsRefused{wsTooLarge, "一条文本消息不能超过 16 MiB"}
			}
			key, from := [4]byte(buf[head-4:head]), text.Len()
			if _, err := io.CopyN(&text, src, int64(size)); err != nil { // 不超过 wsMaxText
				return err
			}
			b := text.Bytes()
			for i := range b[from:] {
				b[from+i] ^= key[i&3]
			}
			if inText = !fin; inText {
				continue
			}
			out, err := rewrite(b)
			if err != nil {
				return err
			}
			if _, err := dst.Write(textFrame(out, key)); err != nil {
				return err
			}
			if text.Cap() > 1<<20 { // 偶尔的大消息不要一直占着内存
				text = bytes.Buffer{}
			}
			continue
		}
		if op < wsControl {
			inText = false
		} else if op == wsClose {
			leaving()
		}
		at := head
		for {
			n := int(min(size, uint64(len(buf)-at))) //nolint:gosec // 不超过缓冲区
			if _, err := io.ReadFull(src, buf[at:at+n]); err != nil {
				return err
			}
			if _, err := dst.Write(buf[:at+n]); err != nil {
				return err
			}
			if size -= uint64(n); size == 0 {
				break
			}
			at = 0
		}
	}
}

// textFrame 把一条完整的文本消息写成一个带掩码的帧。
func textFrame(b []byte, key [4]byte) []byte {
	f := append(make([]byte, 0, len(b)+14), 0x80|wsText)
	switch n := len(b); {
	case n < 126:
		f = append(f, 0x80|byte(n))
	case n <= 0xffff:
		f = binary.BigEndian.AppendUint16(append(f, 0x80|126), uint16(n))
	default:
		f = binary.BigEndian.AppendUint64(append(f, 0x80|127), uint64(n))
	}
	f = append(f, key[:]...)
	for i, c := range b {
		f = append(f, c^key[i&3])
	}
	return f
}

var sessionUpdate = []byte("session.update")

// rewriteSession 改写会话设置里的服务名：vLLM 的实时接口在 session.update 消息里还会再给一次 model。
func rewriteSession(b []byte, service, deployment string) []byte {
	if !bytes.Contains(b, sessionUpdate) {
		return b
	}
	ms, err := members(b)
	if err != nil {
		return b
	}
	var at *span
	kind := ""
	for _, m := range ms {
		v := b[m.value.from:m.value.to]
		var s string
		if json.Unmarshal(v, &s) != nil {
			continue
		}
		switch m.name {
		case "type":
			kind = s
		case "model":
			if s == service {
				at = &m.value
			}
		}
	}
	if kind != "session.update" || at == nil {
		return b
	}
	name, _ := json.Marshal(deployment)
	return append(append(append(make([]byte, 0, len(b)+len(name)), b[:at.from]...), name...), b[at.to:]...)
}

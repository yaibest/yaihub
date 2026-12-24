// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// 短期令牌给浏览器建立实时会话用：浏览器的 WebSocket 不能带请求头，也不应拿到长期的 API 密钥。

const (
	pathClientSecrets  = "/v1/realtime/client_secrets" //nolint:gosec // 这是接口路径，不是凭据
	tokenPrefix        = "yt_"
	tokenDefault       = 5 * time.Minute
	tokenMax           = 30 * time.Minute
	tokenProtocol      = "openai-insecure-api-key."
	headerProtocol     = "Sec-Websocket-Protocol"
	maxClientSecretLen = 64 << 10
)

// claims 是令牌的内容：哪个密钥签的，能用哪个服务，到什么时候。
type claims struct {
	Key     string `json:"k"`
	Service string `json:"s"`
	Expires int64  `json:"e"`
	Nonce   string `json:"n"`
}

func sign(key []byte, payload string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("yaihub realtime token\n" + payload))
	return m.Sum(nil)
}

func issueToken(key []byte, c claims) string {
	c.Nonce = rand.Text()[:12]
	b, _ := json.Marshal(c)
	p := base64.RawURLEncoding.EncodeToString(b)
	return tokenPrefix + p + "." + base64.RawURLEncoding.EncodeToString(sign(key, p))
}

func openToken(key []byte, token string) (c claims, ok bool) {
	p, mac, found := strings.Cut(strings.TrimPrefix(token, tokenPrefix), ".")
	got, err := base64.RawURLEncoding.Strict().DecodeString(mac)
	if !found || err != nil || len(key) == 0 || !hmac.Equal(got, sign(key, p)) {
		return c, false
	}
	b, err := base64.RawURLEncoding.DecodeString(p)
	return c, err == nil && json.Unmarshal(b, &c) == nil
}

// protocols 列出握手里请求的子协议。
func protocols(h http.Header) []string {
	var out []string
	for _, v := range h.Values(headerProtocol) {
		for s := range strings.SplitSeq(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// browserToken 从查询参数或子协议里取短期令牌。
func browserToken(r *http.Request) string {
	if t := r.URL.Query().Get("token"); t != "" {
		return t
	}
	for _, p := range protocols(r.Header) {
		if t, ok := strings.CutPrefix(p, tokenProtocol); ok {
			return t
		}
	}
	return ""
}

// hideToken 去掉要转给引擎的令牌。
func hideToken(h http.Header, q url.Values) {
	q.Del("token")
	if ps := protocols(h); len(ps) > 0 {
		ps = slices.DeleteFunc(ps, func(p string) bool { return strings.HasPrefix(p, tokenProtocol) })
		h.Del(headerProtocol)
		if len(ps) > 0 {
			h.Set(headerProtocol, strings.Join(ps, ", "))
		}
	}
}

// chooseProtocol 在引擎没有选择子协议时替它选一个，否则浏览器会认为握手失败。
func chooseProtocol(offered []string, answer http.Header) {
	if len(offered) == 0 || answer.Get(headerProtocol) != "" {
		return
	}
	p := offered[0]
	for _, x := range offered {
		if !strings.HasPrefix(x, tokenProtocol) {
			p = x
			break
		}
	}
	answer.Set(headerProtocol, p)
}

// clientSecrets 用 API 密钥换短期令牌，请求和响应的格式与 OpenAI 一致。
func (p *Proxy) clientSecrets(w http.ResponseWriter, r *http.Request, c *config, who *caller) {
	fail := func(e *apiError) { writeError(w, r, e) }
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		fail(&apiError{status: http.StatusMethodNotAllowed, typ: "invalid_request_error", code: "method_not_allowed", text: "请用 POST"})
		return
	}
	if who.internal || who.key.Benchmark {
		fail(&apiError{status: http.StatusForbidden, typ: "invalid_request_error", code: "api_key_required", text: "请用 API 密钥换取短期令牌"})
		return
	}
	if len(c.tokenKey) == 0 {
		fail(unavailable("not_ready", "网关还没有拿到签名密钥。请确认控制面已升级并启动，稍后重试"))
		return
	}
	var in struct {
		Model   string `json:"model"`
		Expires struct {
			Seconds int64 `json:"seconds"`
		} `json:"expires_after"`
		Session map[string]json.RawMessage `json:"session"`
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxClientSecretLen))
	if err != nil || json.Unmarshal(b, &in) != nil {
		fail(invalid(`请求体应为 JSON，例如 {"session":{"model":"服务名"}}`))
		return
	}
	service := in.Model
	if v, ok := in.Session["model"]; ok {
		_ = json.Unmarshal(v, &service)
	}
	if service == "" {
		fail(invalid("缺少 session.model，应填写服务名"))
		return
	}
	if c.services[service] == nil || !who.allows(service) {
		fail(unknownService(service))
		return
	}
	life := tokenDefault
	if s := in.Expires.Seconds; s != 0 {
		if s < 10 || s > int64(tokenMax/time.Second) {
			fail(invalid("expires_after.seconds 应在 10 到 %d 之间", int64(tokenMax/time.Second)))
			return
		}
		life = time.Duration(s) * time.Second
	}
	end := p.now().Add(life).Unix()
	if k := who.key.ExpiresUnix; k > 0 {
		end = min(end, k)
	}
	if in.Session == nil {
		in.Session = map[string]json.RawMessage{"type": json.RawMessage(`"realtime"`)}
	}
	in.Session["model"], _ = json.Marshal(service)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"value": issueToken(c.tokenKey, claims{Key: who.id, Service: service, Expires: end}), "expires_at": end, "session": in.Session})
}

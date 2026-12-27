// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"
)

// 引擎会去下载请求里的图片、视频、音频地址，其中可能是内网地址。这里在转发前检查。
//
// 能放地址的字段很多，新版引擎还会再加，所以不列“要检查的字段”，而是反过来：
// 除了下面这些已知的，任何以网址开头的值都要检查。漏列只会误拦，不会漏放。

// plainKeys 的值是文字，引擎不会当成地址去访问。值是对象或数组里的对象时，里面照样检查。
var plainKeys = set("text", "content", "input", "prompt", "negative_prompt", "suffix", "query", "documents", "texts", "instructions", "instruct", "instruction",
	"system", "ref_text", "reasoning", "reasoning_content", "thinking", "arguments", "output", "transcript", "refusal", "description", "name", "title",
	"stop", "stop_sequences", "user", "guided_choice", "guided_regex", "guided_grammar", "model")

// opaqueKeys 里面是格式定义或附注，整个跳过。
var opaqueKeys = set("tools", "functions", "response_format", "structured_outputs", "guided_json", "structural_tag", "json_schema", "schema",
	"metadata", "annotations", "citations", "chat_template_kwargs")

func set(names ...string) map[string]bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return m
}

// checkMedia 检查请求里引擎会去下载的地址。b 必须是合法的 JSON。
func (c *config) checkMedia(b []byte) *apiError {
	m := &mediaCheck{b: b, allowed: c.media}
	m.walk(0, "")
	return m.bad
}

// checkField 检查表单的一个字段。值可以是地址，也可以是内嵌的 JSON。
func (c *config) checkField(name string, v []byte) error {
	if plainKeys[name] || opaqueKeys[name] {
		return nil
	}
	if s := string(v); remote(s) && !allowedMedia(s, c.media) {
		return mediaError(name, s)
	}
	if json.Valid(v) {
		if e := c.checkMedia(v); e != nil {
			return e
		}
	}
	return nil
}

type mediaCheck struct {
	b       []byte
	allowed []string
	bad     *apiError
}

// walk 走过一个值，返回它后面的位置。key 是它所在的字段，数组里的值沿用数组的。
func (m *mediaCheck) walk(i int, key string) int {
	b := m.b
	i = skipSpace(b, i)
	switch b[i] {
	case '{':
		for i = skipSpace(b, i+1); b[i] != '}'; i = skipSpace(b, i) {
			if b[i] == ',' {
				i++
				continue
			}
			end := skipValue(b, i)
			var name string
			_ = json.Unmarshal(b[i:end], &name)
			i = skipSpace(b, skipSpace(b, end)+1) // 冒号
			if opaqueKeys[name] {
				i = skipValue(b, i)
			} else {
				i = m.walk(i, name)
			}
		}
		return i + 1
	case '[':
		for i = skipSpace(b, i+1); b[i] != ']'; i = skipSpace(b, i) {
			if b[i] == ',' {
				i++
				continue
			}
			i = m.walk(i, key)
		}
		return i + 1
	case '"':
		end := skipValue(b, i)
		if m.bad == nil && !plainKeys[key] && !strings.HasPrefix(string(b[i:min(end, i+6)]), `"data:`) {
			var s string
			if json.Unmarshal(b[i:end], &s) == nil && remote(s) && !allowedMedia(s, m.allowed) {
				m.bad = mediaError(key, s)
			}
		}
		return end
	}
	return skipValue(b, i)
}

// remote 判断一个值是不是要去别处取的地址。引擎解析时会忽略一些空白和控制字符，这里也去掉再看。
func remote(s string) bool {
	head := make([]rune, 0, 64) // 协议名在最前面，不用看完：后面可能是几十 MB 的 base64
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			continue
		}
		if head = append(head, unicode.ToLower(r)); len(head) == cap(head) {
			break
		}
	}
	scheme, rest, ok := strings.Cut(string(head), ":")
	if !ok || scheme == "" || scheme == "data" || strings.ContainsFunc(scheme, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && !strings.ContainsRune("+-.", r)
	}) {
		return false
	}
	return strings.HasPrefix(rest, "//") || strings.HasPrefix(rest, `\\`) || slices.Contains([]string{"http", "https", "file", "ftp"}, scheme)
}

// allowedMedia 判断地址的域名是否在允许的名单里。各种解析器对怪异写法的理解不同，所以有歧义的一律不放行。
func allowedMedia(s string, allowed []string) bool {
	if len(allowed) == 0 || strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r == '\\' || r > unicode.MaxASCII }) {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil && slices.Contains(allowed, strings.ToLower(u.Hostname()))
}

func mediaError(key, s string) *apiError {
	host := ""
	if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
		host = "（" + u.Hostname() + "）"
	}
	return &apiError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "media_url_not_allowed",
		text: fmt.Sprintf("%s 里的地址%s不允许访问：为了防止借模型访问内网，默认不下载网上的文件。请把文件转成 base64 放进请求，格式是 data:image/png;base64,…；或请管理员在“系统设置”里允许这个域名", key, host)}
}

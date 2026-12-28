// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

// 最终用户依次从请求头、请求体的几个字段里取；请求头不转给引擎。
func TestEndUser(t *testing.T) { // 2-L4
	g := newRig(t)
	var leaked []string
	g.engine("dep", engine.Config{OnRequest: func(r *http.Request, _ []byte) {
		if v := r.Header.Get(headerEndUser); v != "" {
			leaked = append(leaked, v)
		}
	}})
	g.snap.Deployments[0].Replicas[0].Paths = append(g.snap.Deployments[0].Replicas[0].Paths, "/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/audio/transcriptions", "/v1/realtime")
	g.snap.EndUserKey = []byte("secret")
	g.p.Apply(g.snap)
	const chat, messages, responses = "/v1/chat/completions", "/v1/messages", "/v1/responses"
	cases := []struct {
		name, path, extra, head, want string
	}{
		{"请求头最优先", chat, `,"safety_identifier":"body","user":"old"`, "alice", "alice"},
		{"safety_identifier 在 user 前面", chat, `,"user":"old","safety_identifier":"body"`, "", "body"},
		{"user", chat, `,"user":"old"`, "", "old"},
		{"空的不算", chat, `,"safety_identifier":" ","user":"old"`, "\t", "old"},
		{"Responses 接口", responses, `,"input":"x","safety_identifier":"body"`, "", "body"},
		{"Anthropic 接口的 metadata", messages, `,"metadata":{"user_id":"claude"}`, "", "claude"},
		{"别的接口的 metadata 不是它", chat, `,"metadata":{"user_id":"mine"}`, "", ""},
		{"没有写", chat, ``, "", ""},
		{"写成数字的由引擎去管", chat, `,"user":42`, "", ""},
		{"去掉控制字符，不能冒充“其他”那一行", chat, `,"user":"\u0001"`, "", ""},
		{"换行和首尾空白", chat, `,"user":" a\nb\u0000 "`, "", "ab"},
		{"最长 128 个字符", chat, `,"user":"` + strings.Repeat("字", 300) + `"`, "", strings.Repeat("字", 128)},
	}
	for mode, on := range map[pb.EndUsers]bool{pb.EndUsers_END_USERS_UNSPECIFIED: false, pb.EndUsers_END_USERS_PLAIN: true, pb.EndUsers_END_USERS_HASH: true} {
		g.snap.Keys[0].EndUsers = mode
		g.p.Apply(g.snap)
		for _, c := range cases {
			opts := []opt{}
			if c.head != "" {
				opts = append(opts, header(headerEndUser, c.head))
			}
			status, b, _ := g.do("POST", c.path, `{"model":"svc","max_tokens":1,"messages":[]`+c.extra+`}`, opts...)
			if status != http.StatusOK {
				t.Fatalf("%s：%d %s", c.name, status, b)
			}
			want := c.want
			if !on {
				want = ""
			} else if mode == pb.EndUsers_END_USERS_HASH && want != "" {
				want = wire.HashEndUser([]byte("secret"), want)
			}
			if r := g.last(); r.EndUser != want || r.ByEndUser != on {
				t.Errorf("%v %s：得到 %q %v，应为 %q", mode, c.name, r.EndUser, r.ByEndUser, want)
			}
		}
	}
	if len(leaked) > 0 {
		t.Errorf("请求头转给了引擎：%v", leaked)
	}

	g.snap.Keys[0].EndUsers = pb.EndUsers_END_USERS_PLAIN
	g.p.Apply(g.snap)
	t.Run("表单", func(t *testing.T) {
		var b bytes.Buffer
		f := multipart.NewWriter(&b)
		for k, v := range map[string]string{"model": "svc", "user": "form"} {
			_ = f.WriteField(k, v)
		}
		w, _ := f.CreateFormFile("file", "a.wav")
		_, _ = w.Write([]byte("RIFF"))
		_ = f.Close()
		if s, out, _ := g.do("POST", "/v1/audio/transcriptions", b.String(), header("Content-Type", f.FormDataContentType())); s != http.StatusOK {
			t.Fatal(s, out)
		}
		if r := g.last(); r.EndUser != "form" {
			t.Errorf("%v", r)
		}
	})
	t.Run("实时会话", func(t *testing.T) {
		c, _, err := g.ws("?model=svc", header(headerEndUser, "caller"))
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Close(websocket.StatusNormalClosure, "")
		wait(t, "记下用量", func() bool { return g.count() > 0 })
		if r := g.last(); r.EndUser != "caller" {
			t.Errorf("%v", r)
		}
	})
}

// 缓存命中和推理 token，三种接口的写法不同；引擎没给时是 0。
func TestTokenDetails(t *testing.T) { // 2-L4
	for _, c := range []struct {
		name, body string
		want       tokens
	}{
		{"对话接口", `{"usage":{"prompt_tokens":100,"completion_tokens":30,"total_tokens":130,"prompt_tokens_details":{"cached_tokens":64},"completion_tokens_details":{"reasoning_tokens":20}}}`, tokens{100, 30, 64, 20}},
		{"Responses 接口", `{"usage":{"input_tokens":100,"output_tokens":30,"input_tokens_details":{"cached_tokens":64},"output_tokens_details":{"reasoning_tokens":20}}}`, tokens{100, 30, 64, 20}},
		{"Anthropic 接口", `{"usage":{"input_tokens":36,"cache_read_input_tokens":64,"output_tokens":30}}`, tokens{100, 30, 64, 0}},
		{"引擎没有给", `{"usage":{"prompt_tokens":100,"completion_tokens":30,"prompt_tokens_details":null}}`, tokens{100, 30, 0, 0}},
		{"不会比总数多", `{"usage":{"prompt_tokens":10,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":64},"completion_tokens_details":{"reasoning_tokens":20}}}`, tokens{10, 3, 10, 3}},
	} {
		var e edges
		e.write([]byte(c.body))
		if got := e.tokens(); got != c.want {
			t.Errorf("%s：%+v，应为 %+v", c.name, got, c.want)
		}
	}

	g := newRig(t)
	g.engine("dep", engine.Config{Tokens: 10, CacheReport: true, Reasoning: true})
	prompt := strings.Repeat("同样的开头。", 100)
	for i, stream := range []string{"false", "true"} {
		if s, b, _ := g.do("POST", "/v1/chat/completions", `{"model":"svc","stream":`+stream+`,"messages":[{"role":"user","content":"`+prompt+`"}]}`); s != http.StatusOK {
			t.Fatal(s, b)
		}
		r := g.last()
		if r.ReasoningTokens != 5 || (r.CachedTokens > r.InputTokens*9/10) != (i > 0) || r.CachedTokens > r.InputTokens {
			t.Errorf("第 %d 个：%v", i+1, r)
		}
	}
}

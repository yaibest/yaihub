// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

func TestCheckMedia(t *testing.T) { // 2-I1
	t.Parallel()
	c := &config{media: []string{"img.example.com", "10.0.0.8"}}
	closed := &config{}
	bad := map[string]string{
		"对话":           `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"%s"}}]}]}`,
		"直接写地址":        `{"messages":[{"content":[{"type":"image_url","image_url":"%s"}]}]}`,
		"不写类型":         `{"messages":[{"content":[{"video_url":{"url":"%s"}}]}]}`,
		"Responses":    `{"input":[{"role":"user","content":[{"type":"input_image","image_url":"%s"}]}]}`,
		"Messages":     `{"messages":[{"content":[{"type":"image","source":{"type":"url","url":"%s"}}]}]}`,
		"工具结果里的图片":     `{"messages":[{"content":[{"type":"tool_result","content":[{"type":"image","source":{"type":"url","url":"%s"}}]}]}]}`,
		"向量":           `{"input":[{"text":"x","image":"%s"}]}`,
		"重排":           `{"query":"x","documents":[{"content":[{"type":"image_url","image_url":{"url":"%s"}}]}]}`,
		"克隆声音":         `{"input":"x","ref_audio":"%s"}`,
		"几段声音":         `{"input":"x","ref_audio":["data:audio/wav;base64,AA","%s"]}`,
		"以后才有的字段":      `{"extra_body":{"some_new_field":{"deep":["%s"]}}}`,
		"重复的字段":        `{"image_url":{"url":"%s","url":"data:image/png;base64,AA"}}`,
		"字段名用了转义":      `{"image\u005furl":"%s"}`,
		"实时会话":         `{"type":"conversation.item.create","item":{"content":[{"type":"input_image","image_url":"%s"}]}}`,
		"藏在工具定义旁边":     `{"tools":[{"x":{"y":[1,"}"]}}],"image_url":"%s"}`,
		"文字字段里的对象照样检查": `{"content":{"url":"%s"}}`,
	}
	for name, f := range bad {
		b := fmt.Sprintf(f, "http://169.254.169.254/latest/meta-data")
		if !json.Valid([]byte(b)) {
			t.Fatalf("%s：用例不是合法的 JSON：%s", name, b)
		}
		for _, x := range []*config{c, closed} {
			if e := x.checkMedia([]byte(b)); e == nil || e.code != "media_url_not_allowed" || !strings.Contains(e.text, "169.254.169.254") {
				t.Errorf("%s 没有拦住：%v", name, e)
			}
		}
		for _, ok := range []string{"data:image/png;base64,AAAA", "DATA:image/png;base64,AAAA", "/9j/4AAQSkZJRg==", "https://img.example.com/a.png?x=1", "http://10.0.0.8:9000/a"} {
			if e := c.checkMedia([]byte(fmt.Sprintf(f, ok))); e != nil {
				t.Errorf("%s 误拦了 %s：%s", name, ok, e.text)
			}
		}
	}
	// 各种绕法。
	for _, u := range []string{
		`file:///etc/passwd`, `file:/etc/passwd`, `HTTP://a.com/x`, `  http://a.com`, `\u0000http://a.com`, `ht\ntp://a.com`, `\u0068ttp://a.com`, `http:\/\/a.com`, `ftp://a.com`, `s3://bucket/x`,
		`http://img.example.com@evil.com/`, `http://evil.com\\@img.example.com/`, `http://img.example.com\\.evil.com/`, `http://img.example.com.evil.com/`, `http://img.example.com./x`, `http://img.example.com:80@evil.com`, `http://evil.com#@img.example.com`, `http://img.example.com%2eevil.com`, `http://img.example.com\t.evil.com`, `ftp://img.example.com/x`, `file://img.example.com/x`, `http:///evil.com`, `http://ⓘmg.example.com/`,
	} {
		if e := c.checkMedia([]byte(`{"image_url":{"url":"` + u + `"}}`)); e == nil {
			t.Errorf("没有拦住 %s", u)
		}
	}
	if closed.checkMedia([]byte(`{"image":"h`+strings.Repeat(`\n`, 9999)+`ttp://a.com"}`)) == nil {
		t.Error("协议名中间塞很多换行时没有拦住")
	}
	// 文字里有网址是正常的。
	for _, b := range []string{
		`{"messages":[{"role":"user","content":"https://example.com 讲了什么？"},{"content":[{"type":"text","text":"http://a.com"}]}]}`,
		`{"model":"x","input":["https://a.com","b"],"instructions":"https://a.com"}`,
		`{"query":"https://a.com","documents":["https://b.com",{"text":"https://c.com"}]}`,
		`{"tools":[{"function":{"parameters":{"$schema":"https://json-schema.org/x","properties":{"image_url":{"type":"string","default":"https://a.com"}}}}}],"response_format":{"json_schema":{"schema":{"$id":"https://a.com"}}}}`,
		`{"messages":[{"tool_calls":[{"function":{"name":"f","arguments":"{\"url\":\"https://a.com\"}"}}]},{"role":"tool","content":"https://a.com"}]}`,
		`{"metadata":{"from":"https://a.com"},"user":"https://id.corp/u1","temperature":1.5,"n":null,"stream":true,"x":[],"y":{},"note":"时间: 10:30","ratio":"16:9"}`,
		`[]`, `"http"`, `1`,
	} {
		if e := closed.checkMedia([]byte(b)); e != nil {
			t.Errorf("误拦：%s\n%s", b, e.text)
		}
	}
}

func FuzzCheckMedia(f *testing.F) {
	for _, s := range []string{`{"a":[{"b":"http://x"},1,true,null,"\""]}`, `[[],{},"x"]`, ` {"image_url" : "data:,"} `} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if !json.Valid(b) {
			return
		}
		m := &mediaCheck{b: b}
		if end := m.walk(0, ""); skipSpace(b, end) != len(b) {
			t.Fatalf("没有走完：%q 停在 %d", b, end)
		}
	})
}

// 经过网关：HTTP 返回 400，不发给引擎；WebSocket 用 1008 断开，拆成几片也一样。
func TestMediaThroughGateway(t *testing.T) {
	g := newRig(t)
	seen := make(chan string, 9)
	g.replica("dep", serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isUpgrade(r) {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			for {
				_, b, err := c.Read(r.Context())
				if err != nil {
					return
				}
				seen <- string(b)
				_ = c.Write(r.Context(), websocket.MessageText, []byte("ok"))
			}
		}
		seen <- r.URL.Path
		_, _ = w.Write([]byte(`{}`))
	})))
	body := `{"model":"svc","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"%s"}}]}]}`
	if c, b, _ := g.do("POST", "/v1/chat/completions", fmt.Sprintf(body, "http://10.0.0.1/x")); c != 400 || code(b) != "media_url_not_allowed" || !strings.Contains(b, "base64") {
		t.Fatal(c, b)
	}
	if len(seen) != 0 {
		t.Fatal("被拒绝的请求发给了引擎")
	}
	if c, b, _ := g.do("POST", "/v1/chat/completions", fmt.Sprintf(body, "data:image/png;base64,AA")); c != 200 {
		t.Fatal(c, b)
	}
	<-seen

	for _, parts := range []int{1, 3} {
		c, _, err := g.ws("?model=svc")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"hi"}`)); err != nil {
			t.Fatal(err)
		}
		if _, b, err := c.Read(t.Context()); err != nil || string(b) != "ok" || <-seen != `{"type":"hi"}` {
			t.Fatal(string(b), err)
		}
		msg := `{"type":"conversation.item.create","item":{"content":[{"type":"input_image","image_url":"http://10.0.0.1/x"}]}}`
		w, err := c.Writer(t.Context(), websocket.MessageText)
		if err != nil {
			t.Fatal(err)
		}
		for i := range parts {
			_, _ = w.Write([]byte(msg[i*len(msg)/parts : (i+1)*len(msg)/parts]))
		}
		_ = w.Close()
		if _, _, err := c.Read(t.Context()); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Errorf("%d 片：应以 1008 断开：%v", parts, err)
		}
		if len(seen) != 0 {
			t.Errorf("%d 片：被拒绝的消息发给了引擎：%s", parts, <-seen)
		}
	}
}

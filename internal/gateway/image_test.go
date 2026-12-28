// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/test/fake-engine/engine"
)

const (
	generations = "/v1/images/generations"
	edits       = "/v1/images/edits"
)

func imageForm(t *testing.T, fields ...[2]string) (string, opt) {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for _, f := range fields {
		if f[0] == "image" {
			p, _ := w.CreateFormFile("image", "a.png")
			_, _ = p.Write([]byte(f[1]))
			continue
		}
		_ = w.WriteField(f[0], f[1])
	}
	_ = w.Close()
	return b.String(), header("Content-Type", w.FormDataContentType())
}

func TestImages(t *testing.T) { // 2-I4
	g := newRig(t)
	g.engine("dep", engine.Config{})
	at := time.Now().Truncate(time.Minute).Add(70 * time.Second)
	g.p.limits.now = func() time.Time { return at.Add(time.Duration(g.clock.Load())) }
	k := g.snap.Keys[0]
	k.Ipm, k.Project = 10, "p"
	g.snap.Projects = []*pb.GwProject{{Name: "p", Ipm: 8}}
	g.p.Apply(g.snap)

	c, b, _ := g.do("POST", generations, `{"model":"svc","prompt":"https://a.com 的截图","n":3,"size":"512x512"}`)
	if c != 200 || strings.Count(b, `"b64_json"`) != 3 {
		t.Fatalf("%d %s", c, b)
	}
	if r := g.last(); r.Images != 3 || r.InputTokens+r.OutputTokens != 0 || r.Endpoint != generations {
		t.Errorf("%v", r)
	}
	form, ct := imageForm(t, [2]string{"model", "svc"}, [2]string{"image", "\x89PNG"}, [2]string{"prompt", "http://a.com"}, [2]string{"n", "2"}, [2]string{"url", "data:image/png;base64,AAAA"})
	if c, b, _ = g.do("POST", edits, form, ct); c != 200 || strings.Count(b, `"b64_json"`) != 2 || g.last().Images != 2 {
		t.Fatalf("%d %s %v", c, b, g.last())
	}
	// 引擎拒绝的不计张数，名额也退回：已用 5 张，上限 8，还能再要 3 张。
	k.Ipm = 0
	g.snap.Projects[0].Ipm = 16
	g.p.Apply(g.snap)
	if c, b, _ = g.do("POST", generations, `{"model":"svc","prompt":"x","n":11}`); c != 400 || g.last().Images != 0 {
		t.Fatalf("%d %s", c, b)
	}
	g.snap.Projects[0].Ipm = 8
	g.p.Apply(g.snap)
	if c, b, _ = g.do("POST", generations, `{"model":"svc","prompt":"x","n":4}`); c != 429 || code(b) != "rate_limit_exceeded" || !strings.Contains(b, "每分钟图片张数") {
		t.Fatalf("%d %s", c, b)
	}
	if c, b, _ = g.do("POST", generations, `{"model":"svc","prompt":"x","n":3}`); c != 200 {
		t.Fatalf("失败的请求应退回名额：%d %s", c, b)
	}
	if c, b := g.chat(); c != 200 {
		t.Errorf("图片张数用完不影响对话：%d %s", c, b)
	}
	if c, b, h := g.do("POST", generations, `{"model":"svc","prompt":"x","n":9}`); c != 429 || h.Get("Retry-After") != "" || !strings.Contains(b, "一次要生成 9 张") {
		t.Errorf("一次就超过上限时，重试没有用：%d %s", c, b)
	}
	g.clock.Store(int64(time.Minute))
	if c, b, _ = g.do("POST", generations, `{"model":"svc","prompt":"x"}`); c != 200 || g.last().Images != 1 {
		t.Errorf("下一分钟应恢复，不写 n 算 1 张：%d %s", c, b)
	}
	if n := g.p.limits.counters["project/p"].own; n.inflight != 0 {
		t.Errorf("在途数没有归还：%+v", n)
	}
}

func TestImageLimitShared(t *testing.T) { // 2-I4
	l := newLimiter()
	q := []quota{{subject: "key/a", ipm: 10}}
	take := counts{images: 3}
	if _, _, e := l.enter(t.Context(), q, take, fleet{all: 2}); e != nil {
		t.Fatal(e)
	}
	if _, _, e := l.enter(t.Context(), q, take, fleet{all: 2}); e == nil {
		t.Fatal("联系不上控制面时每个网关只有 5 张")
	}
	s := &pb.GatewayStats{}
	if !l.report(s) || s.Limits[0].Images != 3 || s.Limits[0].Requests+s.Limits[0].Inflight != 0 {
		t.Fatal(s)
	}
	l.receive(&pb.LimitShare{Seq: s.LimitsSeq, Others: []*pb.LimitCount{{Subject: "key/a", Minute: time.Now().Unix() / 60, Images: 5}}})
	if v, _, e := l.check(q, q, take, fleet{all: 2}, true, time.Now()); v != deny || e == nil {
		t.Fatal("3+5+3 超过 10")
	}
	if v, _, _ := l.check(q, q, counts{images: 2}, fleet{all: 2}, true, time.Now()); v == deny {
		t.Fatal("3+5+2 没有超过")
	}
}

func TestImageFormAddress(t *testing.T) { // 2-I4
	g := newRig(t)
	served := 0
	g.engine("dep", engine.Config{OnRequest: func(r *http.Request, _ []byte) {
		if r.URL.Path == edits {
			served++
		}
	}})
	g.p.Apply(g.snap)
	const inner = "http://10.0.0.1/x"
	for name, f := range map[string][2]string{
		"地址":          {"url", inner},
		"数组":          {"url[]", inner},
		"以后才有的字段":     {"mask_image", "  HTTP://10.0.0.1"},
		"内嵌的 JSON":    {"lora", `{"path":"` + inner + `"}`},
		"当成文件上传":      {"image", inner},
		"UTF-16 写的地址": {"url", "h\x00t\x00t\x00p\x00:\x00/\x00/\x00a\x00"},
		"前面塞很多空白":     {"url", strings.Repeat("\n", 100_000) + inner},
	} {
		form, ct := imageForm(t, [2]string{"model", "svc"}, [2]string{"prompt", "x"}, f)
		if c, b, _ := g.do("POST", edits, form, ct); c != 400 || code(b) != "media_url_not_allowed" {
			t.Errorf("%s 没有拦住：%d %s", name, c, b)
		}
	}
	// 网关和引擎可能读出不同字段名的写法。
	part := func(h, body string) string {
		return "--B\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nsvc\r\n--B\r\n" + h + "\r\n\r\n" + body + "\r\n--B--\r\n"
	}
	ct := header("Content-Type", "multipart/form-data; boundary=B")
	for name, h := range map[string]string{
		"两个 Content-Disposition": "Content-Disposition: form-data; name=\"prompt\"\r\nContent-Disposition: form-data; name=\"url\"",
		"带 * 的名字":                "Content-Disposition: form-data; name=\"prompt\"; name*=utf-8''url",
		"带 * 的文件名":               "Content-Disposition: form-data; name=\"url\"; filename*=utf-8''a.png",
		"重复的名字":                  "Content-Disposition: form-data; name=\"prompt\"; name=\"url\"",
		"没有 Content-Disposition": "X-A: b",
	} {
		if c, b, _ := g.do("POST", edits, part(h, inner), ct); c != 400 {
			t.Errorf("%s 没有拦住：%d %s", name, c, b)
		}
	}
	if c, b, _ := g.do("POST", edits, part("Content-Disposition: form-data; name=\"url\"", "x"), header("Content-Type", "multipart/form-data; boundary=B; charset=cp037")); c != 400 {
		t.Errorf("别的字符集没有拦住：%d %s", c, b)
	}
	if c, b, _ := g.do("POST", edits, part("Content-Disposition: form-data; name=\"url\"", strings.Repeat("x", maxFormText+1)), ct); c != 400 || !strings.Contains(b, "过长") {
		t.Errorf("%d %s", c, b)
	}
	if c, b, _ := g.do("POST", generations, fmt.Sprintf(`{"model":"svc","prompt":"x","image":%q}`, inner)); c != 400 || code(b) != "media_url_not_allowed" {
		t.Errorf("%d %s", c, b)
	}
	if served != 0 {
		t.Errorf("有 %d 个请求到了引擎", served)
	}
	// 正常的照样通过：大的内嵌图片、文件名里有 *、允许的域名。
	g.snap.MediaDomains = []string{"img.example.com"}
	g.p.Apply(g.snap)
	for name, body := range map[string]string{
		"内嵌图片":    part("Content-Disposition: form-data; name=\"url\"", "data:image/png;base64,"+strings.Repeat("A", 3<<20)),
		"文件名里有星号": part("Content-Disposition: form-data; name=\"image\"; filename=\"a*\\\"*.png\"\r\nContent-Type: image/png", "\x89PNG"),
		"名单里的域名":  part("Content-Disposition: form-data; name=\"url[]\"", "https://img.example.com/a.png"),
	} {
		if c, b, _ := g.do("POST", edits, body, ct); c != 200 {
			t.Errorf("%s：%d %s", name, c, b)
		}
	}
}

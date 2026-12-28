// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"io"
	"mime/multipart"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/yaibest/yaihub/internal/pb"
)

func rendered(t *testing.T, p *payload, deployment string) string {
	t.Helper()
	r, n := p.open(names{model: deployment})
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(b)) != n {
		t.Fatalf("长度应为 %d，实际 %d", n, len(b))
	}
	return string(b)
}

func TestParseJSON(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"其他字节不动", ` { "seed":12345678901234567890, "t":1.10,"model" : "svc" ,"x":{"model":"svc","a":["}",{"b":"\"]"}]},"n":null } `, ` { "seed":12345678901234567890, "t":1.10,"model" : "dep" ,"x":{"model":"svc","a":["}",{"b":"\"]"}]},"n":null } `},
		{"加上用量选项", `{"model":"svc","stream":true}`, `{"stream_options":{"include_usage":true},"model":"dep","stream":true}`},
		{"替换用量选项", `{"stream_options":{"include_usage":false,"continuous_usage_stats":true},"stream":true,"model":"svc"}`, `{"stream_options":{"include_usage":true},"stream":true,"model":"dep"}`},
		{"用量选项为空", `{"stream_options":null,"stream":true,"model":"svc"}`, `{"stream_options":{"include_usage":true},"stream":true,"model":"dep"}`},
		{"调用方已要求", `{"stream_options":{"include_usage":true},"stream":true,"model":"svc"}`, `{"stream_options":{"include_usage":true},"stream":true,"model":"dep"}`},
		{"重复和转义的字段名都改写", `{"model":"a","mod\u0065l":"svc"}`, `{"model":"dep","mod\u0065l":"dep"}`},
	} {
		p, err := parseJSON([]byte(c.in), true)
		if err != nil {
			t.Errorf("%s：%v", c.name, err)
			continue
		}
		if p.model != "svc" {
			t.Errorf("%s：服务名 %q", c.name, p.model)
		}
		if got := rendered(t, p, "dep"); got != c.want {
			t.Errorf("%s：\n%s\n应为\n%s", c.name, got, c.want)
		}
	}
	for _, in := range []string{``, `[]`, `"x"`, `{}`, `{"model":1}`, `{"model":""}`, `{"model":"a"`, `{"model":null}`} {
		if _, err := parseJSON([]byte(in), true); err == nil {
			t.Errorf("%q 应该报错", in)
		}
	}
	p, _ := parseJSON([]byte(`{"model":"s","stream":true}`), false)
	if p.addedUsage {
		t.Error("不支持用量选项的接口不应改写")
	}
}

// 引擎把 1、"true"、"yes" 也当成流式（vLLM v0.35.0 实测）。网关认不出来，就不会要求返回用量，token 限流和用量统计都会漏掉。
func TestLooseStream(t *testing.T) {
	for _, v := range []string{`1`, `1.0`, `"1"`, `"true"`, `"TRUE"`, `"yes"`, `"on"`, `"t"`, `"y"`} {
		p, err := parseJSON([]byte(`{"model":"svc","stream":`+v+`}`), true)
		if err != nil || !p.stream {
			t.Errorf("%s 应该算流式：%v", v, err)
			continue
		}
		if got := rendered(t, p, "dep"); got != `{"stream_options":{"include_usage":true},"model":"dep","stream":true}` {
			t.Errorf("%s：%s", v, got)
		}
	}
	for _, v := range []string{`false`, `null`, `0`, `0.0`, `"0"`, `"False"`, `"no"`, `"off"`, `"f"`, `"n"`} {
		in := `{"model":"dep","stream":` + v + `}`
		p, err := parseJSON([]byte(in), true)
		if err != nil || p.stream || rendered(t, p, "dep") != in {
			t.Errorf("%s 不该算流式，也不该改写：%v", v, err)
		}
	}
	for _, v := range []string{`2`, `"x"`, `""`, `[]`, `{}`, `1e0`, `"\u0074rue"`} {
		if _, err := parseJSON([]byte(`{"model":"svc","stream":`+v+`}`), true); err == nil {
			t.Errorf("%s 看不懂，应该报错，不能当成非流式放过去", v)
		}
	}
	for v, want := range map[string]bool{"true": true, "1": true, "yes": true, "on": true, "false": false, "": false} {
		in, boundary := form(t, [][2]string{{"model", "svc"}, {"stream", v}}, nil)
		p, err := parseForm(strings.NewReader(in), boundary, t.TempDir(), new(config).checkField)
		if err != nil || p.stream != want {
			t.Errorf("表单里的 %q：%v", v, err)
		}
	}
}

func FuzzParseJSON(f *testing.F) {
	for _, s := range []string{`{"model":"a","x":[1,{"y":"\\"}],"stream":true}`, `{"a":tru`, `{"a" : -1.5e3 , "model":"b"}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		p, err := parseJSON(b, true)
		if err != nil {
			return
		}
		again, err := parseJSON([]byte(rendered(t, p, "dep")), true)
		if err != nil || again.model != "dep" || again.stream != p.stream || again.addedUsage {
			t.Fatalf("改写后解析不一致：%v %+v", err, again)
		}
	})
}

func form(t *testing.T, fields [][2]string, file []byte) (string, string) {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for _, f := range fields {
		if f[0] == "file" {
			p, _ := w.CreateFormFile("file", f[1])
			_, _ = p.Write(file)
			continue
		}
		_ = w.WriteField(f[0], f[1])
	}
	_ = w.Close()
	return b.String(), w.Boundary()
}

func TestParseForm(t *testing.T) {
	small, big := []byte("RIFF\r\n--x"), bytes.Repeat([]byte("0123456789abcdef"), 200_000) // 3.2 MB，会转到临时文件
	for _, file := range [][]byte{small, big} {
		in, boundary := form(t, [][2]string{{"language", "zh"}, {"file", "a.wav"}, {"model", "svc"}, {"stream", "true"}}, file)
		want, _ := form(t, [][2]string{{"language", "zh"}, {"file", "a.wav"}, {"model", "deployment-1"}, {"stream", "true"}}, file)
		p, err := parseForm(strings.NewReader(in), boundary, t.TempDir(), new(config).checkField)
		if err != nil {
			t.Fatal(err)
		}
		if p.model != "svc" || !p.stream {
			t.Errorf("%+v", p)
		}
		got, _, _ := strings.Cut(want, "\r\n") // 两次生成的分隔符不同
		for range 2 {                          // 重试时要能再读一遍
			if rendered(t, p, "deployment-1") != strings.ReplaceAll(want, got, "--"+boundary) {
				t.Error("改写后的表单不一致")
			}
		}
		p.close()
	}
	for _, fs := range [][][2]string{{{"file", "a"}}, {{"model", "a"}, {"model", "b"}}} {
		in, boundary := form(t, fs, small)
		if _, err := parseForm(strings.NewReader(in), boundary, t.TempDir(), new(config).checkField); err == nil {
			t.Error("应该报错")
		}
	}
}

const (
	evHead  = `data: {"id":"1","choices":[{"index":0,"delta":{"content":"hi \"usage\":{ 你好"},"finish_reason":null}]}` + "\n\n"
	evNull  = `data: {"id":"1","choices":[{"index":0,"delta":{"content":"x"}}],"usage":null}` + "\n\n"
	evUsage = `data: {"id":"1","choices":[],"usage":{"prompt_tokens":31,"total_tokens":34,"completion_tokens":3}}` + "\n\n"
	evDone  = "data: [DONE]\n\n"
)

// 无论数据怎么切分，结果都只少了用量块。
func TestSSEFilter(t *testing.T) {
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
	for _, in := range []string{evHead + ": keep-alive\n\n" + evNull + evUsage + evDone, evUsage + evDone + "data: 没有结尾", crlf(evHead + evUsage + evDone)} {
		usage := evUsage
		if strings.Contains(in, "\r") {
			usage = crlf(evUsage)
		}
		for _, strip := range []bool{true, false} {
			want := in
			if strip {
				want = strings.Replace(in, usage, "", 1)
			}
			for size := 1; size <= len(in); size++ {
				f := sseFilter{strip: strip}
				var out bytes.Buffer
				for b := []byte(in); len(b) > 0; {
					n := min(size, len(b))
					chunk := bytes.Clone(b[:n])
					out.Write(f.feed(chunk))
					for i := range chunk {
						chunk[i] = '#' // 缓冲区会被复用
					}
					b = b[n:]
				}
				out.Write(f.rest())
				if out.String() != want {
					t.Fatalf("strip=%v size=%d：\n%q\n应为\n%q", strip, size, out.String(), want)
				}
				if f.tokens != (tokens{in: 31, out: 3}) {
					t.Fatalf("size=%d：%+v", size, f.tokens)
				}
			}
		}
	}
}

func TestSSEFilterFormats(t *testing.T) {
	for in, want := range map[string]tokens{
		`{"type":"response.completed","response":{"usage":{"input_tokens":5,"output_tokens":7}}}`: {in: 5, out: 7},
		`{"type":"message_start","message":{"usage":{"input_tokens":9,"output_tokens":1}}}`:       {in: 9, out: 1},
	} {
		f := sseFilter{}
		f.feed([]byte("event: x\ndata: " + in + "\n\n"))
		if f.tokens != want {
			t.Errorf("%s：%+v", in, f.tokens)
		}
	}
	f := sseFilter{strip: true}
	big := []byte("data: " + strings.Repeat("x", maxEvent+1))
	if got := f.feed(big); !bytes.Equal(got, big) || !f.raw {
		t.Error("过长的事件应原样转发")
	}
}

func TestEdges(t *testing.T) {
	var e edges
	e.write([]byte(`{"data":"\"usage\":{\"prompt_tokens\":999}`))
	for range 100 {
		e.write(bytes.Repeat([]byte("0.123,"), 5000))
	}
	e.write([]byte(`","usage": {"prompt_tokens":12,"total_tokens":12}, "x":{}}`))
	if got := e.tokens(); got != (tokens{in: 12}) {
		t.Fatalf("%+v", got)
	}
	var small edges
	small.write([]byte(`{"usage":null}`))
	if small.tokens() != (tokens{}) {
		t.Fatal("没有用量")
	}
}

func TestRecorder(t *testing.T) {
	dir := t.TempDir()
	r, err := newRecorder(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := range batchSize + 1 {
		r.add(&pb.RequestRecord{UnixMs: int64(i)})
	}
	r.flush(false)
	if len(r.records) != 1 {
		t.Fatalf("不满一批的应再等等，剩 %d", len(r.records))
	}
	r.flush(true)
	// 重启后从磁盘恢复，批次号不变。
	r2, err := newRecorder(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, b := r2.next(), r2.next()
	if a == nil || b == nil || len(a.Records) != batchSize || len(b.Records) != 1 || r2.next() != nil {
		t.Fatal("应恢复两批")
	}
	r2.connected(true) // 重连后重发未确认的
	if c := r2.next(); !proto.Equal(a, c) {
		t.Fatal("重发的内容应相同")
	}
	r2.ack(&pb.UsageAck{BatchId: a.BatchId})
	r2.ack(&pb.UsageAck{BatchId: b.BatchId})
	if r3, _ := newRecorder(dir); r3.next() != nil {
		t.Fatal("确认后应删除")
	}
}

// 控制面没存下来的批次不会有确认，过一会儿要再发一次。以前只有重新连接才重发，没确认的攒满 16 批，用量就再也报不上去。
func TestUnackedUsageIsResent(t *testing.T) {
	r, err := newRecorder(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r.now = func() time.Time { return now }
	r.connected(true)
	for range maxUnacked + 1 {
		r.add(&pb.RequestRecord{KeyId: "k"})
		r.flush(true)
	}
	sent := map[string]bool{}
	for b := r.next(); b != nil; b = r.next() {
		sent[b.BatchId] = true
	}
	if len(sent) != maxUnacked {
		t.Fatalf("一次最多发 %d 批没确认的，实际 %d", maxUnacked, len(sent))
	}
	now = now.Add(resendAfter - time.Second)
	if r.next() != nil {
		t.Fatal("还在等确认，不该重发")
	}
	now = now.Add(2 * time.Second)
	for range maxUnacked {
		if b := r.next(); b == nil || !sent[b.BatchId] {
			t.Fatalf("没有重发没确认的批次：%v", b)
		} else {
			r.ack(&pb.UsageAck{BatchId: b.BatchId})
		}
	}
	if b := r.next(); b == nil || sent[b.BatchId] {
		t.Fatalf("前面的确认后，应该轮到最后一批：%v", b)
	}
}

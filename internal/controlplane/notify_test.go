// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
)

// inbox 是接收推送和日志的 HTTP 服务，记下每个请求，按 reply 的回答应答。
type inbox struct {
	*httptest.Server
	mu    sync.Mutex
	got   []request
	reply func(path string, body []byte) (int, string)
}

type request struct {
	path, query string
	head        http.Header
	body        []byte
}

func newInbox(t testing.TB) *inbox {
	b := &inbox{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		defer b.mu.Unlock()
		code, text := 200, `{"errcode":0,"code":0}`
		if b.reply != nil {
			code, text = b.reply(r.URL.Path, body)
		}
		b.got = append(b.got, request{r.URL.Path, r.URL.RawQuery, r.Header.Clone(), body})
		w.WriteHeader(code)
		_, _ = io.WriteString(w, text)
	}))
	t.Cleanup(b.Close)
	return b
}

func (b *inbox) at(path string) (out []request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.got {
		if strings.HasPrefix(r.path, path) {
			out = append(out, r)
		}
	}
	return out
}

func (b *inbox) set(fn func(string, []byte) (int, string)) {
	b.mu.Lock()
	b.reply = fn
	b.mu.Unlock()
}

func TestRobotMessages(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_123)
	sign := func(key, msg string) string {
		m := hmac.New(sha256.New, []byte(key))
		m.Write([]byte(msg))
		return base64.StdEncoding.EncodeToString(m.Sum(nil))
	}
	target, body := robotMessage(api.ChannelDingtalk, "https://oapi.test/robot/send?access_token=t", "SEC1", "hi <@all>", now)
	req := httptest.NewRequest("POST", target, nil)
	if q := req.URL.Query(); q.Get("timestamp") != "1700000000123" || q.Get("sign") != sign("SEC1", "1700000000123\nSEC1") || q.Get("access_token") != "t" {
		t.Errorf("钉钉加签不对：%s", target)
	}
	if b, _ := json.Marshal(body); !strings.Contains(string(b), `"msgtype":"text"`) || strings.Contains(string(b), `\u003c`) {
		t.Errorf("钉钉的内容不对：%s", b)
	}
	target, body = robotMessage(api.ChannelFeishu, "https://open.test/hook/x", "SEC2", "hi", now)
	m := body.(map[string]any)
	if target != "https://open.test/hook/x" || m["timestamp"] != "1700000000" || m["sign"] != sign("1700000000\nSEC2", "") || m["msg_type"] != "text" {
		t.Errorf("飞书的内容不对：%s %v", target, m)
	}
	_, body = robotMessage(api.ChannelWecom, "https://qyapi.test/send?key=k", "", "hi", now)
	if b, _ := json.Marshal(body); string(b) != `{"msgtype":"text","text":{"content":"hi"}}` {
		t.Errorf("企业微信的内容不对：%s", b)
	}
}

func TestComposeIsBounded(t *testing.T) {
	s := &Server{cfg: Config{PublicURL: "https://yaihub.test"}}
	var es []event
	for i := range 20 {
		es = append(es, event{Time: time.Now(), Level: api.LevelWarn, Object: fmt.Sprintf("deployment/d%d", i), Message: strings.Repeat("很长的说明", 30)})
	}
	es[3].Level = api.LevelCritical
	title, body := s.compose(es, 1800)
	if title != "【yaihub 紧急】deployment/d3 等 20 条" || len(title)+len(body) > 2048 || !strings.Contains(body, "见控制台") || !strings.Contains(body, "https://yaihub.test") {
		t.Fatalf("%s %d 字节\n%s", title, len(body), body)
	}
	es = es[:1]
	es[0].Message = strings.Repeat("长", 5000)
	if _, body = s.compose(es, 1800); len(body) > 2000 || !strings.HasPrefix(strings.TrimSpace(body), time.Now().Format("01-02")) {
		t.Fatalf("单条过长时没有截断：%d", len(body))
	}
	if cut("一二三", 4) != "一…" {
		t.Fatal("截断切开了字符")
	}
}

// mailbox 是一个 SMTP 服务器，要求 STARTTLS 和登录。
type mailbox struct {
	addr string
	mu   sync.Mutex
	mail []string
	to   []string
	auth string
}

func newMailbox(t testing.TB, tc *tls.Config, advertise string) *mailbox {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	m := &mailbox{addr: ln.Addr().String()}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go m.serve(conn, tc, advertise)
		}
	}()
	return m
}

func (m *mailbox) serve(conn net.Conn, tc *tls.Config, auth string) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	say := func(s string) { _, _ = io.WriteString(conn, s+"\r\n") }
	line := func() string { l, _ := r.ReadString('\n'); return strings.TrimRight(l, "\r\n") }
	secure := false
	say("220 hi")
	for {
		l := line()
		switch cmd, arg, _ := strings.Cut(l, " "); strings.ToUpper(cmd) {
		case "EHLO":
			if secure {
				say("250-hi\r\n250 AUTH " + auth)
			} else if tc != nil {
				say("250-hi\r\n250 STARTTLS")
			} else {
				say("250 hi")
			}
		case "STARTTLS":
			say("220 go")
			conn = tls.Server(conn, tc)
			r, secure = bufio.NewReader(conn), true
		case "AUTH":
			m.mu.Lock()
			m.auth = arg
			m.mu.Unlock()
			if arg == "LOGIN" {
				say("334 VXNlcm5hbWU6")
				u := line()
				say("334 UGFzc3dvcmQ6")
				p := line()
				m.mu.Lock()
				m.auth += " " + u + " " + p
				m.mu.Unlock()
			}
			say("235 ok")
		case "RCPT":
			m.mu.Lock()
			m.to = append(m.to, arg)
			m.mu.Unlock()
			say("250 ok")
		case "DATA":
			say("354 go")
			var b strings.Builder
			for l := line(); l != "."; l = line() {
				b.WriteString(l + "\r\n")
			}
			m.mu.Lock()
			m.mail = append(m.mail, b.String())
			m.mu.Unlock()
			say("250 ok")
		case "QUIT":
			say("221 bye")
			return
		case "":
			return
		default:
			say("250 ok")
		}
	}
}

func TestSendMail(t *testing.T) {
	d := newDirectory(t) // 借用它的证书
	pool := d.tc.Clone()
	pool.Certificates = nil
	pool.RootCAs = poolOf(d)
	for _, method := range []string{"PLAIN LOGIN", "LOGIN"} {
		m := newMailbox(t, d.tc, method)
		e := &api.EmailSettings{Server: m.addr, Username: "bot", From: "yaihub <bot@example.com>", To: []string{"a@example.com", "值班 <b@example.com>"}}
		if err := sendMail(context.Background(), e, "mail-password", pool.Clone(), "【yaihub 警告】节点 gpu-01\r\nBcc: evil@example.com", "正文\n第二行"); err != nil {
			t.Fatal(err)
		}
		msg, err := mail.ReadMessage(strings.NewReader(m.mail[0]))
		if err != nil {
			t.Fatal(err)
		}
		subject, _ := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
		body, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, msg.Body))
		if !strings.HasPrefix(subject, "【yaihub 警告】节点 gpu-01") || msg.Header.Get("Bcc") != "" || string(body) != "正文\n第二行" || len(m.to) != 2 {
			t.Errorf("邮件不对：%q %q %v", subject, body, m.to)
		}
		if !strings.HasPrefix(m.auth, strings.Fields(method)[0]) {
			t.Errorf("登录方式不对：%s", m.auth)
		}
	}
	// 不支持加密的服务器：一个字节的密码都不发。
	m := newMailbox(t, nil, "PLAIN")
	if err := sendMail(context.Background(), &api.EmailSettings{Server: m.addr, Username: "bot", From: "a@b.c", To: []string{"a@b.c"}}, "mail-password", pool.Clone(), "x", "y"); err == nil || !strings.Contains(err.Error(), "STARTTLS") || m.auth != "" {
		t.Errorf("没有加密也发送了：%v %q", err, m.auth)
	}
}

func TestChannelsDeliverAndRetry(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	b := newInbox(t)
	a := c.admin
	a.ok("POST", "/projects", api.ProjectInput{Name: "asr"}, nil)
	for name, v := range map[string]string{"wecom": b.URL + "/wecom?key=robot-key-1", "ding": b.URL + "/ding?access_token=robot-key-2", "feishu": b.URL + "/feishu/robot-key-3", "sign": "SEC-robot-sign"} {
		a.ok("PUT", "/secrets/"+name, api.SecretInput{Type: api.SecretOpaque, Value: v}, nil)
	}
	c.settings(func(g *api.GlobalSettings) {
		g.Channels = []api.Channel{{Name: "企业微信", Type: api.ChannelWecom, UrlSecret: "wecom", MinLevel: api.LevelWarn}, {Name: "钉钉", Type: api.ChannelDingtalk, UrlSecret: "ding", SignSecret: "sign", MinLevel: api.LevelSerious},
			{Name: "飞书", Type: api.ChannelFeishu, UrlSecret: "feishu", SignSecret: "sign", Projects: []string{"asr"}}}
	})
	a.fails(http.StatusConflict, "DELETE", "/secrets/wecom", nil)
	a.fails(http.StatusConflict, "DELETE", "/projects/asr", nil)

	// 第一次失败（业务错误码），之后成功。
	var fails int
	b.set(func(path string, _ []byte) (int, string) {
		if path == "/wecom" && fails == 0 {
			fails++
			return 200, `{"errcode":45009,"errmsg":"api freq out of limit"}`
		}
		return 200, `{"errcode":0,"code":0,"msg":"success"}`
	})
	ctx := context.Background()
	c.s.emit(ctx, api.LevelInfo, "node/gpu-01", "Quiet", "不够级别")
	c.s.emit(ctx, api.LevelWarn, "node/gpu-01", "Warned", "磁盘快满了")
	c.s.emit(ctx, api.LevelSerious, "project/asr", "Bad", "要处理")
	status := func(name string) (d api.DeliveryStatus) {
		var ds []api.DeliveryStatus
		a.ok("GET", "/settings/deliveries", nil, &ds)
		for _, x := range ds {
			if x.Name == name {
				d = x
			}
		}
		return d
	}
	eventually(t, 10*time.Second, "钉钉和飞书送达", func() bool { return len(b.at("/ding")) == 1 && len(b.at("/feishu")) == 1 })
	eventually(t, 10*time.Second, "企业微信第一次失败并记下原因", func() bool {
		s := status("企业微信")
		return s.Pending == 2 && strings.Contains(s.LastError, "45009")
	})
	if x := string(b.at("/ding")[0].body); strings.Contains(x, "磁盘") || !strings.Contains(x, "要处理") || !strings.Contains(b.at("/ding")[0].query, "sign=") {
		t.Errorf("钉钉收到的不对：%s", x)
	}
	if x := string(b.at("/feishu")[0].body); strings.Contains(x, "磁盘") || !strings.Contains(x, "要处理") {
		t.Errorf("飞书应只收到 asr 项目的：%s", x)
	}
	if _, err := c.s.db.Exec(ctx, `UPDATE deliveries SET next_at=now() WHERE NOT done`); err != nil { // 不等 10 秒
		t.Fatal(err)
	}
	eventually(t, 15*time.Second, "重试后送达", func() bool { return len(b.at("/wecom")) == 2 && status("企业微信").Pending == 0 })
	if x := string(b.at("/wecom")[1].body); !strings.Contains(x, "磁盘快满了") || !strings.Contains(x, "要处理") || strings.Contains(x, "不够级别") {
		t.Errorf("一批应合并成一条：%s", x)
	}

	// 一直失败：最多 10 次，然后算失败，不再占着。
	b.set(func(string, []byte) (int, string) { return 500, "" })
	c.s.emit(ctx, api.LevelCritical, "node/gpu-01", "Worse", "坏了")
	if _, err := c.s.db.Exec(ctx, `UPDATE deliveries SET attempts=9 WHERE NOT done`); err != nil {
		t.Fatal(err)
	}
	eventually(t, 15*time.Second, "放弃", func() bool { return status("企业微信").Failed == 1 && status("钉钉").Failed == 1 })
	if e := status("企业微信").LastError; e != "对方返回 HTTP 500" {
		t.Errorf("错误里不该有地址：%s", e)
	}
	// 测试按钮：成功、失败、连不上都如实说，不露出地址。
	var rs []api.CheckResult
	a.ok("POST", "/settings/test", api.SettingTest{Target: api.SettingTestTargetChannel, Name: "钉钉"}, &rs)
	if len(rs) != 1 || rs[0].Ok {
		t.Errorf("应该失败：%+v", rs)
	}
	b.Close()
	if a.ok("POST", "/settings/test", api.SettingTest{Target: api.SettingTestTargetChannel, Name: "飞书"}, &rs); rs[0].Ok || strings.Contains(rs[0].Message, "robot-key") {
		t.Errorf("连不上时：%+v", rs)
	}
	c.noLeaks("robot-key-1", "robot-key-2", "robot-key-3", "SEC-robot-sign")
}

func TestLogSinks(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	b := newInbox(t)
	a := c.admin
	a.ok("PUT", "/secrets/loki", api.SecretInput{Type: api.SecretOpaque, Value: "Basic loki-password"}, nil)
	syslog, lines := newSyslog(t)
	c.settings(func(g *api.GlobalSettings) {
		g.LogSinks = []api.LogSink{{Name: "loki", Type: api.SinkLoki, Address: b.URL, Events: true, Audit: true, HeaderSecret: "loki", Tenant: "t1"},
			{Name: "otlp", Type: api.SinkOtlp, Address: b.URL + "/", Audit: true, Requests: true}, {Name: "syslog", Type: api.SinkSyslog, Address: "tcp://" + syslog, Events: true}}
	})
	ctx := context.Background()
	pending := func(name string) (d api.DeliveryStatus) {
		var ds []api.DeliveryStatus
		a.ok("GET", "/settings/deliveries", nil, &ds)
		for _, x := range ds {
			if x.Name == name {
				d = x
			}
		}
		return d
	}
	// 外送停机：记录攒着；恢复后从断点接着送；对方拒收的那一条单独跳过，别的照送。
	down := true
	b.set(func(_ string, body []byte) (int, string) {
		switch {
		case down:
			return 503, ""
		case strings.Contains(string(body), "poison"):
			return 400, "entry too far behind"
		}
		return 200, "{}"
	})
	// 等第一轮定下起点。
	eventually(t, 10*time.Second, "起点", func() bool {
		var n int
		_ = c.s.db.QueryRow(ctx, `SELECT count(*) FROM ship_cursors`).Scan(&n)
		return n == 5
	})
	a.ok("PUT", "/secrets/extra", api.SecretInput{Type: api.SecretOpaque, Value: "extra-secret-value"}, nil)
	for i := range 5 {
		msg := "record-" + strconv.Itoa(i)
		if i == 2 {
			msg = "poison"
		}
		c.s.emit(ctx, api.LevelWarn, "node/gpu-01", "Test", msg)
	}
	eventually(t, 15*time.Second, "停机时记下错误", func() bool { d := pending("loki"); return d.Pending >= 5 && d.LastError == "对方返回 HTTP 503" })
	b.mu.Lock()
	down = false
	b.got = nil
	b.mu.Unlock()
	received := func(path string) string {
		var s strings.Builder
		for _, r := range b.at(path) {
			if !strings.Contains(string(r.body), "poison") {
				s.Write(r.body)
			}
		}
		return s.String()
	}
	eventually(t, 40*time.Second, "恢复后补送", func() bool {
		x := received("/loki")
		return strings.Contains(x, "record-0") && strings.Contains(x, "record-1") && strings.Contains(x, "record-3") && strings.Contains(x, "record-4")
	})
	eventually(t, 10*time.Second, "跳过的条数", func() bool { return pending("loki").Failed == 1 })
	r := b.at("/loki")[0]
	if r.path != "/loki/api/v1/push" || r.head.Get("Authorization") != "Basic loki-password" || r.head.Get("X-Scope-OrgID") != "t1" {
		t.Errorf("Loki 的请求不对：%+v", r)
	}
	var push struct {
		Streams []struct {
			Stream map[string]string
			Values [][2]string
		}
	}
	if err := json.Unmarshal(b.at("/loki")[0].body, &push); err != nil || push.Streams[0].Stream["job"] != "yaihub" || len(push.Streams[0].Values[0][0]) != 19 {
		t.Errorf("Loki 的内容不对：%v %+v", err, push)
	}
	eventually(t, 40*time.Second, "审计日志送到 OTLP", func() bool { return strings.Contains(received("/v1/logs"), "secret/extra") })
	if _, err := c.s.saveUsage(ctx, "gw-9", &pb.UsageBatch{BatchId: "ship", Requests: []*pb.RequestLog{{UnixMs: time.Now().UnixMilli(), Id: "req-shipped", Status: 502, Code: "replica_unreachable", Stage: "connect"}}}); err != nil { // 2-K2
		t.Fatal(err)
	}
	eventually(t, 40*time.Second, "请求记录送到 OTLP", func() bool {
		x := received("/v1/logs")
		return strings.Contains(x, "req-shipped") && strings.Contains(x, "gw-9") && strings.Contains(x, `"stringValue":"request"`)
	})
	if x := received("/v1/logs"); !strings.Contains(x, `"service.name"`) || strings.Contains(x, "record-0") {
		t.Errorf("OTLP 的内容不对：%s", x)
	}
	eventually(t, 10*time.Second, "syslog 收齐", func() bool { return len(lines()) >= 5 })
	for i, l := range lines() {
		if !strings.HasPrefix(l, "<13") || !strings.Contains(l, " yaihub - event - {") {
			t.Errorf("syslog 第 %d 条格式不对：%s", i, l)
		}
	}
	var rs []api.CheckResult
	if a.ok("POST", "/settings/test", api.SettingTest{Target: api.SettingTestTargetLogSink, Name: "syslog"}, &rs); len(rs) != 1 || !rs[0].Ok {
		t.Errorf("测试外送：%+v", rs)
	}
	if x := received("/"); strings.Contains(x, "extra-secret-value") {
		t.Error("外送的日志里有凭据明文")
	}
	c.noLeaks("loki-password")
}

// newSyslog 按 RFC 6587 的长度前缀分帧接收。
func newSyslog(t testing.TB) (string, func() []string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var got []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				r := bufio.NewReader(conn)
				for {
					h, err := r.ReadString(' ')
					if err != nil {
						return
					}
					n, err := strconv.Atoi(strings.TrimSpace(h))
					if err != nil {
						return
					}
					b := make([]byte, n)
					if _, err := io.ReadFull(r, b); err != nil {
						return
					}
					mu.Lock()
					got = append(got, string(b))
					mu.Unlock()
				}
			}()
		}
	}()
	return ln.Addr().String(), func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), got...) }
}

func TestSyslogTLSAndFailure(t *testing.T) {
	d := newDirectory(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", d.tc)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	got := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		b, _ := io.ReadAll(conn)
		got <- string(b)
		_ = conn.Close()
	}()
	row := event{ID: 1, Time: time.Now(), Level: api.LevelCritical, Object: "node/x", Message: "坏了\n第二行"}.shipped()
	if err := shipSyslog(context.Background(), "tls://"+ln.Addr().String(), &tls.Config{RootCAs: poolOf(d)}, []shipped{row}); err != nil {
		t.Fatal(err)
	}
	x := <-got
	n, body, _ := strings.Cut(x, " ")
	if l, _ := strconv.Atoi(n); l != len(body) || !strings.HasPrefix(body, "<130>1 ") || strings.Contains(body, "\n") {
		t.Errorf("内容不对：%s", x)
	}
	if err := shipSyslog(context.Background(), "tls://"+ln.Addr().String(), &tls.Config{}, []shipped{row}); err == nil {
		t.Error("证书不受信任也发送了")
	}
	if err := shipSyslog(context.Background(), "tcp://127.0.0.1:1", nil, []shipped{row}); err == nil {
		t.Error("连不上应报错")
	}
}

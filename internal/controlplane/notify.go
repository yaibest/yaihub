// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/wire"
)

const deliveryTries = 10

// channelPace 是各种渠道一次最多合并几条、两次之间至少隔多久。
// 企业微信和钉钉的机器人每分钟最多 20 条，超过会被停用一段时间。
var channelPace = map[api.ChannelType]struct {
	batch int
	gap   time.Duration
}{
	api.ChannelWebhook: {1, 0}, api.ChannelWecom: {20, 4 * time.Second}, api.ChannelDingtalk: {20, 4 * time.Second}, api.ChannelFeishu: {20, 4 * time.Second}, api.ChannelEmail: {50, 30 * time.Second},
}

// ---------- 设置 ----------

func checkNamed(what, name string, seen map[string]bool) error {
	if strings.TrimSpace(name) == "" || len(name) > 64 {
		return invalid("%s要有名字，最长 64 个字符", what)
	}
	if seen[name] {
		return invalid("%s的名字 %s 重复了", what, name)
	}
	seen[name] = true
	return nil
}

func httpURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https")
}

func checkChannels(ctx context.Context, q store.Querier, cs []api.Channel) error {
	seen := map[string]bool{}
	for _, c := range cs {
		if err := checkNamed("推送渠道", c.Name, seen); err != nil {
			return err
		}
		if !c.Type.Valid() {
			return invalid("推送渠道 %s 的类型应为 webhook、wecom、dingtalk、feishu 或 email", c.Name)
		}
		if c.MinLevel != "" && !c.MinLevel.Valid() {
			return invalid("推送渠道 %s 的 minLevel 不合法：%q", c.Name, c.MinLevel)
		}
		switch c.Type {
		case api.ChannelWebhook:
			if !httpURL(c.Url) {
				return invalid("推送渠道 %s 的地址不合法", c.Name)
			}
		case api.ChannelEmail:
			e := c.Email
			if h, p, err := net.SplitHostPort(e.Server); err != nil || h == "" || p == "" {
				return invalid("推送渠道 %s 的邮件服务器应为“主机:端口”", c.Name)
			}
			if len(e.To) == 0 {
				return invalid("推送渠道 %s 没有收件人", c.Name)
			}
			for _, a := range append([]string{e.From}, e.To...) {
				if _, err := mail.ParseAddress(a); err != nil {
					return invalid("邮件地址不合法：%q", a)
				}
			}
			if (e.Username == "") != (e.PasswordSecret == "") {
				return invalid("邮件服务器的用户名和密码要一起填写")
			}
		default:
			if c.UrlSecret == "" {
				return invalid("推送渠道 %s 要填写机器人地址所在的凭据", c.Name)
			}
			if c.Url != "" {
				return invalid("机器人的地址里带有密钥，请存成凭据，再用 urlSecret 引用")
			}
		}
		for _, ref := range []string{c.HeaderSecret, c.UrlSecret, c.SignSecret, c.Email.PasswordSecret} {
			if err := checkSecret(ctx, q, ref, ""); err != nil {
				return err
			}
		}
		if err := checkNames(ctx, q, "项目", "projects", c.Projects); err != nil {
			return err
		}
	}
	return nil
}

// settingSecrets 列出全局设置引用的凭据。
func settingSecrets(g *api.GlobalSettings) []string {
	out := append(secretRefs(g.Env), g.Identity.Oidc.ClientSecret, g.Identity.Ldap.BindSecret, g.Backup.AccessSecret, g.Tracing.HeaderSecret)
	for _, c := range g.Channels {
		out = append(out, c.HeaderSecret, c.UrlSecret, c.SignSecret, c.Email.PasswordSecret)
	}
	for _, x := range g.LogSinks {
		out = append(out, x.HeaderSecret)
	}
	return out
}

// ---------- 登记 ----------

// wants 判断渠道要不要这个事件。
func wants(c *api.Channel, e *event) bool {
	need := c.MinLevel
	if need == "" {
		need = api.LevelWarn
	}
	return levelRank[e.Level] >= levelRank[need] && (len(c.Projects) == 0 || slices.Contains(c.Projects, e.Project))
}

// enqueue 给每个要这个事件的渠道登记一次推送。
func (s *Server) enqueue(ctx context.Context, e *event) {
	g := s.globalSettings()
	for i := range g.Channels {
		if c := &g.Channels[i]; wants(c, e) {
			if _, err := s.db.Exec(ctx, `INSERT INTO deliveries (event_id, channel) VALUES ($1,$2)`, e.ID, c.Name); err != nil {
				slog.Error("登记事件推送失败", "channel", c.Name, "err", err)
			}
		}
	}
}

// ---------- 推送 ----------

type delivery struct {
	event
	Delivery int64  `db:"delivery"`
	Channel  string `db:"channel"`
	Attempts int    `db:"attempts"`
}

// notifyLoop 推送事件，失败时按 10 秒起步的间隔翻倍重试，最多 10 次。
func (s *Server) notifyLoop(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	last := map[string]time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.notify(ctx, last)
	}
}

func (s *Server) notify(ctx context.Context, last map[string]time.Time) {
	var names []string
	if err := s.db.QueryRow(ctx, `SELECT coalesce(array_agg(DISTINCT channel), '{}') FROM deliveries WHERE NOT done AND next_at<=now()`).Scan(&names); err != nil {
		return
	}
	g := s.globalSettings()
	var wg sync.WaitGroup
	for _, name := range names {
		i := slices.IndexFunc(g.Channels, func(c api.Channel) bool { return c.Name == name })
		if i < 0 {
			_, _ = s.db.Exec(ctx, `UPDATE deliveries SET done=true, last_error='推送渠道已删除' WHERE channel=$1 AND NOT done`, name)
			continue
		}
		c, pace := g.Channels[i], channelPace[g.Channels[i].Type]
		if time.Since(last[name]) < pace.gap {
			continue
		}
		last[name] = time.Now()
		wg.Go(func() {
			ds, err := store.Many[delivery](ctx, s.db, `SELECT e.*, d.id AS delivery, d.channel, d.attempts FROM deliveries d JOIN events e ON e.id=d.event_id WHERE d.channel=$1 AND NOT d.done AND d.next_at<=now() ORDER BY d.id LIMIT $2`, name, max(pace.batch, 20))
			if err != nil {
				return
			}
			for batch := range slices.Chunk(ds, pace.batch) {
				s.deliverBatch(ctx, &c, batch)
				if pace.gap > 0 {
					return // 剩下的等下一轮
				}
			}
		})
	}
	wg.Wait()
}

func (s *Server) deliverBatch(ctx context.Context, c *api.Channel, batch []delivery) {
	es := make([]event, len(batch))
	for i, d := range batch {
		es[i] = d.event
	}
	err := s.send(ctx, c, es)
	if ctx.Err() != nil {
		return
	}
	for _, d := range batch {
		n := d.Attempts + 1
		if err == nil {
			_, _ = s.db.Exec(ctx, `UPDATE deliveries SET done=true, attempts=$2, last_error='' WHERE id=$1`, d.Delivery, n)
			continue
		}
		wait := time.Duration(10<<min(n-1, 9)) * time.Second
		_, _ = s.db.Exec(ctx, `UPDATE deliveries SET attempts=$2, last_error=$3, next_at=now()+$4::interval, done=$5 WHERE id=$1`, d.Delivery, n, err.Error(), wait, n >= deliveryTries)
	}
	if err != nil {
		slog.Warn("事件推送失败", "channel", c.Name, "events", len(batch), "err", err)
	}
}

// send 把一批事件推到一个渠道。返回的错误里不含地址，因为机器人的地址带有密钥。
func (s *Server) send(ctx context.Context, c *api.Channel, es []event) error {
	open := func(name string) (string, error) {
		if name == "" {
			return "", nil
		}
		_, v, err := s.openSecret(ctx, s.db, name)
		return strings.TrimSpace(v), err
	}
	if c.Type == api.ChannelEmail {
		pw, err := open(c.Email.PasswordSecret)
		if err != nil {
			return err
		}
		pool, err := s.trustPool(ctx)
		if err != nil {
			return err
		}
		title, body := s.compose(es, 1<<20)
		return sendMail(ctx, &c.Email, pw, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, title, body)
	}
	client, err := s.outbound(ctx)
	if err != nil {
		return err
	}
	if c.Type == api.ChannelWebhook {
		auth, err := open(c.HeaderSecret)
		if err != nil {
			return err
		}
		for i := range es {
			if _, err := post(ctx, client, c.Url, map[string]string{"Authorization": auth}, es[i].view()); err != nil {
				return err
			}
		}
		return nil
	}
	target, err := open(c.UrlSecret)
	if err != nil {
		return err
	}
	if !httpURL(target) {
		return fmt.Errorf("凭据 %s 的内容不是机器人的完整地址", c.UrlSecret)
	}
	sign, err := open(c.SignSecret)
	if err != nil {
		return err
	}
	// 企业微信的文本最长 2048 字节，另外两家宽得多。
	limit := 2000
	if c.Type != api.ChannelWecom {
		limit = 15000
	}
	title, text := s.compose(es, limit-200)
	target, body := robotMessage(c.Type, target, sign, title+"\n"+text, time.Now())
	resp, err := post(ctx, client, target, nil, body)
	if err != nil {
		return err
	}
	// 三家都用 200 应答加业务错误码表示失败。
	var r struct {
		Errcode int    `json:"errcode"`
		Errmsg  string `json:"errmsg"`
		Code    int    `json:"code"`
		Msg     string `json:"msg"`
	}
	if err := json.Unmarshal(resp, &r); err != nil {
		return errors.New("对方的应答不是 JSON，请核对机器人地址")
	}
	if n := r.Errcode + r.Code; n != 0 {
		return fmt.Errorf("对方返回错误 %d：%s", n, cut(r.Errmsg+r.Msg, 200))
	}
	return nil
}

// robotMessage 按各家的格式拼出请求。都用纯文本消息，事件内容不会被当成标记或 @ 全员。
func robotMessage(t api.ChannelType, target, secret, text string, now time.Time) (string, any) {
	text = strings.ReplaceAll(text, "<", "＜")
	mac := func(key, msg string) string {
		m := hmac.New(sha256.New, []byte(key))
		m.Write([]byte(msg))
		return base64.StdEncoding.EncodeToString(m.Sum(nil))
	}
	switch t {
	case api.ChannelDingtalk:
		if secret != "" {
			ts := strconv.FormatInt(now.UnixMilli(), 10)
			sep := "?"
			if strings.Contains(target, "?") {
				sep = "&"
			}
			target += sep + "timestamp=" + ts + "&sign=" + url.QueryEscape(mac(secret, ts+"\n"+secret))
		}
		return target, map[string]any{"msgtype": "text", "text": map[string]string{"content": text}}
	case api.ChannelFeishu:
		body := map[string]any{"msg_type": "text", "content": map[string]string{"text": text}}
		if secret != "" { // 飞书把“时间戳 + 换行 + 密钥”当作 HMAC 的密钥，内容为空
			ts := strconv.FormatInt(now.Unix(), 10)
			body["timestamp"], body["sign"] = ts, mac(ts+"\n"+secret, "")
		}
		return target, body
	}
	return target, map[string]any{"msgtype": "text", "text": map[string]string{"content": text}}
}

var levelNames = map[api.Level]string{api.LevelInfo: "信息", api.LevelGood: "恢复", api.LevelWarn: "警告", api.LevelSerious: "严重", api.LevelCritical: "紧急"}

// compose 把一批事件写成标题和正文，正文不超过 limit 字节。
func (s *Server) compose(es []event, limit int) (title, body string) {
	worst := es[0]
	for _, e := range es {
		if levelRank[e.Level] > levelRank[worst.Level] {
			worst = e
		}
	}
	title = fmt.Sprintf("【yaihub %s】%s", levelNames[worst.Level], worst.Object)
	if len(es) > 1 {
		title += fmt.Sprintf(" 等 %d 条", len(es))
	}
	var b strings.Builder
	for i, e := range es {
		line := fmt.Sprintf("%s [%s] %s：%s\n", e.Time.Local().Format("01-02 15:04:05"), levelNames[e.Level], e.Object, e.Message)
		if b.Len()+len(line) > limit {
			if i == 0 {
				b.WriteString(cut(line, limit) + "\n")
				i++
			}
			if n := len(es) - i; n > 0 {
				fmt.Fprintf(&b, "还有 %d 条，见控制台\n", n)
			}
			break
		}
		b.WriteString(line)
	}
	if s.cfg.PublicURL != "" {
		b.WriteString("控制台：" + s.cfg.PublicURL)
	}
	return title, b.String()
}

// cut 截到最多 n 字节，不切断字符。
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// post 发一个 JSON，返回应答内容。错误里去掉地址。
func post(ctx context.Context, client *http.Client, target string, head map[string]string, body any) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(store.JSON(body)))
	if err != nil {
		return nil, errors.New("地址不合法")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "model-deployer")
	for k, v := range head {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	b := drainBody(resp)
	if resp.StatusCode >= 300 {
		return b, &statusError{resp.StatusCode}
	}
	return b, nil
}

type statusError struct{ status int }

func (e *statusError) Error() string { return fmt.Sprintf("对方返回 HTTP %d", e.status) }

// ---------- 邮件 ----------

// loginAuth 是部分邮件服务器唯一支持的 LOGIN 方式。
type loginAuth struct{ user, password string }

func (a loginAuth) Start(si *smtp.ServerInfo) (string, []byte, error) {
	if !si.TLS {
		return "", nil, errors.New("连接没有加密，不能发送密码")
	}
	return "LOGIN", nil, nil
}

func (a loginAuth) Next(from []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	if strings.HasPrefix(strings.ToLower(string(from)), "user") {
		return []byte(a.user), nil
	}
	return []byte(a.password), nil
}

// sendMail 发一封纯文本邮件。465 端口直接用 TLS，其他端口必须能升级到 TLS。
func sendMail(ctx context.Context, e *api.EmailSettings, password string, tc *tls.Config, subject, body string) error {
	host, port, err := net.SplitHostPort(e.Server)
	if err != nil {
		return err
	}
	tc.ServerName = host
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", e.Server)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if port == "465" {
		conn = tls.Client(conn, tc)
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	if port != "465" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("邮件服务器不支持 STARTTLS，不能加密发送")
		}
		if err := c.StartTLS(tc); err != nil {
			return err
		}
	}
	if e.Username != "" {
		_, methods := c.Extension("AUTH")
		auth := smtp.PlainAuth("", e.Username, password, host)
		if m := strings.Fields(methods); !slices.Contains(m, "PLAIN") && slices.Contains(m, "LOGIN") {
			auth = loginAuth{e.Username, password}
		}
		if err := c.Auth(auth); err != nil {
			return fmt.Errorf("邮件服务器拒绝登录：%w", err)
		}
	}
	from, err := mail.ParseAddress(e.From)
	if err != nil {
		return err
	}
	if err := c.Mail(from.Address); err != nil {
		return err
	}
	var to []string
	for _, x := range e.To {
		a, err := mail.ParseAddress(x)
		if err != nil {
			return err
		}
		if err := c.Rcpt(a.Address); err != nil {
			return err
		}
		to = append(to, a.String())
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	var b bytes.Buffer
	for _, h := range [][2]string{{"From", from.String()}, {"To", strings.Join(to, ", ")}, {"Subject", mime.BEncoding.Encode("utf-8", subject)}, {"Date", time.Now().Format(time.RFC1123Z)},
		{"Message-ID", "<" + wire.NewSecret("")[:32] + "@yaihub>"}, {"MIME-Version", "1.0"}, {"Content-Type", "text/plain; charset=utf-8"}, {"Content-Transfer-Encoding", "base64"}} {
		b.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	b.WriteString("\r\n")
	for line := range slices.Chunk([]byte(base64.StdEncoding.EncodeToString([]byte(body))), 76) {
		b.Write(line)
		b.WriteString("\r\n")
	}
	if _, err := w.Write(b.Bytes()); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	_ = c.Quit() // 邮件已被接收，退出失败不影响
	return nil
}

// ---------- 接口 ----------

// TestSetting 用已保存的设置真的连一次，告诉管理员通不通。
func (s *Server) TestSetting(w http.ResponseWriter, r *http.Request) {
	out, err := func() ([]api.CheckResult, error) {
		var in api.SettingTest
		if err := readJSON(w, r, &in); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		auditOf(ctx).object, auditOf(ctx).detail = "settings", "测试 "+string(in.Target)+" "+in.Name
		g := s.globalSettings()
		result := func(name string, err error, ok string) []api.CheckResult {
			if err != nil {
				return []api.CheckResult{{Name: name, Target: in.Name, Message: err.Error()}}
			}
			return []api.CheckResult{{Name: name, Target: in.Name, Ok: true, Message: ok}}
		}
		now := event{Time: time.Now(), Level: api.LevelInfo, Object: "settings", Reason: "Test", Message: "这是一条测试消息", Actor: actor(ctx)}
		switch in.Target {
		case api.SettingTestTargetOidc:
			if !g.Identity.Oidc.Enabled {
				return nil, invalid("没有启用单点登录")
			}
			return s.testOIDC(ctx), nil
		case api.SettingTestTargetLdap:
			if !g.Identity.Ldap.Enabled {
				return nil, invalid("没有启用 LDAP")
			}
			return s.testLDAP(ctx, in.Name), nil
		case api.SettingTestTargetChannel:
			for i := range g.Channels {
				if g.Channels[i].Name == in.Name {
					return result("推送测试消息", s.send(ctx, &g.Channels[i], []event{now}), "已送达"), nil
				}
			}
			return nil, notFound("推送渠道", in.Name)
		case api.SettingTestTargetLogSink:
			for i := range g.LogSinks {
				if g.LogSinks[i].Name == in.Name {
					return result("外送测试日志", s.ship(ctx, &g.LogSinks[i], []shipped{now.shipped()}), "已送达"), nil
				}
			}
			return nil, notFound("日志外送目标", in.Name)
		case api.SettingTestTargetTracing:
			if g.Tracing.Address == "" {
				return nil, invalid("没有打开追踪")
			}
			return result("控制面访问收集器", s.testTracing(ctx, &g.Tracing), "收集器收下了。发追踪的是网关，网关所在的机器也要能访问它"), nil
		}
		return nil, invalid("target 应为 oidc、ldap、channel、logSink 或 tracing")
	}()
	reply(w, r, http.StatusOK, out, err)
}

// ListDeliveries 返回推送渠道和日志外送的积压和最近的错误。
func (s *Server) ListDeliveries(w http.ResponseWriter, r *http.Request) {
	out, err := func() ([]api.DeliveryStatus, error) {
		type row struct {
			Name    string `db:"name"`
			Pending int64  `db:"pending"`
			Failed  int64  `db:"failed"`
			Error   string `db:"error"`
		}
		ctx, g := r.Context(), s.globalSettings()
		cs, err := store.Many[row](ctx, s.db, `SELECT channel AS name, count(*) FILTER (WHERE NOT done) AS pending, count(*) FILTER (WHERE done AND last_error<>'') AS failed,
			coalesce((array_agg(last_error ORDER BY id DESC) FILTER (WHERE last_error<>''))[1], '') AS error FROM deliveries GROUP BY channel`)
		if err != nil {
			return nil, err
		}
		xs, err := store.Many[row](ctx, s.db, `SELECT sink AS name, sum(greatest(CASE stream WHEN 'events' THEN `+streamEnd("events")+` WHEN 'audit' THEN `+streamEnd("audit")+` ELSE `+streamEnd("requests")+` END-last_id, 0))::bigint AS pending,
			sum(skipped)::bigint AS failed, max(last_error) AS error FROM ship_cursors GROUP BY sink`)
		if err != nil {
			return nil, err
		}
		out := []api.DeliveryStatus{}
		add := func(t api.DeliveryStatusTarget, name string, rows []row) {
			v := api.DeliveryStatus{Target: t, Name: name}
			for _, x := range rows {
				if x.Name == name {
					v.Pending, v.Failed, v.LastError = x.Pending, x.Failed, x.Error
				}
			}
			out = append(out, v)
		}
		for _, c := range g.Channels {
			add(api.DeliveryStatusTargetChannel, c.Name, cs)
		}
		for _, x := range g.LogSinks {
			add(api.DeliveryStatusTargetLogSink, x.Name, xs)
		}
		return out, nil
	}()
	reply(w, r, http.StatusOK, out, err)
}

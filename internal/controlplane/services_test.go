// SPDX-License-Identifier: Apache-2.0

//go:build services

package controlplane

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" // OpenLDAP 的 {SSHA} 就用它，只用在测试里
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"html"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
)

// 这里的测试连真的 OpenLDAP、Samba 的 AD 域控、Keycloak、Loki、OpenTelemetry Collector、syslog-ng 和 Mailpit，用 make services 运行。
// 平时的测试用进程内的假服务，又快又能造故障；这里确认假服务没有把对方的规矩弄错。

// box 是测试起的一个容器。
type box struct {
	t    testing.TB
	name string
}

func docker(args ...string) (string, error) {
	b, err := exec.Command("docker", args...).CombinedOutput()
	return strings.TrimSpace(string(b)), err
}

// start 起一个容器，测试结束时删掉；失败时先把日志写进测试输出。args 里要有镜像名。
func start(t testing.TB, args ...string) *box {
	t.Helper()
	b := &box{t: t, name: fmt.Sprintf("yaihub-services-%d", time.Now().UnixNano())}
	if out, err := docker(append([]string{"run", "-d", "--name", b.name, "--label", "yaihub.services=1"}, args...)...); err != nil {
		t.Fatalf("启动 %v：%v\n%s", args, err, out)
	}
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := docker("logs", "--tail", "60", b.name)
			t.Logf("%v 的日志：\n%s", args, out)
		}
		_, _ = docker("rm", "-f", "-v", b.name)
	})
	return b
}

func (b *box) do(args ...string) string {
	b.t.Helper()
	out, err := docker(append([]string{args[0], b.name}, args[1:]...)...)
	if err != nil {
		b.t.Fatalf("docker %v：%v\n%s", args, err, out)
	}
	return out
}

// freePort 找一个空着的端口。容器重启后端口不能变，所以不让 Docker 随机挑。
func freePort(t testing.TB) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

func publish(port string, inside string) string { return "127.0.0.1:" + port + ":" + inside }

// certs 建一张给 127.0.0.1 用的自签证书，返回放着 tls.crt、tls.key、ca.crt 的目录。
func certs(t testing.TB) (string, *x509.Certificate) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true}
	raw, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(raw)
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(key)
	crt := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw})
	return files(t, map[string]string{"tls.crt": string(crt), "ca.crt": string(crt), "tls.key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))}), cert
}

// files 把内容写进一个容器里任何用户都能读的目录。
func files(t testing.TB, m map[string]string) string {
	dir := t.TempDir()
	for name, v := range m {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v), 0o644); err != nil { // 容器里不是同一个用户，测试用的证书
			t.Fatal(err)
		}
	}
	return dir
}

func getJSON(address string, head map[string]string, out any) error {
	req, err := http.NewRequest("GET", address, nil)
	if err != nil {
		return err
	}
	for k, v := range head {
		req.Header.Set(k, v)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = r.Body.Close() }()
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d %s", r.StatusCode, b)
	}
	return json.Unmarshal(b, out)
}

// ---------- 告警推送和日志外送 ----------

// syslogNG 把三种传输收到的分别写进 /tmp/tls、/tmp/tcp、/tmp/udp。
const syslogNG = `@version: 4.13
template line { template("$FACILITY|$LEVEL|$PROGRAM|$MSGID|$MSG\n"); };
log { source { syslog(transport("tls") port(6514) tls(key-file("/certs/tls.key") cert-file("/certs/tls.crt") peer-verify(optional-untrusted))); }; destination { file("/tmp/tls" template(line)); }; };
log { source { syslog(transport("tcp") port(1601)); }; destination { file("/tmp/tcp" template(line)); }; };
log { source { syslog(transport("udp") port(1514)); }; destination { file("/tmp/udp" template(line)); }; };
`

func TestLiveLogSinks(t *testing.T) { // 2-B5
	t.Parallel()
	dir, cert := certs(t)
	c := newCluster(t, nil)
	c.trust(cert)
	ctx := context.Background()

	lokiPort, otlpPort, tlsPort, tcpPort, udpPort := freePort(t), freePort(t), freePort(t), freePort(t), freePort(t)
	loki := start(t, "-p", publish(lokiPort, "3100"), "grafana/loki:3.7.11", "-config.file=/etc/loki/local-config.yaml", "-auth.enabled=true")
	conf := files(t, map[string]string{"c.yaml": "receivers: { otlp: { protocols: { http: { endpoint: '0.0.0.0:4318' } } } }\nexporters: { debug: { verbosity: detailed } }\nservice: { pipelines: { logs: { receivers: [otlp], exporters: [debug] } } }\n", "syslog-ng.conf": syslogNG})
	collector := start(t, "-p", publish(otlpPort, "4318"), "-v", conf+":/conf:ro", "otel/opentelemetry-collector:0.167.0", "--config=/conf/c.yaml")
	ng := start(t, "-p", publish(tlsPort, "6514"), "-p", publish(tcpPort, "1601"), "-p", publish(udpPort, "1514/udp"), "-v", dir+":/certs:ro", "-v", conf+"/syslog-ng.conf:/etc/syslog-ng/syslog-ng.conf:ro", "balabit/syslog-ng:4.13.1", "--no-caps")
	eventually(t, 90*time.Second, "Loki 就绪", func() bool {
		r, err := http.Get("http://127.0.0.1:" + lokiPort + "/ready")
		if err != nil {
			return false
		}
		_ = r.Body.Close()
		return r.StatusCode == http.StatusOK
	})
	eventually(t, 60*time.Second, "syslog-ng 就绪", func() bool {
		x, err := tls.Dial("tcp", "127.0.0.1:"+tlsPort, &tls.Config{InsecureSkipVerify: true}) // 只看端口开了没有
		if err != nil {
			return false
		}
		return x.Close() == nil
	})

	c.settings(func(g *api.GlobalSettings) {
		g.LogSinks = []api.LogSink{
			{Name: "loki", Type: api.SinkLoki, Address: "http://127.0.0.1:" + lokiPort, Tenant: "team-a", Events: true, Audit: true, Requests: true},
			{Name: "otlp", Type: api.SinkOtlp, Address: "http://127.0.0.1:" + otlpPort, Events: true, Audit: true, Requests: true},
			{Name: "tls", Type: api.SinkSyslog, Address: "tls://127.0.0.1:" + tlsPort, Events: true, Audit: true},
			{Name: "tcp", Type: api.SinkSyslog, Address: "tcp://127.0.0.1:" + tcpPort, Events: true},
			{Name: "udp", Type: api.SinkSyslog, Address: "udp://127.0.0.1:" + udpPort, Events: true},
		}
	})
	for _, name := range []string{"loki", "otlp", "tls", "tcp", "udp"} {
		var rs []api.CheckResult
		if c.admin.ok("POST", "/settings/test", api.SettingTest{Target: api.SettingTestTargetLogSink, Name: name}, &rs); len(rs) != 1 || !rs[0].Ok {
			t.Errorf("测试外送 %s：%+v", name, rs)
		}
	}
	eventually(t, 10*time.Second, "起点", func() bool {
		var n int
		_ = c.s.db.QueryRow(ctx, `SELECT count(*) FROM ship_cursors`).Scan(&n)
		return n == 10
	})

	// Loki 停着的时候也攒着；里面夹一条太旧的，Loki 会拒收，别的不受影响。
	loki.do("stop")
	var want []string
	for i := range 300 { // 多到能装满 syslog 服务器的 UDP 缓冲区
		msg := fmt.Sprintf("第 %03d 条：“引号”、换行\n和很长的内容 %s", i, strings.Repeat("长", 1000))
		want = append(want, msg)
		c.s.emit(ctx, []api.Level{api.LevelInfo, api.LevelWarn, api.LevelCritical}[i%3], "node/gpu-01", "Test", msg)
	}
	c.s.emit(ctx, api.LevelWarn, "node/gpu-01", "Test", "太旧的一条")
	if _, err := c.s.db.Exec(ctx, `UPDATE events SET time=now()-interval '30 days' WHERE message='太旧的一条'`); err != nil {
		t.Fatal(err)
	}
	c.admin.ok("PUT", "/secrets/extra", api.SecretInput{Type: api.SecretOpaque, Value: "extra-secret-value"}, nil) // 进审计日志
	if _, err := c.s.saveUsage(ctx, "gw-9", &pb.UsageBatch{BatchId: "ship", Requests: []*pb.RequestLog{{UnixMs: time.Now().UnixMilli(), Id: "req-shipped", Status: 502, Code: "replica_unreachable", Stage: "connect"}}}); err != nil {
		t.Fatal(err)
	}
	pending := func(name string) (d api.DeliveryStatus) {
		var ds []api.DeliveryStatus
		c.admin.ok("GET", "/settings/deliveries", nil, &ds)
		for _, x := range ds {
			if x.Name == name {
				d = x
			}
		}
		return d
	}
	eventually(t, 30*time.Second, "Loki 停着时记下错误", func() bool { d := pending("loki"); return int(d.Pending) > len(want) && d.LastError != "" })
	loki.do("start")

	// 从 Loki 查回来：每条都在，内容一字不差，标签可以用来筛。
	fetch := func(tenant, query string) []string {
		var r struct {
			Data struct {
				Result []struct{ Values [][2]string }
			}
		}
		q := url.Values{"query": {query}, "limit": {"1000"}, "start": {strconv.FormatInt(time.Now().Add(-time.Hour).UnixNano(), 10)}}
		if err := getJSON("http://127.0.0.1:"+lokiPort+"/loki/api/v1/query_range?"+q.Encode(), map[string]string{"X-Scope-OrgID": tenant}, &r); err != nil {
			return nil
		}
		var out []string
		for _, x := range r.Data.Result {
			for _, v := range x.Values {
				var body struct{ Message string }
				if json.Unmarshal([]byte(v[1]), &body) != nil {
					t.Errorf("Loki 里的内容不是 JSON：%s", v[1])
				}
				out = append(out, body.Message)
			}
		}
		slices.Sort(out)
		return out
	}
	has := func(got []string) bool {
		return !slices.ContainsFunc(want, func(x string) bool { return !slices.Contains(got, x) })
	}
	eventually(t, 3*time.Minute, "Loki 恢复后补齐", func() bool { return has(fetch("team-a", `{job="yaihub",kind="event"}`)) })
	eventually(t, 30*time.Second, "只跳过太旧的那一条", func() bool { d := pending("loki"); return d.Pending == 0 && d.Failed == 1 })
	if got := fetch("team-a", `{job="yaihub",kind="event",level="critical"}`); len(got) != len(want)/3 {
		t.Errorf("按级别筛出 %d 条，应为 %d", len(got), len(want)/3)
	}
	eventually(t, 30*time.Second, "Loki 里有审计日志和请求记录", func() bool {
		return fetch("team-a", `{kind="audit"} |= "secret/extra"`) != nil && fetch("team-a", `{kind="request"} |= "req-shipped"`) != nil
	})
	if got := fetch("team-b", `{job="yaihub"}`); got != nil {
		t.Error("别的租户看得到", got)
	}

	eventually(t, time.Minute, "Collector 收齐", func() bool {
		x := collector.do("logs")
		return !slices.ContainsFunc(want, func(m string) bool { return !strings.Contains(x, strings.SplitN(m, "“", 2)[0]) }) && strings.Contains(x, "req-shipped") && strings.Contains(x, "Str(audit)")
	})
	if x := collector.do("logs"); !strings.Contains(x, "service.name: Str(yaihub)") || !strings.Contains(x, "SeverityNumber: Fatal(21)") || !strings.Contains(x, "yaihub.kind: Str(event)") {
		t.Errorf("Collector 理解的内容不对：%s", cut(x, 3000))
	}

	// 三种传输各送一遍，长的、带换行的都完整。UDP 没有应答，机器忙时会丢几条；一口气发完时只能收到一成多。
	for via, least := range map[string]int{"tls": len(want), "tcp": len(want), "udp": len(want) / 2} {
		n := 0
		defer func() { t.Logf("%s 收到 %d 条", via, n) }()
		eventually(t, time.Minute, "syslog-ng 从 "+via+" 收齐", func() bool {
			n = 0
			for l := range strings.Lines(ng.do("exec", "sh", "-c", "cat /tmp/"+via+" || true")) {
				f := strings.SplitN(l, "|", 5)
				var body struct{ Message string }
				if len(f) == 5 && f[2] == "yaihub" && f[3] == "event" && f[0] == "local0" && json.Unmarshal([]byte(f[4]), &body) == nil && slices.Contains(want, body.Message) {
					n++
				}
			}
			return n >= least
		})
		if n > len(want) {
			t.Errorf("%s 有重复：%d 条", via, n)
		}
	}
	if x := ng.do("exec", "cat", "/tmp/tls"); !strings.Contains(x, "|crit|yaihub|event|") || !strings.Contains(x, "|yaihub|audit|") {
		t.Errorf("syslog-ng 理解的级别或类型不对：%s", cut(x, 3000))
	}
}

func TestLiveMail(t *testing.T) { // 2-B5
	t.Parallel()
	dir, cert := certs(t)
	c := newCluster(t, nil)
	c.trust(cert)
	smtp, web := freePort(t), freePort(t)
	start(t, "-p", publish(smtp, "1025"), "-p", publish(web, "8025"), "-v", dir+":/certs:ro", "-e", "MP_SMTP_TLS_CERT=/certs/tls.crt", "-e", "MP_SMTP_TLS_KEY=/certs/tls.key",
		"-e", "MP_SMTP_REQUIRE_STARTTLS=true", "-e", "MP_SMTP_AUTH=bot:mail-password", "axllent/mailpit:v1.35.1")
	type message struct {
		ID, Subject string
		From        struct{ Address string }
		To          []struct{ Name, Address string }
		Text        string
	}
	list := func() (out []message) {
		var r struct{ Messages []message }
		if getJSON("http://127.0.0.1:"+web+"/api/v1/messages", nil, &r) != nil {
			return nil
		}
		return r.Messages
	}
	eventually(t, 60*time.Second, "Mailpit 就绪", func() bool { return getJSON("http://127.0.0.1:"+web+"/api/v1/info", nil, &struct{}{}) == nil })

	use := func(password string) {
		c.admin.ok("PUT", "/secrets/mail", api.SecretInput{Type: api.SecretOpaque, Value: password}, nil)
		c.settings(func(g *api.GlobalSettings) {
			g.Channels = []api.Channel{{Name: "邮件", Type: api.ChannelEmail, MinLevel: api.LevelWarn, Email: api.EmailSettings{Server: "127.0.0.1:" + smtp, Username: "bot", PasswordSecret: "mail", From: "yaihub <bot@example.com>", To: []string{"值班 <oncall@example.com>", "b@example.com"}}}}
		})
	}
	try := func() api.CheckResult {
		var rs []api.CheckResult
		c.admin.ok("POST", "/settings/test", api.SettingTest{Target: api.SettingTestTargetChannel, Name: "邮件"}, &rs)
		return rs[0]
	}
	use("wrong")
	if r := try(); r.Ok || !strings.Contains(r.Message, "拒绝登录") || len(list()) != 0 {
		t.Errorf("密码不对时：%+v", r)
	}
	use("mail-password")
	if r := try(); !r.Ok {
		t.Errorf("测试邮件：%+v", r)
	}
	c.s.emit(context.Background(), api.LevelCritical, "node/gpu-01", "Test", "显卡掉了，“马上”处理\n第二行")
	var m message
	eventually(t, 30*time.Second, "收到告警", func() bool {
		i := slices.IndexFunc(list(), func(m message) bool { return strings.Contains(m.Subject, "node/gpu-01") })
		return i >= 0 && getJSON("http://127.0.0.1:"+web+"/api/v1/message/"+list()[i].ID, nil, &m) == nil
	})
	if m.Subject != "【yaihub 紧急】node/gpu-01" || m.From.Address != "bot@example.com" || len(m.To) != 2 || m.To[0].Name != "值班" || !strings.Contains(m.Text, "显卡掉了，“马上”处理") {
		t.Errorf("邮件不对：%+v", m)
	}
}

// ---------- 企业账号 ----------

func TestLiveLDAP(t *testing.T) { // 2-B1、2-L1、2-L2
	t.Parallel()
	dir, cert := certs(t)
	c := newCluster(t, nil)
	c.trust(cert)
	ssha := func(pw string) string {
		h := sha1.Sum([]byte(pw + "salt"))
		return "{SSHA}" + base64.StdEncoding.EncodeToString(append(h[:], "salt"...))
	}
	plain, secure := freePort(t), freePort(t)
	start(t, "-p", publish(plain, "3890"), "-p", publish(secure, "6360"), "-v", dir+":/container/services/openldap/assets/certs:ro", "-e", "OPENLDAP_BOOTSTRAP_SUFFIX=dc=example,dc=com", "-e", "OPENLDAP_BOOTSTRAP_TLS=true",
		"-e", "OPENLDAP_BOOTSTRAP_MEMBEROF=true", "-e", "OPENLDAP_BOOTSTRAP_PPOLICY=true", "-e", "OPENLDAP_BOOTSTRAP_DATA_TREE=true", "-e", "OPENLDAP_BOOTSTRAP_DATA_READONLY=true",
		"-e", "OPENLDAP_BOOTSTRAP_DATA_ROOT_PASSWORD_HASHED="+ssha("root-password-1"), "-e", "OPENLDAP_BOOTSTRAP_DATA_READONLY_PASSWORD_HASHED="+ssha("finder-password-1"), "osixia/openldap:2.6.15")
	const (
		people = "ou=users,dc=example,dc=com"
		groups = "ou=groups,dc=example,dc=com"
		team   = "cn=asr-team," + groups
	)
	var root *ldap.Conn
	eventually(t, 90*time.Second, "OpenLDAP 就绪", func() bool {
		x, err := ldap.DialURL("ldaps://127.0.0.1:"+secure, ldap.DialWithTLSConfig(&tls.Config{RootCAs: func() *x509.CertPool { p := x509.NewCertPool(); p.AddCert(cert); return p }()}))
		if err != nil {
			return false
		}
		if x.Bind("cn=admin,dc=example,dc=com", "root-password-1") != nil {
			_ = x.Close()
			return false
		}
		root = x
		return true
	})
	t.Cleanup(func() { _ = root.Close() })
	add := func(dn string, attrs map[string][]string) {
		t.Helper()
		r := ldap.NewAddRequest(dn, nil)
		for k, v := range attrs {
			r.Attribute(k, v)
		}
		if err := root.Add(r); err != nil {
			t.Fatalf("加 %s：%v", dn, err)
		}
	}
	person := func(uid string) string {
		dn := "uid=" + uid + "," + people
		add(dn, map[string][]string{"objectClass": {"inetOrgPerson"}, "uid": {uid}, "cn": {"张 " + uid}, "sn": {"张"}, "userPassword": {uid + "-password-1"}})
		return dn
	}
	change := func(dn string, edit func(*ldap.ModifyRequest)) {
		t.Helper()
		r := ldap.NewModifyRequest(dn, nil)
		edit(r)
		if err := root.Modify(r); err != nil {
			t.Fatalf("改 %s：%v", dn, err)
		}
	}
	lee, max, eve := person("lee"), person("max"), person("eve")
	add(team, map[string][]string{"objectClass": {"groupOfNames"}, "cn": {"asr-team"}, "member": {lee, eve}})
	add("cn=ops,"+groups, map[string][]string{"objectClass": {"groupOfNames"}, "cn": {"ops"}, "member": {eve}})

	c.admin.ok("PUT", "/secrets/ldap", api.SecretInput{Type: api.SecretOpaque, Value: "finder-password-1"}, nil)
	c.admin.ok("POST", "/projects", api.ProjectInput{Name: "asr"}, nil)
	use := func(address string, edit func(*api.LdapSettings)) {
		c.settings(func(g *api.GlobalSettings) {
			g.Identity = api.Identity{Ldap: api.LdapSettings{Enabled: true, Url: address, BindDn: "cn=readonly,dc=example,dc=com", BindSecret: "ldap", BaseDn: people},
				GroupRules: []api.GroupRule{{Group: team, Role: api.RoleUser, Projects: []string{"asr"}}, {Group: "ops", Role: api.RoleOperator}}}
			if edit != nil {
				edit(&g.Identity.Ldap)
			}
		})
	}
	anon := &client{t: t, base: c.admin.base, http: c.admin.http}
	try := func(want int, name, pw string) string {
		t.Helper()
		c.s.logins = newLoginGuard()
		return anon.fails(want, "POST", "/login", map[string]string{"username": name, "password": pw})
	}
	me := func(name string) (u api.User) {
		t.Helper()
		c.s.logins = newLoginGuard()
		c.login(name, name+"-password-1").ok("GET", "/me", nil, &u)
		return u
	}
	reverse := func(l *api.LdapSettings) { l.GroupBaseDn = groups }
	for _, x := range []struct {
		address string
		edit    func(*api.LdapSettings)
	}{{"ldaps://127.0.0.1:" + secure, nil}, {"ldap://127.0.0.1:" + plain, nil}, {"ldaps://127.0.0.1:" + secure, reverse}} {
		use(x.address, x.edit)
		if u := me("lee"); u.Source != api.UserLdap || u.Role != api.RoleUser || strings.Join(u.Projects, ",") != "asr" {
			t.Errorf("%s：lee 的映射不对 %+v", x.address, u)
		}
		if u := me("eve"); u.Role != api.RoleOperator || strings.Join(u.Projects, ",") != "asr" {
			t.Errorf("%s：eve 的映射不对 %+v", x.address, u)
		}
		try(403, "max", "max-password-1")
		try(401, "lee", "wrong-password")
		try(401, "lee", "")
		try(401, "l*", "lee-password-1")
		try(401, "nobody", "x")
	}
	var rs []api.CheckResult
	if c.admin.ok("POST", "/settings/test", api.SettingTest{Target: api.SettingTestTargetLdap, Name: "lee"}, &rs); len(rs) != 2 || !rs[1].Ok || !strings.Contains(rs[1].Message, team) {
		t.Errorf("测试连接：%+v", rs)
	}

	// 核对账号：换组、停用、改名、离职，下一次核对都跟上。
	check := func() (d api.DirectoryCheck) {
		t.Helper()
		if c.admin.ok("POST", "/auth/ldap/check", api.DirectoryCheckRun{}, &d); d.Problem != "" {
			t.Fatalf("核对没有成：%s", d.Problem)
		}
		return d
	}
	state := func(name string) api.User {
		var us []api.User
		c.admin.ok("GET", "/users", nil, &us)
		i := slices.IndexFunc(us, func(u api.User) bool { return u.Name == name })
		if i < 0 {
			t.Fatalf("没有 %s", name)
		}
		return us[i]
	}
	use("ldaps://127.0.0.1:"+secure, nil)
	if d := check(); d.Checked != 2 || d.Changed != 0 {
		t.Errorf("没有变化时：%+v", d)
	}
	change("cn=ops,"+groups, func(r *ldap.ModifyRequest) { r.Replace("member", []string{max}) })
	if err := root.ModifyDN(ldap.NewModifyDNRequest(lee, "uid=lee.new", true, "")); err != nil {
		t.Fatal(err)
	}
	if d := check(); d.Changed != 1 || state("eve").Role != api.RoleUser || state("lee").Paused != "" {
		t.Errorf("换组、改名以后：%+v %+v %+v", d, state("eve"), state("lee"))
	}
	change(eve, func(r *ldap.ModifyRequest) { r.Add("pwdAccountLockedTime", []string{"000001010000Z"}) })
	if err := root.Del(ldap.NewDelRequest("uid=lee.new,"+people, nil)); err != nil {
		t.Fatal(err)
	}
	try(401, "eve", "eve-password-1")
	if check(); state("eve").Paused != "账号在 LDAP 里已停用" || state("lee").Paused != "在 LDAP 里查不到这个人" {
		t.Errorf("停用、离职以后：eve %q，lee %q", state("eve").Paused, state("lee").Paused)
	}
	c.noLeaks("finder-password-1", "lee-password-1")
}

// sambaAD 把一个 Ubuntu 容器变成 Active Directory 域控。
const sambaAD = `set -e
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq && apt-get install -y -qq --no-install-recommends samba samba-ad-provision samba-dsdb-modules samba-vfs-modules winbind >/dev/null
rm -f /etc/samba/smb.conf
install -m 600 /certs/tls.key /tmp/tls.key
samba-tool domain provision --server-role=dc --realm=CORP.EXAMPLE.COM --domain=CORP --adminpass=Root-password-1 --dns-backend=SAMBA_INTERNAL \
  --option='acl_xattr:security_acl_name = user.NTACL' --option='tls certfile = /certs/tls.crt' --option='tls keyfile = /tmp/tls.key' --option='tls cafile = /certs/ca.crt'
exec samba -i --debug-stdout -M single`

func TestLiveActiveDirectory(t *testing.T) { // 2-B1、2-L2
	t.Parallel()
	dir, cert := certs(t)
	c := newCluster(t, nil)
	c.trust(cert)
	port := freePort(t)
	ad := start(t, "--hostname", "dc1", "-p", publish(port, "636"), "-v", dir+":/certs:ro", "ubuntu:24.04", "bash", "-c", sambaAD)
	tool := func(args ...string) {
		t.Helper()
		ad.do(append([]string{"exec", "samba-tool"}, args...)...)
	}
	eventually(t, 4*time.Minute, "域控就绪", func() bool {
		x, err := tls.Dial("tcp", "127.0.0.1:"+port, &tls.Config{InsecureSkipVerify: true}) // 只看端口开了没有
		if err != nil {
			return false
		}
		return x.Close() == nil
	})
	for _, u := range [][3]string{{"finder", "查找", "账号"}, {"lee", "三", "李"}, {"eve", "四", "王"}, {"max", "五", "赵"}} {
		tool("user", "create", u[0], u[0]+"-Password-1", "--given-name="+u[1], "--surname="+u[2])
	}
	for _, g := range [][2]string{{"asr-team", "lee,eve"}, {"算法部", "asr-team"}} { // 后一个组里没有人，只有前一个组
		tool("group", "add", g[0])
		tool("group", "addmembers", g[0], g[1])
	}
	c.admin.ok("PUT", "/secrets/ldap", api.SecretInput{Type: api.SecretOpaque, Value: "finder-Password-1"}, nil)
	c.admin.ok("POST", "/projects", api.ProjectInput{Name: "asr"}, nil)
	use := func(group string, edit func(*api.LdapSettings)) {
		c.settings(func(g *api.GlobalSettings) {
			g.Identity = api.Identity{Ldap: api.LdapSettings{Enabled: true, Url: "ldaps://127.0.0.1:" + port, BindDn: "finder@corp.example.com", BindSecret: "ldap", BaseDn: "DC=corp,DC=example,DC=com",
				UserFilter: "(&(objectClass=user)(sAMAccountName={username}))", UsernameAttribute: "sAMAccountName"}, GroupRules: []api.GroupRule{{Group: group, Role: api.RoleUser, Projects: []string{"asr"}}}}
			if edit != nil {
				edit(&g.Identity.Ldap)
			}
		})
	}
	me := func(typed, name string) {
		t.Helper()
		c.s.logins = newLoginGuard()
		var u api.User
		if c.login(typed, name+"-Password-1").ok("GET", "/me", nil, &u); u.Name != name || u.Source != api.UserLdap || u.Role != api.RoleUser || strings.Join(u.Projects, ",") != "asr" {
			t.Errorf("%s 的映射不对：%+v", name, u)
		}
	}
	anon := &client{t: t, base: c.admin.base, http: c.admin.http}
	try := func(want int, name, pw string) {
		t.Helper()
		c.s.logins = newLoginGuard()
		anon.fails(want, "POST", "/login", map[string]string{"username": name, "password": pw})
	}
	use("asr-team", nil)
	me("lee", "lee")
	me("LEE", "lee") // AD 不分大小写，仍是同一个人
	try(401, "lee", "wrong")
	try(403, "max", "max-Password-1")
	// 组套着组时，memberOf 里只有直接所在的那个，要改成按成员关系一层层往上查。
	use("算法部", nil)
	try(403, "eve", "eve-Password-1")
	use("算法部", func(l *api.LdapSettings) {
		l.GroupBaseDn, l.GroupFilter = "DC=corp,DC=example,DC=com", "(member:1.2.840.113556.1.4.1941:={dn})"
	})
	me("eve", "eve")

	use("asr-team", nil)
	check := func() map[string]string {
		t.Helper()
		var d api.DirectoryCheck
		if c.admin.ok("POST", "/auth/ldap/check", api.DirectoryCheckRun{}, &d); d.Problem != "" || d.Checked != 2 {
			t.Fatalf("核对没有成：%+v", d)
		}
		var us []api.User
		c.admin.ok("GET", "/users", nil, &us)
		out := map[string]string{}
		for _, u := range us {
			out[u.Name] = u.Paused
		}
		return out
	}
	tool("user", "rename", "lee", "--samaccountname=lee.new") // 登录名变了，只有 objectGUID 没变
	if x := check(); x["lee"] != "" || x["eve"] != "" {
		t.Errorf("改名以后：%v", x)
	}
	c.s.logins = newLoginGuard()
	c.login("lee.new", "lee-Password-1")
	tool("user", "disable", "eve")
	tool("user", "delete", "lee.new")
	try(401, "eve", "eve-Password-1")
	if x := check(); x["eve"] != "账号在 LDAP 里已停用" || x["lee"] != "在 LDAP 里查不到这个人" {
		t.Errorf("停用、离职以后：%v", x)
	}
}

func TestLiveOIDC(t *testing.T) { // 2-B1
	t.Parallel()
	dir, cert := certs(t)
	c := newCluster(t, nil)
	c.trust(cert)
	port := freePort(t)
	issuer := "https://127.0.0.1:" + port + "/realms/corp"
	kcUser := func(name string, groups ...string) map[string]any {
		return map[string]any{"username": name, "enabled": true, "email": name + "@example.com", "firstName": name, "lastName": "张", "groups": groups,
			"credentials": []any{map[string]any{"type": "password", "value": name + "-password-1"}}}
	}
	kcClient := func(id string, full bool) map[string]any {
		return map[string]any{"clientId": id, "secret": "client-secret-value", "redirectUris": []string{"https://" + c.addr + "/api/v1/auth/oidc/callback"}, "attributes": map[string]string{"pkce.code.challenge.method": "S256"},
			"protocolMappers": []any{map[string]any{"name": "groups", "protocol": "openid-connect", "protocolMapper": "oidc-group-membership-mapper",
				"config": map[string]string{"claim.name": "groups", "full.path": strconv.FormatBool(full), "id.token.claim": "true", "userinfo.token.claim": "true"}}}}
	}
	realm, _ := json.Marshal(map[string]any{"realm": "corp", "enabled": true, "groups": []any{map[string]any{"name": "asr-team"}, map[string]any{"name": "other"}},
		"users": []any{kcUser("zoe", "/asr-team"), kcUser("tom", "/other")}, "clients": []any{kcClient("yaihub", false), kcClient("yaihub-full", true)}})
	conf := files(t, map[string]string{"realm.json": string(realm)})
	start(t, "-p", publish(port, "8443"), "-v", dir+":/certs:ro", "-v", conf+":/opt/keycloak/data/import:ro", "quay.io/keycloak/keycloak:26.8.4", "start-dev", "--import-realm",
		"--https-certificate-file=/certs/tls.crt", "--https-certificate-key-file=/certs/tls.key", "--hostname=https://127.0.0.1:"+port)
	insecure := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // 只有浏览器那一侧；平台按内部 CA 校验
	eventually(t, 3*time.Minute, "Keycloak 就绪", func() bool {
		r, err := (&http.Client{Transport: insecure}).Get(issuer + "/.well-known/openid-configuration")
		if err != nil {
			return false
		}
		_ = r.Body.Close()
		return r.StatusCode == http.StatusOK
	})
	c.admin.ok("PUT", "/secrets/oidc", api.SecretInput{Type: api.SecretOpaque, Value: "client-secret-value"}, nil)
	c.admin.ok("POST", "/projects", api.ProjectInput{Name: "asr"}, nil)
	use := func(client string) {
		c.settings(func(g *api.GlobalSettings) {
			g.Identity = api.Identity{Oidc: api.OidcSettings{Enabled: true, Issuer: issuer, ClientId: client, ClientSecret: "oidc"}, GroupRules: []api.GroupRule{{Group: "asr-team", Role: api.RoleOperator, Projects: []string{"asr"}}}}
		})
	}
	use("yaihub")
	var rs []api.CheckResult
	if c.admin.ok("POST", "/settings/test", api.SettingTest{Target: api.SettingTestTargetOidc}, &rs); len(rs) != 1 || !rs[0].Ok {
		t.Fatalf("测试连接：%+v", rs)
	}
	form := regexp.MustCompile(`<form[^>]*action="([^"]+)"`)
	// signIn 像人一样登录：打开登录地址，在 Keycloak 的页面里填用户名和密码，跟着跳回来。没有跳回来时返回空。
	signIn := func(name, password string) url.Values {
		t.Helper()
		jar, _ := cookiejar.New(nil)
		x := &http.Client{Jar: jar, Transport: insecure, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		next := "https://" + c.addr + "/api/v1/auth/oidc/login"
		var page string
		for range 4 {
			r, err := x.Get(next)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(r.Body)
			_ = r.Body.Close()
			u, err := r.Location()
			if err != nil {
				page = string(b)
				break
			}
			next = u.String()
		}
		m := form.FindStringSubmatch(page)
		if m == nil {
			t.Fatalf("没有打开登录页：%s", cut(page, 2000))
		}
		r, err := x.PostForm(html.UnescapeString(m[1]), url.Values{"username": {name}, "password": {password}})
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		u, err := r.Location()
		if err != nil {
			return nil
		}
		return follow(t, x, u.String())
	}
	anon := &client{t: t, base: c.admin.base, http: c.admin.http}
	q := signIn("zoe", "zoe-password-1")
	if q.Get("code") == "" {
		t.Fatalf("登录失败：%v", q)
	}
	var r api.LoginResult
	anon.ok("POST", "/auth/oidc/exchange", api.OidcExchange{Code: q.Get("code")}, &r)
	var u api.User
	(&client{t: t, base: c.admin.base, token: r.Token, http: c.admin.http}).ok("GET", "/me", nil, &u)
	if u.Name != "zoe" || u.Source != api.UserOidc || u.Role != api.RoleOperator || strings.Join(u.Projects, ",") != "asr" {
		t.Errorf("映射不对：%+v", u)
	}
	if q := signIn("zoe", "wrong"); q != nil {
		t.Errorf("密码不对也回来了：%v", q)
	}
	if q := signIn("tom", "tom-password-1"); !strings.Contains(q.Get("error"), "没有权限登录") {
		t.Errorf("没有对应的组：%v", q)
	}
	// Keycloak 默认给的是带路径的组名（/asr-team），和规则对不上。安装指南里写了要关掉 Full group path。
	use("yaihub-full")
	if q := signIn("zoe", "zoe-password-1"); !strings.Contains(q.Get("error"), "没有权限登录") {
		t.Errorf("带路径的组名：%v", q)
	}
	c.noLeaks("client-secret-value")
}

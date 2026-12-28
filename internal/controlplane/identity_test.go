// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
	"github.com/go-ldap/ldap/v3"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
)

// idp 是进程内的 OIDC 身份系统，会核对客户端密钥、授权码和 PKCE。
type idp struct {
	*httptest.Server
	t   testing.TB
	key *rsa.PrivateKey

	mu     sync.Mutex
	claims map[string]any        // 写进 id_token 的内容
	info   map[string]any        // userinfo 的回答
	edit   func(map[string]any)  // 篡改 id_token，测校验
	codes  map[string]url.Values // 授权码 → 授权请求
	badKey bool                  // 用别的密钥签名
}

func newIDP(t testing.TB) *idp {
	p := &idp{t: t, codes: map[string]url.Values{}, claims: map[string]any{}}
	p.key, _ = rsa.GenerateKey(rand.Reader, 2048)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": p.URL, "authorization_endpoint": p.URL + "/auth", "token_endpoint": p.URL + "/token", "jwks_uri": p.URL + "/keys", "userinfo_endpoint": p.URL + "/userinfo", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		b := binary.BigEndian.AppendUint32(nil, uint32(p.key.E))
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k", "n": b64(p.key.N.Bytes()), "e": b64(b[1:])}}})
	})
	mux.HandleFunc("GET /auth", func(w http.ResponseWriter, r *http.Request) { // 当作用户已经登录并同意
		q := r.URL.Query()
		if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("state") == "" || q.Get("nonce") == "" {
			http.Error(w, "bad request", 400)
			return
		}
		code := wire.NewSecret("")
		p.mu.Lock()
		p.codes[code] = q
		p.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		id, secret, ok := r.BasicAuth()
		if !ok {
			id, secret = r.Form.Get("client_id"), r.Form.Get("client_secret")
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		q := p.codes[r.Form.Get("code")]
		delete(p.codes, r.Form.Get("code"))
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		w.Header().Set("Content-Type", "application/json")
		if q == nil || id != "yaihub" || secret != "client-secret-value" || b64(sum[:]) != q.Get("code_challenge") || r.Form.Get("redirect_uri") != q.Get("redirect_uri") {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"leak-me"}`)
			return
		}
		c := map[string]any{"iss": p.URL, "aud": "yaihub", "sub": "u-1", "exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix(), "nonce": q.Get("nonce")}
		maps.Copy(c, p.claims)
		if p.edit != nil {
			p.edit(c)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access-token-value", "token_type": "Bearer", "id_token": p.sign(c)})
	})
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.info)
	})
	p.Server = httptest.NewTLSServer(mux)
	t.Cleanup(p.Close)
	return p
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (p *idp) sign(claims map[string]any) string {
	key := p.key
	if p.badKey {
		key, _ = rsa.GenerateKey(rand.Reader, 2048)
	}
	b, _ := json.Marshal(claims)
	in := b64([]byte(`{"alg":"RS256","kid":"k","typ":"JWT"}`)) + "." + b64(b)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		p.t.Fatal(err)
	}
	return in + "." + b64(sig)
}

// trust 把测试服务器的证书设为集群信任的内部 CA。
func (c *cluster) trust(cert *x509.Certificate) {
	c.t.Helper()
	v := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	c.admin.ok("PUT", "/secrets/ca", api.SecretInput{Type: api.SecretCA, Value: v}, nil)
	c.settings(func(g *api.GlobalSettings) { g.Env.CaSecret = "ca" })
}

func (c *cluster) settings(edit func(*api.GlobalSettings)) {
	c.t.Helper()
	var g api.GlobalSettings
	c.admin.ok("GET", "/settings", nil, &g)
	edit(&g)
	c.admin.ok("PUT", "/settings", g, nil)
}

// browser 像浏览器一样带 Cookie、跟随跳转，停在回到登录页的那一步，返回登录页的参数。
func (c *cluster) browser(start string) url.Values {
	c.t.Helper()
	jar, _ := cookiejar.New(nil)
	x := &http.Client{Jar: jar, Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return follow(c.t, x, start)
}

func follow(t testing.TB, x *http.Client, next string) url.Values {
	t.Helper()
	for range 6 {
		resp, err := x.Get(next)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		u, err := resp.Location()
		if err != nil {
			t.Fatalf("%s 没有跳转：%d", next, resp.StatusCode)
		}
		if strings.HasPrefix(u.Fragment, "/login?") {
			q, _ := url.ParseQuery(strings.TrimPrefix(u.Fragment, "/login?"))
			return q
		}
		if u.Scheme == "http" && u.Hostname() == "127.0.0.1" {
			return u.Query()
		}
		next = u.String()
	}
	t.Fatal("跳转次数过多")
	return nil
}

func TestOidcLogin(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	p := newIDP(t)
	a := c.admin
	c.trust(p.Certificate())
	a.ok("PUT", "/secrets/oidc", api.SecretInput{Type: api.SecretOpaque, Value: "client-secret-value"}, nil)
	a.ok("POST", "/projects", api.ProjectInput{Name: "asr"}, nil)
	a.ok("POST", "/projects", api.ProjectInput{Name: "llm"}, nil)
	login := "https://" + c.addr + "/api/v1/auth/oidc/login"
	if q := c.browser(login); q.Get("error") != "没有启用单点登录" {
		t.Fatalf("没有启用时：%v", q)
	}
	c.settings(func(g *api.GlobalSettings) {
		g.Identity = api.Identity{Oidc: api.OidcSettings{Enabled: true, Title: "公司账号", Issuer: p.URL, ClientId: "yaihub", ClientSecret: "oidc"},
			GroupRules: []api.GroupRule{{Group: "asr-team", Role: api.RoleViewer, Projects: []string{"asr"}}, {Group: "ops", Role: api.RoleOperator, Projects: []string{"llm"}}}}
	})
	a.fails(http.StatusConflict, "DELETE", "/projects/asr", nil) // 还有用户组映射到它
	a.fails(http.StatusConflict, "DELETE", "/secrets/oidc", nil)
	var m api.LoginMethods
	anon := &client{t: t, base: a.base, http: a.http}
	if anon.ok("GET", "/auth/methods", nil, &m); m.Oidc != "公司账号" || m.Ldap {
		t.Fatalf("登录方式不对：%+v", m)
	}
	var rs []api.CheckResult
	if a.ok("POST", "/settings/test", api.SettingTest{Target: api.SettingTestTargetOidc}, &rs); len(rs) != 1 || !rs[0].Ok || !strings.Contains(rs[0].Message, "/api/v1/auth/oidc/callback") {
		t.Fatalf("测试连接：%+v", rs)
	}

	p.claims = map[string]any{"preferred_username": "zoe", "groups": []string{"asr-team", "ops", "other"}}
	signIn := func() (*client, string) {
		t.Helper()
		q := c.browser(login)
		if q.Get("code") == "" {
			return nil, q.Get("error")
		}
		var r api.LoginResult
		anon.ok("POST", "/auth/oidc/exchange", api.OidcExchange{Code: q.Get("code")}, &r)
		// 一次性代码只能用一次。
		anon.fails(http.StatusUnauthorized, "POST", "/auth/oidc/exchange", api.OidcExchange{Code: q.Get("code")})
		return &client{t: t, base: a.base, token: r.Token, http: a.http}, ""
	}
	zoe, msg := signIn()
	if zoe == nil {
		t.Fatalf("登录失败：%s", msg)
	}
	var me api.User
	zoe.ok("GET", "/me", nil, &me)
	if me.Name != "zoe" || me.Role != api.RoleOperator || me.Source != api.UserOidc || strings.Join(me.Projects, ",") != "asr,llm" || me.MustChangePassword {
		t.Fatalf("映射不对：%+v", me)
	}
	zoe.fails(http.StatusBadRequest, "POST", "/me/password", api.PasswordChange{OldPassword: "x", NewPassword: testPassword})
	a.fails(http.StatusBadRequest, "PUT", "/users/zoe", api.UserInput{Name: "zoe", Role: api.RoleAdmin}) // 角色由用户组决定

	// 改名、换组后仍是同一个人，角色和项目跟着更新；管理员另外加的项目保留。
	a.ok("PUT", "/users/zoe", api.UserInput{Name: "zoe", Role: api.RoleOperator, Projects: []string{"default"}}, nil)
	p.claims = map[string]any{"preferred_username": "zoe.new", "groups": "asr-team"}
	if zoe, msg = signIn(); zoe == nil {
		t.Fatal(msg)
	}
	if zoe.ok("GET", "/me", nil, &me); me.Name != "zoe" || me.Role != api.RoleViewer || strings.Join(me.Projects, ",") != "asr,default" {
		t.Fatalf("更新不对：%+v", me)
	}
	// id_token 里没有用户组时到 userinfo 里取。
	p.claims, p.info = map[string]any{"preferred_username": "zoe"}, map[string]any{"sub": "u-1", "groups": []string{"ops"}}
	if zoe, msg = signIn(); zoe == nil {
		t.Fatal(msg)
	}
	if zoe.ok("GET", "/me", nil, &me); me.Role != api.RoleOperator {
		t.Fatalf("没有用上 userinfo：%+v", me)
	}
	p.info = map[string]any{"sub": "someone-else", "groups": []string{"ops"}}
	if x, _ := signIn(); x != nil {
		t.Fatal("采信了别人的 userinfo")
	}
	p.info = nil

	// 每一种都要被拒绝。
	who := func(sub, name string) map[string]any {
		return map[string]any{"sub": sub, "preferred_username": name, "groups": []string{"ops"}}
	}
	for _, x := range []struct {
		name, want string
		claims     map[string]any
		edit       func(map[string]any)
	}{
		{"没有对应的组", "没有权限登录", map[string]any{"sub": "u-2", "preferred_username": "nobody"}, nil},
		{"同名的本地账号", "已被另一个账号使用", who("u-3", "admin"), nil},
		{"同名的另一个企业账号", "已被另一个账号使用", who("u-4", "zoe"), nil},
		{"没有用户名", "没有给出用户名", map[string]any{"sub": "u-5", "groups": []string{"ops"}}, nil},
		{"用户名不合法", "不支持的字符", who("u-6", "a b/../c"), nil},
		{"nonce 不对", "登录失败", who("u-7", "n1"), func(c map[string]any) { c["nonce"] = "other" }},
		{"受众不对", "登录失败", who("u-8", "n2"), func(c map[string]any) { c["aud"] = "other-app" }},
		{"签发者不对", "登录失败", who("u-9", "n3"), func(c map[string]any) { c["iss"] = "https://evil.test" }},
		{"已过期", "登录失败", who("u-10", "n4"), func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() }},
	} {
		p.claims, p.edit = x.claims, x.edit
		if y, msg := signIn(); y != nil || !strings.Contains(msg, x.want) {
			t.Errorf("%s：应被拒绝并提示 %q，得到 %q", x.name, x.want, msg)
		}
	}
	p.edit = nil
	p.claims, p.badKey = who("u-11", "n5"), true
	if y, _ := signIn(); y != nil {
		t.Error("签名不对也通过了")
	}
	p.badKey = false

	// state 对不上、换了浏览器：回调不通过，也不去换令牌。
	jar, _ := cookiejar.New(nil)
	x := &http.Client{Jar: jar, Transport: a.http.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := x.Get(login)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	callback := "https://" + c.addr + "/api/v1/auth/oidc/callback?code=stolen&state="
	if q := follow(t, x, callback+"wrong"); !strings.Contains(q.Get("error"), "不是从这个浏览器发起") {
		t.Errorf("state 不对时：%v", q)
	}
	u, _ := resp.Location()
	if q := c.browser(callback + url.QueryEscape(u.Query().Get("state"))); !strings.Contains(q.Get("error"), "不是从这个浏览器发起") {
		t.Errorf("没有 Cookie 时：%v", q)
	}

	// 命令行登录：回到本机端口；代码被别人拿走也换不到令牌。
	verifier := wire.NewSecret("")
	q := c.browser(login + "?port=34567&challenge=" + wire.HashKey(verifier))
	anon.fails(http.StatusUnauthorized, "POST", "/auth/oidc/exchange", api.OidcExchange{Code: q.Get("code")})
	q = c.browser(login + "?port=34567&challenge=" + wire.HashKey(verifier))
	anon.ok("POST", "/auth/oidc/exchange", api.OidcExchange{Code: q.Get("code"), Verifier: verifier}, nil)
	anon.fails(http.StatusBadRequest, "GET", "/auth/oidc/login?port=80&challenge="+wire.HashKey(verifier), nil)
	anon.fails(http.StatusBadRequest, "GET", "/auth/oidc/login?port=34567", nil)

	// 停用的人进不来，已有的会话立即失效。
	p.claims = map[string]any{"preferred_username": "zoe", "groups": []string{"ops"}}
	if zoe, msg = signIn(); zoe == nil {
		t.Fatal(msg)
	}
	a.ok("PUT", "/users/zoe", api.UserInput{Name: "zoe", Role: api.RoleOperator, Disabled: true}, nil)
	zoe.fails(http.StatusUnauthorized, "GET", "/me", nil)
	if y, msg := signIn(); y != nil || !strings.Contains(msg, "已停用") {
		t.Errorf("停用的账号：%q", msg)
	}
	// 企业身份系统停机时，本地管理员照常登录。
	p.Close()
	if q := c.browser(login); !strings.Contains(q.Get("error"), "本地账号仍可登录") {
		t.Errorf("身份系统停机时：%v", q)
	}
	c.login(AdminUser, testPassword)
	c.noLeaks("client-secret-value", "access-token-value", "leak-me")
}

func TestMapGroups(t *testing.T) {
	dn := "cn=asr-team,ou=groups,dc=example,dc=com"
	set := &api.Identity{DefaultRole: api.DefaultViewer, DefaultProjects: []string{"大家"}, GroupRules: []api.GroupRule{{Group: "guests", Role: api.RoleUser}, {Group: "asr-team", Role: api.RoleOperator, Projects: []string{"b", "a"}}, {Group: "CN=Admins, OU=Groups,DC=example,DC=com", Role: api.RoleAdmin}}}
	for _, x := range []struct {
		source   api.UserSource
		groups   []string
		role     api.Role
		projects string
	}{
		{api.UserLdap, []string{dn}, api.RoleOperator, "a,b"},
		{api.UserLdap, []string{"cn=admins,ou=groups,dc=example,dc=com", dn}, api.RoleAdmin, "a,b"},
		{api.UserLdap, []string{"cn=admins,ou=evil,dc=example,dc=com"}, api.RoleViewer, "大家"}, // 写了完整 DN 就要整个对上
		{api.UserLdap, []string{"ou=asr-team,dc=example,dc=com"}, api.RoleViewer, "大家"},
		{api.UserOidc, []string{"asr-team"}, api.RoleOperator, "a,b"},
		{api.UserOidc, []string{"ASR-team", dn}, api.RoleViewer, "大家"},
		{api.UserOidc, nil, api.RoleViewer, "大家"},
		{api.UserOidc, []string{"guests"}, api.RoleUser, ""}, // 匹配到了就不看默认的，哪怕更低
	} {
		if role, ps := mapGroups(set, x.source, x.groups); role != x.role || strings.Join(ps, ",") != x.projects {
			t.Errorf("%s %v → %s %v，应为 %s %s", x.source, x.groups, role, ps, x.role, x.projects)
		}
	}
}

// ---------- LDAP ----------

// directory 是进程内的 LDAP 服务器，只实现登录用到的绑定、查找、StartTLS。
type directory struct {
	addr, plain string
	cert        *x509.Certificate
	tc          *tls.Config

	mu      sync.Mutex
	filters []string
	noTLS   bool
	entries map[string]map[string][]string // DN → 属性
	pass    map[string]string              // DN → 密码
}

func newDirectory(t testing.TB) *directory {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	d := &directory{pass: map[string]string{}, entries: map[string]map[string][]string{}}
	d.cert, _ = x509.ParseCertificate(der)
	d.tc = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	for _, secure := range []bool{true, false} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		if secure {
			d.addr, ln = "ldaps://"+ln.Addr().String(), tls.NewListener(ln, d.tc)
		} else {
			d.plain = "ldap://" + ln.Addr().String()
		}
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go d.serve(conn, secure)
			}
		}()
	}
	return d
}

func (d *directory) serve(conn net.Conn, secure bool) {
	defer func() { _ = conn.Close() }()
	for {
		p, err := ber.ReadPacket(conn)
		if err != nil || len(p.Children) < 2 {
			return
		}
		id, op := p.Children[0].Value.(int64), p.Children[1]
		answer := func(tag ber.Tag, code uint16) {
			m := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "")
			m.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, id, ""))
			r := ber.Encode(ber.ClassApplication, ber.TypeConstructed, tag, nil, "")
			r.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, uint64(code), ""))
			r.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", ""))
			r.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", ""))
			m.AppendChild(r)
			_, _ = conn.Write(m.Bytes())
		}
		d.mu.Lock()
		switch op.Tag {
		case ldap.ApplicationBindRequest:
			dn, pw := op.Children[1].Value.(string), op.Children[2].Data.String()
			switch {
			case !secure:
				log.Panic("密码在没有加密的连接上发送了")
			case pw == "": // 真实服务器把空密码当成匿名绑定而通过
				answer(ldap.ApplicationBindResponse, 0)
			case d.pass[dn] != pw:
				answer(ldap.ApplicationBindResponse, ldap.LDAPResultInvalidCredentials)
			default:
				answer(ldap.ApplicationBindResponse, 0)
			}
		case ldap.ApplicationExtendedRequest:
			if d.noTLS {
				answer(ldap.ApplicationExtendedResponse, ldap.LDAPResultProtocolError)
				break
			}
			answer(ldap.ApplicationExtendedResponse, 0)
			conn, secure = tls.Server(conn, d.tc), true
		case ldap.ApplicationSearchRequest:
			f, _ := ldap.DecompileFilter(op.Children[6])
			base := op.Children[0].Value.(string)
			d.filters = append(d.filters, f)
			for dn, attrs := range d.entries {
				if !strings.HasSuffix(dn, base) || !d.match(op.Children[6], attrs) {
					continue
				}
				m := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "")
				m.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, id, ""))
				e := ber.Encode(ber.ClassApplication, ber.TypeConstructed, ldap.ApplicationSearchResultEntry, nil, "")
				e.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, dn, ""))
				as := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "")
				for k, vs := range attrs {
					a := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "")
					a.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, k, ""))
					set := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "")
					for _, v := range vs {
						set.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, v, ""))
					}
					a.AppendChild(set)
					as.AppendChild(a)
				}
				e.AppendChild(as)
				m.AppendChild(e)
				_, _ = conn.Write(m.Bytes())
			}
			answer(ldap.ApplicationSearchResultDone, 0)
		default:
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()
	}
}

// match 支持与、相等、存在三种条件，够判断过滤条件有没有被注入。
func (d *directory) match(f *ber.Packet, attrs map[string][]string) bool {
	switch f.Tag {
	case ldap.FilterAnd:
		for _, c := range f.Children {
			if !d.match(c, attrs) {
				return false
			}
		}
		return true
	case ldap.FilterEqualityMatch:
		for _, v := range attrs[f.Children[0].Value.(string)] {
			if strings.EqualFold(v, f.Children[1].Value.(string)) {
				return true
			}
		}
	case ldap.FilterPresent:
		return len(attrs[f.Data.String()]) > 0
	case ldap.FilterSubstrings:
		return true
	}
	return false
}

func TestLdapLogin(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	d := newDirectory(t)
	a := c.admin
	c.trust(d.cert)
	people := "ou=people,dc=example,dc=com"
	add := func(uid, pw string, groups ...string) string {
		dn := "uid=" + uid + "," + people
		d.entries[dn], d.pass[dn] = map[string][]string{"objectClass": {"person"}, "uid": {uid}, "memberOf": groups, "entryUUID": {"uuid-" + uid}}, pw
		return dn
	}
	team := "cn=asr-team,ou=groups,dc=example,dc=com"
	add("lee", "lee-password-1", team)
	add("max", "max-password-1")
	add("admin", "ldap-admin-password", team)
	d.pass["cn=finder,dc=example,dc=com"] = "finder-password-1"
	a.ok("PUT", "/secrets/ldap", api.SecretInput{Type: api.SecretOpaque, Value: "finder-password-1"}, nil)
	a.ok("POST", "/projects", api.ProjectInput{Name: "asr"}, nil)
	use := func(address string) {
		c.settings(func(g *api.GlobalSettings) {
			g.Identity = api.Identity{Ldap: api.LdapSettings{Enabled: true, Url: address, BindDn: "cn=finder,dc=example,dc=com", BindSecret: "ldap", BaseDn: people},
				GroupRules: []api.GroupRule{{Group: team, Role: api.RoleOperator, Projects: []string{"asr"}}}}
		})
	}
	for _, address := range []string{d.addr, d.plain} { // LDAPS 和 StartTLS
		use(address)
		x := c.login("lee", "lee-password-1")
		var me api.User
		if x.ok("GET", "/me", nil, &me); me.Source != api.UserLdap || me.Role != api.RoleOperator || strings.Join(me.Projects, ",") != "asr" {
			t.Fatalf("%s：映射不对 %+v", address, me)
		}
	}
	anon := &client{t: t, base: a.base, http: a.http}
	try := func(want int, name, pw string) string {
		t.Helper()
		c.s.logins = newLoginGuard() // 这里测的不是限速
		return anon.fails(want, "POST", "/login", map[string]string{"username": name, "password": pw})
	}
	try(401, "lee", "wrong")
	try(401, "lee", "")
	try(401, "ghost", "x")
	if b := try(403, "max", "max-password-1"); !strings.Contains(b, "没有权限登录") {
		t.Errorf("没有对应的组：%s", b)
	}
	try(401, "admin", "ldap-admin-password") // 本地账号只认本地密码
	// 过滤条件里的特殊字符要转义，不能用通配符猜人。
	try(401, "l*", "lee-password-1")
	try(401, "lee)(uid=*", "lee-password-1")
	d.mu.Lock()
	last := d.filters[len(d.filters)-1]
	d.mu.Unlock()
	if strings.Contains(last, "(uid=*)") {
		t.Errorf("过滤条件被注入：%s", last)
	}

	var rs []api.CheckResult
	if a.ok("POST", "/settings/test", api.SettingTest{Target: api.SettingTestTargetLdap, Name: "lee"}, &rs); len(rs) != 2 || !rs[1].Ok || !strings.Contains(rs[1].Message, "角色 运维，项目 asr") {
		t.Errorf("测试连接：%+v", rs)
	}

	// 用反向查找的方式取用户组。
	d.mu.Lock()
	d.entries[team] = map[string][]string{"cn": {"asr-team"}, "member": {"uid=max," + people}}
	d.mu.Unlock()
	c.settings(func(g *api.GlobalSettings) { g.Identity.Ldap.GroupBaseDn = "ou=groups,dc=example,dc=com" })
	c.login("max", "max-password-1")

	// 服务器不支持 StartTLS 时不会退回明文；停机时本地管理员照常登录，提示不是密码错误。
	d.mu.Lock()
	d.noTLS = true
	d.mu.Unlock()
	use(d.plain)
	try(503, "lee", "lee-password-1")
	use("ldaps://127.0.0.1:1")
	if b := try(503, "lee", "lee-password-1"); !strings.Contains(b, "本地账号仍可登录") {
		t.Errorf("停机时的提示：%s", b)
	}
	c.login(AdminUser, testPassword)
	c.noLeaks("lee-password-1", "finder-password-1", "ldap-admin-password")
}

func TestIdentitySettingsAreChecked(t *testing.T) {
	t.Parallel()
	c := newCluster(t, nil)
	var g api.GlobalSettings
	c.admin.ok("GET", "/settings", nil, &g)
	for name, x := range map[string]api.Identity{
		"issuer 不是 https": {Oidc: api.OidcSettings{Enabled: true, Issuer: "http://idp", ClientId: "x"}},
		"缺 clientId":      {Oidc: api.OidcSettings{Enabled: true, Issuer: "https://idp"}},
		"LDAP 协议不对":       {Ldap: api.LdapSettings{Enabled: true, Url: "http://ldap", BaseDn: "dc=x"}},
		"过滤条件没有用户名":       {Ldap: api.LdapSettings{Enabled: true, Url: "ldaps://ldap", BaseDn: "dc=x", UserFilter: "(uid=admin)"}},
		"过滤条件语法不对":        {Ldap: api.LdapSettings{Enabled: true, Url: "ldaps://ldap", BaseDn: "dc=x", UserFilter: "(uid={username}"}},
		"默认就是管理员":         {DefaultRole: "admin"},
		"默认项目没有默认角色":      {DefaultProjects: []string{"default"}},
		"角色不存在":           {GroupRules: []api.GroupRule{{Group: "a", Role: "root"}}},
	} {
		g.Identity = x
		if code, b := c.admin.do("PUT", "/settings", g); code != http.StatusBadRequest {
			t.Errorf("%s：应被拒绝，得到 %d %s", name, code, b)
		}
	}
	// 最后一个本地管理员不能停用或降级。
	c.admin.fails(http.StatusBadRequest, "PUT", "/users/admin", api.UserInput{Name: "admin", Role: api.RoleViewer})
	c.admin.fails(http.StatusBadRequest, "DELETE", "/users/admin", nil)
}

// 允许下载图片的域名：统一写法、拒绝写错的，保存后网关马上拿到。
func TestMediaDomains(t *testing.T) { // 2-I1
	t.Parallel()
	c := newCluster(t, nil)
	var g api.GlobalSettings
	c.admin.ok("GET", "/settings", nil, &g)
	if len(g.MediaDomains) != 0 {
		t.Fatal("默认应该不允许任何域名", g.MediaDomains)
	}
	for _, bad := range []string{"https://a.com", "a.com/x", "a.com:8000", "*.a.com", "a b.com", "u@a.com", "a.com.", "a%2ecom", "."} {
		g.MediaDomains = []string{bad}
		if code, b := c.admin.do("PUT", "/settings", g); code != http.StatusBadRequest {
			t.Errorf("%s 应被拒绝：%d %s", bad, code, b)
		}
	}
	g.MediaDomains = []string{" IMG.example.com ", "", "img.example.com", "10.0.0.8"}
	c.admin.ok("PUT", "/settings", g, nil)
	want := []string{"10.0.0.8", "img.example.com"}
	c.admin.ok("GET", "/settings", nil, &g)
	if !slices.Equal(g.MediaDomains, want) {
		t.Fatal(g.MediaDomains)
	}
	eventually(t, 5*time.Second, "下发给网关", func() bool {
		c.s.gateways.mu.Lock()
		defer c.s.gateways.mu.Unlock()
		v := c.s.gateways.views[""]
		return v != nil && slices.Equal(v.snapshot.GetMediaDomains(), want)
	})
}

func poolOf(d *directory) *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(d.cert)
	return p
}

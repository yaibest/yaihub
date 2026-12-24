// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/wire"
)

// TestSSOLogin 用假的控制面核对命令行登录：随机数只在换令牌时才拿出来，并且和地址里的摘要对得上。
func TestSSOLogin(t *testing.T) {
	var challenge string
	ca, err := pki.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.ServerCert(nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/methods":
			_ = json.NewEncoder(w).Encode(api.LoginMethods{Oidc: "公司账号"})
		case "/api/v1/auth/oidc/exchange":
			var in api.OidcExchange
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.Code != "one-time" || wire.HashKey(in.Verifier) != challenge {
				w.WriteHeader(401)
				_ = json.NewEncoder(w).Encode(api.Error{Code: "unauthorized", Message: "登录代码无效"})
				return
			}
			_ = json.NewEncoder(w).Encode(api.LoginResult{Token: "ys-test"})
		}
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()
	for _, x := range []struct{ query, token, fail string }{{"code=one-time", "ys-test", ""}, {"code=other", "", "登录代码无效"}, {"error=" + url.QueryEscape("没有权限登录"), "", "没有权限登录"}} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		old := os.Stderr
		os.Stderr = w
		type result struct {
			r   api.LoginResult
			err error
		}
		done := make(chan result, 1)
		go func() {
			defer func() { _ = w.Close() }() // 出错时让下面的读取结束，不会一直等
			res, err := ssoLogin(context.Background(), &session{Server: srv.URL, Fingerprint: ca.Fingerprint()})
			done <- result{res, err}
		}()
		var u *url.URL
		for sc := bufio.NewScanner(r); u == nil; {
			if !sc.Scan() {
				os.Stderr = old
				t.Fatalf("没有打印登录地址：%v", (<-done).err)
			}
			if strings.HasPrefix(sc.Text(), srv.URL) {
				u, _ = url.Parse(sc.Text())
			}
		}
		os.Stderr = old
		challenge = u.Query().Get("challenge")
		resp, err := http.Get("http://127.0.0.1:" + u.Query().Get("port") + "/?" + x.query)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		got := <-done
		if got.r.Token != x.token || (x.fail == "") != (got.err == nil) || (got.err != nil && !strings.Contains(got.err.Error(), x.fail)) {
			t.Errorf("%s → %q %v", x.query, got.r.Token, got.err)
		}
	}
}

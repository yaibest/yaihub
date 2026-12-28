// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pki"
)

// session 是登录后保存在本机的信息。
type session struct {
	Server      string `json:"server"`
	Fingerprint string `json:"caSha256,omitempty"` // 空表示按系统信任的 CA 校验
	Token       string `json:"token"`
}

func sessionPath() (string, error) {
	if p := os.Getenv("YAIHUB_CONFIG"); p != "" {
		return p, nil
	}
	d, err := os.UserConfigDir()
	return filepath.Join(d, "yaihub", "config.json"), err
}

func (s *session) save() error {
	p, err := sessionPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	return os.WriteFile(p, b, 0o600)
}

func loadSession() (*session, error) {
	s := &session{}
	p, err := sessionPath()
	if err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(p); err == nil {
		if err := json.Unmarshal(b, s); err != nil {
			return nil, fmt.Errorf("%s 格式不对：%w", p, err)
		}
	}
	s.Server, s.Token, s.Fingerprint = env("YAIHUB_SERVER", s.Server), env("YAIHUB_TOKEN", s.Token), env("YAIHUB_CA_SHA256", s.Fingerprint)
	if s.Server == "" || s.Token == "" {
		return nil, errors.New("还没有登录，请先运行 yaihub login https://控制面地址:8080。在流水线里不用登录，设好环境变量 YAIHUB_SERVER 和 YAIHUB_TOKEN（服务账号的令牌）")
	}
	return s, nil
}

func (s *session) tls() *tls.Config {
	if s.Fingerprint != "" {
		return pki.PinnedConfig(s.Fingerprint)
	}
	return &tls.Config{MinVersion: tls.VersionTLS12}
}

func (s *session) http(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: s.tls()}}
}

type apiErr struct{ body api.Error }

func (e *apiErr) Error() string { return e.body.Message }

func (s *session) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	raw, isRaw := in.([]byte) // 原样上传的文件
	if isRaw {
		body = bytes.NewReader(raw)
	} else if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Server+"/api/v1"+path, body)
	if err != nil {
		return err
	}
	if isRaw {
		req.Header.Set("Content-Type", "application/octet-stream")
	} else if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	resp, err := s.http(2 * time.Minute).Do(req)
	if err != nil {
		return fmt.Errorf("连不上控制面：%w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		e := &apiErr{}
		if json.Unmarshal(b, &e.body) != nil || e.body.Message == "" {
			return fmt.Errorf("控制面返回 HTTP %d", resp.StatusCode)
		}
		return e
	}
	if out != nil && len(b) > 0 {
		reflect.ValueOf(out).Elem().SetZero() // 返回里省略的字段是零值，不能留着上一次的
		return json.Unmarshal(b, out)
	}
	return nil
}

func esc(s string) string { return url.PathEscape(s) }

var stdin = bufio.NewReader(os.Stdin)

func ask(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	l, err := stdin.ReadString('\n')
	if err != nil && l == "" {
		return "", err
	}
	return strings.TrimSpace(l), nil
}

func askSecret(prompt string) (string, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return ask("")
	}
	fmt.Fprint(os.Stderr, prompt)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	return string(b), err
}

func confirm(yes bool, prompt string) error {
	if yes {
		return nil
	}
	a, err := ask(prompt + " [y/N] ")
	if err != nil {
		return errors.New("需要确认；非交互环境请加 --yes")
	}
	if a != "y" && a != "Y" && a != "yes" {
		return errors.New("已取消")
	}
	return nil
}

func table(head string, rows func(add func(...any))) {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, head)
	rows(func(c ...any) {
		for i, x := range c {
			if i > 0 {
				_, _ = fmt.Fprint(w, "\t")
			}
			if s := fmt.Sprint(x); s == "" {
				_, _ = fmt.Fprint(w, "-")
			} else {
				_, _ = fmt.Fprint(w, s)
			}
		}
		_, _ = fmt.Fprintln(w)
	})
	_ = w.Flush()
}

func init() {
	register(
		command{"login", "https://控制面地址:8080 [--sso]", "登录控制面", runLogin},
		command{"logout", "", "退出登录", func(ctx context.Context, fs *flag.FlagSet, args []string) error {
			if _, err := parse(fs, args, 0, 0); err != nil {
				return err
			}
			s, err := loadSession()
			if err != nil {
				return err
			}
			err = s.call(ctx, "POST", "/logout", nil, nil)
			s.Token = ""
			return errors.Join(err, s.save())
		}},
		command{"passwd", "", "修改自己的密码", func(ctx context.Context, fs *flag.FlagSet, args []string) error {
			if _, err := parse(fs, args, 0, 0); err != nil {
				return err
			}
			s, err := loadSession()
			if err != nil {
				return err
			}
			return changePassword(ctx, s, "")
		}},
	)
}

func changePassword(ctx context.Context, s *session, old string) (err error) {
	if old == "" {
		if old, err = askSecret("当前密码："); err != nil {
			return err
		}
	}
	p, err := askSecret("新密码（至少 8 位）：")
	if err != nil {
		return err
	}
	q, err := askSecret("再输入一次：")
	if err != nil {
		return err
	}
	if p != q {
		return errors.New("两次输入不一致")
	}
	if err := s.call(ctx, "POST", "/me/password", api.PasswordChange{OldPassword: old, NewPassword: p}, nil); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "密码已修改")
	return nil
}

func runLogin(ctx context.Context, fs *flag.FlagSet, args []string) error {
	user := fs.String("u", "admin", "用户名")
	sso := fs.Bool("sso", false, "用企业账号在浏览器里登录")
	fp := fs.String("ca-sha256", "", "控制面 CA 的指纹；控制面启动日志里有")
	pos, err := parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	u, err := url.Parse(strings.TrimRight(pos[0], "/"))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("地址应以 https:// 开头，例如 https://10.0.0.1:8080")
	}
	s := &session{Server: u.String(), Fingerprint: *fp}
	if *fp == "" {
		if err := s.trust(ctx, u); err != nil {
			return err
		}
	}
	if *sso {
		r, err := ssoLogin(ctx, s)
		if err != nil {
			return err
		}
		s.Token = r.Token
		if err := s.save(); err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "已登录")
		return nil
	}
	p := os.Getenv("YAIHUB_PASSWORD")
	if p == "" {
		if p, err = askSecret("密码："); err != nil {
			return err
		}
	}
	var r api.LoginResult
	if err := s.call(ctx, "POST", "/login", map[string]string{"username": *user, "password": p}, &r); err != nil {
		return err
	}
	s.Token = r.Token
	if err := s.save(); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "已登录")
	if r.MustChangePassword {
		fmt.Fprintln(os.Stderr, "首次登录需要修改密码。")
		return changePassword(ctx, s, p)
	}
	return nil
}

// trust 先按系统信任的 CA 校验；不行时给出内部 CA 的指纹，由用户核对。
func (s *session) trust(ctx context.Context, u *url.URL) error {
	host := u.Host
	if u.Port() == "" {
		host += ":443"
	}
	d := &tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS12}}
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := d.DialContext(c, "tcp", host)
	if err == nil {
		return conn.Close()
	}
	var ce *tls.CertificateVerificationError
	if !errors.As(err, &ce) {
		return fmt.Errorf("连不上控制面：%w", err)
	}
	d.Config = &tls.Config{ServerName: pki.ServerName, InsecureSkipVerify: true} //nolint:gosec // 只取证书给用户核对，不发送任何内容
	if conn, err = d.DialContext(c, "tcp", host); err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	for _, x := range conn.(*tls.Conn).ConnectionState().PeerCertificates {
		if x.IsCA {
			s.Fingerprint = pki.Fingerprint(x)
		}
	}
	if s.Fingerprint == "" {
		return errors.New("对方的证书不受信任，也不是 yaihub 的内部证书")
	}
	return confirm(false, "控制面使用内部证书，CA 指纹是：\n  "+s.Fingerprint+"\n请与控制面启动日志里的 ca_sha256 核对。信任它吗？")
}

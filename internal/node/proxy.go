// SPDX-License-Identifier: Apache-2.0

package node

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// proxy 是只在本机监听的转发代理，下载器的流量全部经过它：限速、串接上游代理、只放行配置好的域名。
// 加密连接只转发，不解密。
type proxy struct {
	ln   net.Listener
	auth string

	mu      sync.Mutex
	cfg     proxyConfig
	limit   *rate.Limiter
	visited map[string]bool
}

type proxyConfig struct {
	hosts      []string // 允许的域名；以 *. 开头表示包括所有子域名
	httpProxy  string
	httpsProxy string
	noProxy    string
	bytesPerS  int64
}

const (
	proxyDialTimeout = 30 * time.Second
	proxyIdle        = 5 * time.Minute
	proxyChunk       = 32 << 10
)

// newProxy 启动代理。
func newProxy() (*proxy, error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("启动本地转发代理失败：%w", err)
	}
	p := &proxy{ln: ln, auth: randHex(16), visited: map[string]bool{}}
	p.configure(proxyConfig{})
	srv := &http.Server{Handler: http.HandlerFunc(p.serve), ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return p, nil
}

// url 是交给下载器的代理地址，带随机密码，本机其他程序不能借用。
func (p *proxy) url() string { return "http://yaihub:" + p.auth + "@" + p.ln.Addr().String() }

func (p *proxy) close() { _ = p.ln.Close() }

func (p *proxy) configure(c proxyConfig) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.limit == nil || p.cfg.bytesPerS != c.bytesPerS {
		p.limit = nil
		if c.bytesPerS > 0 {
			p.limit = rate.NewLimiter(rate.Limit(c.bytesPerS), max(proxyChunk, int(c.bytesPerS/4)))
		}
	}
	p.cfg = c
}

func (p *proxy) snapshot() (proxyConfig, *rate.Limiter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg, p.limit
}

func hostAllowed(host string, allowed []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, a := range allowed {
		a = strings.ToLower(a)
		if s, ok := strings.CutPrefix(a, "*."); ok {
			if host == s || strings.HasSuffix(host, "."+s) {
				return true
			}
		} else if host == a {
			return true
		}
	}
	return false
}

// upstream 返回访问 host 应走的上游代理；空表示直连。
func (c proxyConfig) upstream(host string, tls bool) (*url.URL, error) {
	s := c.httpProxy
	if tls && c.httpsProxy != "" || s == "" {
		s = c.httpsProxy
	}
	if s == "" {
		return nil, nil
	}
	for _, n := range strings.Split(c.noProxy, ",") {
		n = strings.TrimPrefix(strings.TrimSpace(n), "*")
		if n == "" {
			continue
		}
		if _, cidr, err := net.ParseCIDR(n); err == nil {
			if ip := net.ParseIP(host); ip != nil && cidr.Contains(ip) {
				return nil, nil
			}
			continue
		}
		if host == strings.TrimPrefix(n, ".") || strings.HasSuffix(host, "."+strings.TrimPrefix(n, ".")) {
			return nil, nil
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return nil, errors.New("上游代理地址不合法")
	}
	return u, nil
}

func (p *proxy) serve(w http.ResponseWriter, r *http.Request) {
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("yaihub:"+p.auth))
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Proxy-Authorization")), []byte(want)) != 1 {
		w.Header().Set("Proxy-Authenticate", "Basic")
		http.Error(w, "需要代理密码", http.StatusProxyAuthRequired)
		return
	}
	cfg, _ := p.snapshot()
	target := r.Host
	if r.Method != http.MethodConnect {
		target = r.URL.Host
	}
	host := target
	if h, _, err := net.SplitHostPort(target); err == nil {
		host = h
	}
	if !hostAllowed(host, cfg.hosts) {
		slog.Warn("下载器访问了不在允许列表里的地址", "host", host)
		http.Error(w, fmt.Sprintf("地址 %s 不在允许的下载域名里；需要时请在环境配置的 downloadAllowHosts 里加上", host), http.StatusForbidden)
		return
	}
	p.mu.Lock()
	if !p.visited[host] {
		p.visited[host] = true
		slog.Info("下载器访问", "host", host)
	}
	p.mu.Unlock()
	up, err := cfg.upstream(host, r.Method == http.MethodConnect)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if r.Method == http.MethodConnect {
		p.tunnel(w, r, target, up)
		return
	}
	p.forward(w, r, up)
}

// limited 按令牌桶限速读取。
type limited struct {
	r   io.Reader
	ctx context.Context
	p   *proxy
}

func (l *limited) Read(b []byte) (int, error) {
	if len(b) > proxyChunk {
		b = b[:proxyChunk]
	}
	n, err := l.r.Read(b)
	if n > 0 {
		// 每次都取最新的限速器，运行中修改限速立即生效。
		if _, lim := l.p.snapshot(); lim != nil {
			if e := lim.WaitN(l.ctx, n); e != nil && err == nil {
				err = e
			}
		}
	}
	return n, err
}

func (p *proxy) forward(w http.ResponseWriter, r *http.Request, up *url.URL) {
	t := &http.Transport{DialContext: (&net.Dialer{Timeout: proxyDialTimeout}).DialContext, ResponseHeaderTimeout: 2 * time.Minute, DisableKeepAlives: true, DisableCompression: true}
	if up != nil {
		t.Proxy = http.ProxyURL(up)
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.Header.Del("Proxy-Authorization")
	out.Header.Del("Proxy-Connection")
	resp, err := t.RoundTrip(out)
	if err != nil {
		http.Error(w, "转发失败："+err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for k, vs := range resp.Header {
		w.Header()[k] = vs
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, &limited{resp.Body, r.Context(), p})
}

func dialTunnel(ctx context.Context, target string, up *url.URL) (net.Conn, error) {
	d := &net.Dialer{Timeout: proxyDialTimeout}
	if up == nil {
		return d.DialContext(ctx, "tcp", target)
	}
	addr := up.Host
	if up.Port() == "" {
		addr = net.JoinHostPort(up.Hostname(), map[string]string{"https": "443"}[up.Scheme])
		if up.Scheme != "https" {
			addr = net.JoinHostPort(up.Hostname(), "80")
		}
	}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("连接上游代理失败：%w", err)
	}
	_ = c.SetDeadline(time.Now().Add(proxyDialTimeout))
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: http.Header{}}
	if u := up.User; u != nil {
		pw, _ := u.Password()
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.Username()+":"+pw)))
	}
	br := bufio.NewReader(c)
	err = req.Write(c)
	var resp *http.Response
	if err == nil {
		resp, err = http.ReadResponse(br, req) //nolint:bodyclose // CONNECT 的响应没有正文
	}
	if err == nil && resp.StatusCode != http.StatusOK {
		err = errors.New(resp.Status)
	}
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("上游代理拒绝连接：%w", err)
	}
	_ = c.SetDeadline(time.Time{})
	return c, nil
}

func (p *proxy) tunnel(w http.ResponseWriter, r *http.Request, target string, up *url.URL) {
	dst, err := dialTunnel(r.Context(), target, up)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = dst.Close() }()
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "不支持", http.StatusInternalServerError)
		return
	}
	src, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = src.Close() }()
	if _, err := src.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		_, _ = io.Copy(dst, buf)
	}()
	go func() {
		defer cancel()
		_, _ = io.Copy(src, &idle{&limited{dst, ctx, p}, dst})
	}()
	<-ctx.Done()
}

// idle 让长时间没有数据的连接超时。
type idle struct {
	r io.Reader
	c net.Conn
}

func (i *idle) Read(b []byte) (int, error) {
	_ = i.c.SetReadDeadline(time.Now().Add(proxyIdle))
	return i.r.Read(b)
}

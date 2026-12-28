// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/version"
	"github.com/yaibest/yaihub/internal/wire"
)

const joinRetries = 10

// rpcTimeout 是一次请求等控制面回答的时间。变量形式便于测试改短。
var rpcTimeout = 20 * time.Second

// serverAddr 把控制面网址变成 host:port。
func serverAddr(server string) (hostport, host string, err error) {
	u, err := url.Parse(server)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", "", fmt.Errorf("控制面地址 %q 不合法，应为 https://主机:端口", server)
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(u.Hostname(), port), u.Hostname(), nil
}

// splitServers 拆开逗号分隔的控制面地址，去掉空项和重复项。
func splitServers(in ...string) []string {
	var out []string
	for _, s := range strings.Split(strings.Join(in, ","), ",") {
		s = strings.TrimSuffix(strings.TrimSpace(s), "/")
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func dial(server string, tc *tls.Config) (*grpc.ClientConn, error) {
	hp, _, err := serverAddr(server)
	if err != nil {
		return nil, err
	}
	// passthrough：不使用代理环境变量，控制面必须直接可达。
	return grpc.NewClient("passthrough:///"+hp, grpc.WithTransportCredentials(credentials.NewTLS(tc)), grpc.WithNoProxy(),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20)),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 10 * time.Second, Timeout: 10 * time.Second, PermitWithoutStream: true}))
}

// EnsureJoined 读取已有身份；没有时用令牌加入。
func (a *Agent) EnsureJoined(ctx context.Context) error {
	var id Identity
	err := readJSON(a.d.identity(), &id)
	switch {
	case err == nil:
		a.mu.Lock()
		a.id = &id
		a.mu.Unlock()
		slog.Info("使用已有的节点身份", "node", id.Name, "server", id.Server)
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return err
	case a.opt.Server == "" || a.opt.Token == "" || a.opt.CASHA256 == "":
		return errors.New("节点还没有加入集群：请使用控制台生成的加入命令，它带有 --server、--token 和 --ca-sha256")
	}
	return a.join(ctx)
}

// nodeName 把主机名改成合法的节点名：转成小写，其他字符换成 -，去掉开头和结尾的符号，最长 63 个字符。
func nodeName(host string) string {
	name := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(host))
	name = strings.TrimLeft(name, "._-")
	return strings.TrimRight(name[:min(len(name), 63)], "._-")
}

func (a *Agent) join(ctx context.Context) error {
	name := a.opt.Name
	if name == "" {
		h, err := os.Hostname()
		if err != nil {
			return err
		}
		name = nodeName(h)
	}
	csr, key, err := pki.NewCSR(name)
	if err != nil {
		return err
	}
	// 重新加入时，还知道清单里的其他控制面实例。
	servers := splitServers(append([]string{a.opt.Server}, a.servers()...)...)
	for _, s := range servers {
		if _, _, err := serverAddr(s); err != nil {
			return err
		}
	}
	var r *pb.JoinResponse
	for i := 1; ; i++ {
		err := eachServer(ctx, servers, pki.PinnedConfig(a.opt.CASHA256), func(c context.Context, cl pb.NodeServiceClient) (err error) {
			r, err = cl.Join(c, &pb.JoinRequest{Token: a.opt.Token, NodeName: name, CsrPem: csr, AgentVersion: version.Version, ReplicaPorts: a.opt.ReplicaPorts, DistPorts: a.opt.DistPorts})
			return err
		})
		if err == nil {
			break
		}
		// 指纹不一致、证书不对时，重试没有意义。
		bad := strings.Contains(status.Convert(err).Message(), "authentication handshake failed")
		if c := status.Code(err); bad || (c != codes.Unavailable && c != codes.DeadlineExceeded) || i >= joinRetries || ctx.Err() != nil {
			return fmt.Errorf("加入集群失败：%s", status.Convert(err).Message())
		}
		slog.Warn("连接控制面失败，稍后重试", "err", status.Convert(err).Message())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(jitter(3 * time.Second)):
		}
	}
	id := &Identity{Server: a.opt.Server, Name: name, Cert: string(r.CertPem), Key: string(key), CA: string(r.CaPem), TokenHash: wire.HashKey(a.opt.Token)}
	return a.saveIdentity(id)
}

// eachServer 依次向各个控制面实例发请求，直到有一个不是“暂时不可用”。备用实例总是返回“不可用”。
func eachServer(ctx context.Context, servers []string, tc *tls.Config, call func(context.Context, pb.NodeServiceClient) error) error {
	err := errors.New("没有控制面地址")
	for _, s := range servers {
		var conn *grpc.ClientConn
		if conn, err = dial(s, tc); err != nil {
			continue
		}
		c, cancel := context.WithTimeout(ctx, rpcTimeout)
		err = call(c, pb.NewNodeServiceClient(conn))
		cancel()
		_ = conn.Close()
		if c := status.Code(err); err == nil || (c != codes.Unavailable && c != codes.DeadlineExceeded) || ctx.Err() != nil {
			return err
		}
	}
	return err
}

func (a *Agent) saveIdentity(id *Identity) error {
	if _, err := id.tls(); err != nil {
		return fmt.Errorf("控制面返回的证书不可用：%w", err)
	}
	if err := writeJSON(a.d.identity(), id, 0o600); err != nil {
		return fmt.Errorf("保存节点身份失败：%w", err)
	}
	a.mu.Lock()
	a.id = id
	a.mu.Unlock()
	slog.Info("已取得节点证书", "node", id.Name)
	return nil
}

func (id *Identity) tls() (*tls.Config, error) {
	c, err := tls.X509KeyPair([]byte(id.Cert), []byte(id.Key))
	if err != nil {
		return nil, err
	}
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM([]byte(id.CA)) {
		return nil, errors.New("CA 证书格式不对")
	}
	return &tls.Config{ServerName: pki.ServerName, RootCAs: p, Certificates: []tls.Certificate{c}, MinVersion: tls.VersionTLS12}, nil
}

// needRenew 在剩余有效期不足三分之一时为真。
func needRenew(certPEM string, now time.Time) bool {
	b, _ := pem.Decode([]byte(certPEM))
	if b == nil {
		return false
	}
	c, err := x509.ParseCertificate(b.Bytes)
	return err == nil && c.NotAfter.Sub(now) < c.NotAfter.Sub(c.NotBefore)/3
}

func (a *Agent) renewLoop(ctx context.Context) {
	for wait := time.Minute; ; wait = time.Hour {
		select {
		case <-ctx.Done():
			return
		case <-time.After(jitter(wait)):
		}
		if id := a.identity(); needRenew(id.Cert, time.Now()) {
			if err := a.renew(ctx); err != nil {
				a.event(api.LevelWarn, "", "CertRenewFailed", "节点证书续期失败，一小时后重试："+err.Error())
			}
		}
	}
}

// renew 换新证书。旧证书在新证书第一次使用前仍有效，所以中途失败不会失联。
func (a *Agent) renew(ctx context.Context) error {
	id := a.identity()
	tc, err := id.tls()
	if err != nil {
		return err
	}
	csr, key, err := pki.NewCSR(id.Name)
	if err != nil {
		return err
	}
	var r *pb.JoinResponse
	if err := eachServer(ctx, a.servers(), tc, func(c context.Context, cl pb.NodeServiceClient) (err error) {
		r, err = cl.Renew(c, &pb.RenewRequest{CsrPem: csr})
		return err
	}); err != nil {
		return errors.New(status.Convert(err).Message())
	}
	id.Cert, id.Key, id.CA = string(r.CertPem), string(key), string(r.CaPem)
	return a.saveIdentity(&id)
}

// probeServer 访问控制面的健康检查，返回延迟和时间差（本机减去控制面）。
func probeServer(ctx context.Context, server string, tc *tls.Config) (latency, skew time.Duration, err error) {
	hp, _, err := serverAddr(server)
	if err != nil {
		return 0, 0, err
	}
	t := &http.Transport{TLSClientConfig: tc.Clone(), DisableKeepAlives: true}
	defer t.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+hp+"/healthz", nil)
	if err != nil {
		return 0, 0, err
	}
	start := time.Now()
	resp, err := t.RoundTrip(req)
	if err != nil {
		return 0, 0, err
	}
	_ = resp.Body.Close()
	latency = time.Since(start)
	if d, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		// Date 只精确到秒，取这一秒的中点。
		skew = start.Add(latency / 2).Sub(d.Add(500 * time.Millisecond))
	}
	return latency, skew, nil
}

// Joined 判断本机是否已有节点身份。
func (a *Agent) Joined() bool { _, err := os.Stat(a.d.identity()); return err == nil }

// SPDX-License-Identifier: Apache-2.0

// Package pki 管理控制面的内部 CA，以及由它签发的服务端证书和节点证书。
package pki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ServerName 是节点代理和网关连接控制面时使用的固定名字。
// 控制面据此返回内部证书，与企业自己的对外证书互不影响。
const ServerName = "control-plane.yaihub.internal"

const (
	caLife   = 20 * 365 * 24 * time.Hour
	leafLife = 365 * 24 * time.Hour
)

// CA 是内部证书颁发机构。
type CA struct {
	Cert *x509.Certificate
	key  crypto.Signer
	PEM  []byte
}

// LoadOrCreate 从目录读取 CA，不存在时新建。私钥文件只有控制面能读。
func LoadOrCreate(dir string) (*CA, error) {
	crtPath, keyPath := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	crt, err1 := os.ReadFile(crtPath)
	key, err2 := os.ReadFile(keyPath)
	if err1 == nil && err2 == nil {
		return parse(crt, key)
	}
	if !errors.Is(err1, os.ErrNotExist) || !errors.Is(err2, os.ErrNotExist) {
		return nil, fmt.Errorf("CA 文件不完整，请从备份恢复 %s：%w", dir, errors.Join(err1, err2))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "yaihub CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(caLife),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, k.Public(), k)
	if err != nil {
		return nil, err
	}
	crt = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if key, err = EncodeKey(k); err != nil {
		return nil, err
	}
	if err := os.WriteFile(keyPath, key, 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(crtPath, crt, 0o644); err != nil {
		return nil, err
	}
	return parse(crt, key)
}

func parse(crt, key []byte) (*CA, error) {
	pair, err := tls.X509KeyPair(crt, key)
	if err != nil {
		return nil, fmt.Errorf("读取 CA 失败：%w", err)
	}
	c, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	return &CA{Cert: c, key: pair.PrivateKey.(crypto.Signer), PEM: crt}, nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	return n
}

// EncodeKey 把私钥编码为 PEM。
func EncodeKey(k crypto.Signer) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// Fingerprint 是 CA 证书的 SHA-256，写在节点加入命令里。
func (c *CA) Fingerprint() string { return Fingerprint(c.Cert) }

// Fingerprint 计算证书指纹。
func Fingerprint(c *x509.Certificate) string {
	s := sha256.Sum256(c.Raw)
	return hex.EncodeToString(s[:])
}

// Pool 返回只含本 CA 的证书池。
func (c *CA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(c.Cert)
	return p
}

// ServerCert 签发服务端证书，链里带上 CA，供首次连接的节点核对指纹。
func (c *CA) ServerCert(hosts []string) (*tls.Certificate, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "yaihub"}, DNSNames: []string{ServerName, "localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(leafLife),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tpl.IPAddresses = append(tpl.IPAddresses, ip)
		} else if h != "" {
			tpl.DNSNames = append(tpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, c.Cert, k.Public(), c.key)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der, c.Cert.Raw}, PrivateKey: k}, nil
}

// SignNode 用节点提交的证书请求签发客户端证书，返回 PEM 和序列号。名字由控制面决定，不采信请求里的内容。
func (c *CA) SignNode(csrPEM []byte, node string) (certPEM []byte, serialHex string, err error) {
	b, _ := pem.Decode(csrPEM)
	if b == nil {
		return nil, "", errors.New("证书请求不是 PEM 格式")
	}
	csr, err := x509.ParseCertificateRequest(b.Bytes)
	if err != nil {
		return nil, "", err
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, "", err
	}
	tpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: node, OrganizationalUnit: []string{"node"}},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(leafLife),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, c.Cert, csr.PublicKey, c.key)
	if err != nil {
		return nil, "", err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), tpl.SerialNumber.Text(16), nil
}

// NewCSR 生成私钥和证书请求。
func NewCSR(node string) (csrPEM, keyPEM []byte, err error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: node}}, k)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err = EncodeKey(k)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), keyPEM, err
}

// PinnedConfig 用于首次加入：只信任指纹匹配的 CA，并要求对方证书由它签发、用途是服务端。
// 节点证书的用途是客户端，所以拿到节点证书的人不能冒充控制面。
func PinnedConfig(fingerprint string) *tls.Config {
	want := strings.ToLower(strings.TrimPrefix(fingerprint, "sha256:"))
	return &tls.Config{
		MinVersion: tls.VersionTLS12, ServerName: ServerName,
		InsecureSkipVerify: true, //nolint:gosec // 由 VerifyConnection 按指纹校验
		VerifyConnection: func(cs tls.ConnectionState) error {
			for _, c := range cs.PeerCertificates {
				if c.IsCA && Fingerprint(c) == want {
					pool := x509.NewCertPool()
					pool.AddCert(c)
					_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: pool, DNSName: ServerName, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
					return err
				}
			}
			return errors.New("控制面的 CA 指纹与加入命令里的不一致：请确认地址是否正确，或在控制台重新生成加入命令")
		},
	}
}

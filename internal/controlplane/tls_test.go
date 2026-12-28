// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/test/simnode"
)

// 用企业自己的证书时，浏览器看到它，节点代理仍按内部 CA 校验；换证书不用重启。
func TestCustomCertificate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	corp, err := pki.LoadOrCreate(filepath.Join(dir, "corp"))
	if err != nil {
		t.Fatal(err)
	}
	crt, key := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	write := func() string {
		t.Helper()
		c, err := corp.ServerCert([]string{"yaihub.corp"})
		if err != nil {
			t.Fatal(err)
		}
		var b []byte
		for _, x := range c.Certificate {
			b = append(b, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: x})...)
		}
		k, err := pki.EncodeKey(c.PrivateKey.(crypto.Signer))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(key, k, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(crt, b, 0o600); err != nil {
			t.Fatal(err)
		}
		x, err := x509.ParseCertificate(c.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		return x.SerialNumber.String()
	}
	first := write()
	c := newCluster(t, func(x *Config) { x.TLSCert, x.TLSKey = crt, key })
	serial := func() string {
		t.Helper()
		conn, err := tls.Dial("tcp", c.addr, &tls.Config{RootCAs: corp.Pool(), ServerName: "yaihub.corp", MinVersion: tls.VersionTLS12})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		return conn.ConnectionState().PeerCertificates[0].SerialNumber.String()
	}
	if serial() != first {
		t.Fatal("没有使用企业证书")
	}
	n := c.node(simnode.Config{Name: "gpu-01", Devices: 1})
	eventually(t, 5*time.Second, "节点用内部 CA 连上", func() bool { return n.Manifest() != nil })
	second := write()
	eventually(t, 15*time.Second, "换上新证书", func() bool { return serial() == second })

	r := prometheus.NewRegistry() // 2-K4：指标里有两张证书的到期时间
	r.MustRegister(serverMeters{c.s})
	fams, err := r.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, f := range fams {
		if f.GetName() == "yaihub_server_certificate_expiry_timestamp_seconds" {
			for _, m := range f.GetMetric() {
				got[m.GetLabel()[0].GetValue()] = m.GetGauge().GetValue()
			}
		}
	}
	leaf, err := c.s.cert.Get()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["ca"] != float64(c.s.ca.Cert.NotAfter.Unix()) || got["console"] != float64(leaf.Leaf.NotAfter.Unix()) {
		t.Errorf("证书的到期时间：%v", got)
	}
}

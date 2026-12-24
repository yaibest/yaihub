// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"time"
)

// certificate 从文件加载证书，文件变化后自动换上新的，不用重启，也不影响已有连接。
type certificate struct {
	certFile, keyFile string
	current           atomic.Pointer[tls.Certificate]
	stamp             string
}

func loadCertificate(certFile, keyFile string) (*certificate, error) {
	c := &certificate{certFile: certFile, keyFile: keyFile}
	c.stamp = c.fileStamp()
	if err := c.reload(); err != nil {
		return nil, err
	}
	return c, nil
}

// fileStamp 用修改时间和大小判断文件有没有变；os.Stat 会跟随符号链接，适用于各种证书管理工具。
func (c *certificate) fileStamp() string {
	s := ""
	for _, f := range []string{c.certFile, c.keyFile} {
		if i, err := os.Stat(f); err == nil {
			s += fmt.Sprintf("%d/%d;", i.ModTime().UnixNano(), i.Size())
		}
	}
	return s
}

func (c *certificate) reload() error {
	p, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
	if err != nil {
		return fmt.Errorf("加载 TLS 证书失败，请检查证书和私钥是否匹配：%w", err)
	}
	c.current.Store(&p)
	return nil
}

func (c *certificate) watch(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s := c.fileStamp()
		if s == c.stamp {
			continue
		}
		if err := c.reload(); err != nil {
			slog.Error("新的 TLS 证书不可用，继续使用原来的", "error", err)
			continue // 证书和私钥可能还没都换完，下次再试
		}
		c.stamp = s
		slog.Info("已换上新的 TLS 证书", "expires", c.current.Load().Leaf.NotAfter)
	}
}

func (c *certificate) config() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return c.current.Load(), nil }}
}

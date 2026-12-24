// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

// Reloader 在证书文件变化后自动换用新证书，不需要重启进程。
type Reloader struct {
	certFile, keyFile string

	mu      sync.Mutex
	cert    *tls.Certificate
	mod     [2]time.Time
	checked time.Time
}

// NewReloader 读取证书；第一次读取失败就返回错误。
func NewReloader(certFile, keyFile string) (*Reloader, error) {
	r := &Reloader{certFile: certFile, keyFile: keyFile}
	if err := r.load(); err != nil {
		return nil, fmt.Errorf("读取 TLS 证书失败：%w", err)
	}
	return r, nil
}

func (r *Reloader) stat() (out [2]time.Time) {
	for i, f := range []string{r.certFile, r.keyFile} {
		if st, err := os.Stat(f); err == nil {
			out[i] = st.ModTime()
		}
	}
	return out
}

func (r *Reloader) load() error {
	mod := r.stat()
	c, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return err
	}
	r.cert, r.mod = &c, mod
	return nil
}

// Get 返回当前证书。最多每 5 秒检查一次文件；新文件有问题时继续用旧证书。
func (r *Reloader) Get() (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.checked) > 5*time.Second {
		r.checked = time.Now()
		if r.stat() != r.mod {
			if err := r.load(); err != nil {
				slog.Error("新的 TLS 证书无法使用，继续使用旧证书", "file", r.certFile, "err", err)
			} else {
				slog.Info("已换用新的 TLS 证书", "file", r.certFile)
			}
		}
	}
	return r.cert, nil
}

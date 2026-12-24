// SPDX-License-Identifier: Apache-2.0

package objstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	maxObject = 64 << 20
	s3Timeout = 60 * time.Second
)

func newClient() *http.Client { return &http.Client{Timeout: s3Timeout} }

// s3 是最小的 S3 客户端：整个对象一次上传，路径里带桶名，用第 4 版签名。
type s3 struct {
	endpoint               *url.URL
	bucket, prefix, region string
	keys                   Keys
	client                 *http.Client
}

func (s *s3) do(ctx context.Context, method, name string, body []byte) (int, []byte, error) {
	if err := check(name); err != nil {
		return 0, nil, err
	}
	u := *s.endpoint
	u.Path = strings.TrimRight(u.Path, "/") + "/" + s.bucket + "/" + s.prefix + name
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	sign(req, body, s.region, s.keys, time.Now())
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("访问对象存储失败：%w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxObject+1))
	if err != nil {
		return 0, nil, fmt.Errorf("读取对象存储失败：%w", err)
	}
	if len(b) > maxObject {
		return 0, nil, fmt.Errorf("对象 %s 超过 %d MiB", name, maxObject>>20)
	}
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return resp.StatusCode, nil, fmt.Errorf("对象存储返回 HTTP %d：%s", resp.StatusCode, b[:min(len(b), 300)])
	}
	return resp.StatusCode, b, nil
}

func (s *s3) Put(ctx context.Context, name string, data []byte) error {
	code, b, err := s.do(ctx, http.MethodPut, name, data)
	if err == nil && code == http.StatusNotFound {
		err = fmt.Errorf("对象存储里没有桶 %s：%s", s.bucket, b[:min(len(b), 300)])
	}
	return err
}

func (s *s3) Get(ctx context.Context, name string) ([]byte, error) {
	code, b, err := s.do(ctx, http.MethodGet, name, nil)
	if err == nil && code == http.StatusNotFound {
		return nil, ErrNotFound
	}
	return b, err
}

func (s *s3) Delete(ctx context.Context, name string) error {
	_, _, err := s.do(ctx, http.MethodDelete, name, nil)
	return err
}

func mac(key []byte, s string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(s))
	return h.Sum(nil)
}

func hash(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// escape 按签名规则编码：只有字母、数字和 - _ . ~ 保持原样，路径里的斜杠也保留。
func escape(s string, slash bool) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~", c) >= 0 || (slash && c == '/') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// sign 给请求加上 AWS 第 4 版签名，已有的请求头也一起签。
func sign(r *http.Request, body []byte, region string, k Keys, now time.Time) {
	stamp := now.UTC().Format("20060102T150405Z")
	sum := hash(body)
	r.Header.Set("X-Amz-Date", stamp)
	r.Header.Set("X-Amz-Content-Sha256", sum)
	host := r.Host
	if host == "" {
		host = r.URL.Host
	}
	fields := map[string]string{"host": host}
	names := []string{"host"}
	for n, v := range r.Header {
		n = strings.ToLower(n)
		names = append(names, n)
		fields[n] = strings.TrimSpace(strings.Join(v, ","))
	}
	slices.Sort(names)
	var head strings.Builder
	for _, n := range names {
		head.WriteString(n + ":" + fields[n] + "\n")
	}
	var query []string
	for n, vs := range r.URL.Query() {
		for _, v := range vs {
			query = append(query, escape(n, false)+"="+escape(v, false))
		}
	}
	slices.Sort(query)
	path := escape(r.URL.Path, true)
	r.URL.RawPath = path // 发出去的路径和签名用的完全一样
	signed := strings.Join(names, ";")
	canonical := strings.Join([]string{r.Method, path, strings.Join(query, "&"), head.String(), signed, sum}, "\n")
	scope := stamp[:8] + "/" + region + "/s3/aws4_request"
	key := mac(mac(mac(mac([]byte("AWS4"+k.Secret), stamp[:8]), region), "s3"), "aws4_request")
	sig := hex.EncodeToString(mac(key, "AWS4-HMAC-SHA256\n"+stamp+"\n"+scope+"\n"+hash([]byte(canonical))))
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+k.Access+"/"+scope+",SignedHeaders="+signed+",Signature="+sig)
}

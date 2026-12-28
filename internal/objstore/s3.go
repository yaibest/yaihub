// SPDX-License-Identifier: Apache-2.0

package objstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxObject = 64 << 20
	s3Timeout = 60 * time.Second
	// partSize 是分段上传时一段的大小；最多 10,000 段，所以一个对象最大 156 GiB。
	partSize = 16 << 20
)

// s3 是最小的 S3 客户端：路径里带桶名，用第 4 版签名。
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
	code, _, b, err := s.send(ctx, method, s.prefix+name, nil, body)
	return code, b, err
}

// send 发一个请求。key 为空时针对整个桶。404 交给调用方判断，其他错误状态在这里返回。
func (s *s3) send(ctx context.Context, method, key string, query url.Values, body []byte) (int, http.Header, []byte, error) {
	u := *s.endpoint
	u.Path = strings.TrimRight(u.Path, "/") + "/" + s.bucket + "/" + key
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	sign(req, body, s.region, s.keys, time.Now())
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("访问对象存储失败：%w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxObject+1))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("读取对象存储失败：%w", err)
	}
	if len(b) > maxObject {
		return 0, nil, nil, fmt.Errorf("对象 %s 超过 %d MiB", key, maxObject>>20)
	}
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return resp.StatusCode, nil, nil, fmt.Errorf("对象存储返回 HTTP %d：%s", resp.StatusCode, b[:min(len(b), 300)])
	}
	return resp.StatusCode, resp.Header, b, nil
}

// must 在 send 之上把 404 也当成错误，并解析返回的 XML。
func (s *s3) must(ctx context.Context, method, key string, query url.Values, body []byte, out any) (http.Header, error) {
	code, h, b, err := s.send(ctx, method, key, query, body)
	if err == nil && code == http.StatusNotFound {
		err = fmt.Errorf("对象存储里没有桶 %s：%s", s.bucket, b[:min(len(b), 300)])
	}
	if err == nil && out != nil {
		if err = xml.Unmarshal(b, out); err != nil {
			err = fmt.Errorf("看不懂对象存储的返回：%w", err)
		}
	}
	return h, err
}

func (s *s3) Put(ctx context.Context, name string, data []byte) error {
	if err := check(name); err != nil {
		return err
	}
	_, err := s.must(ctx, http.MethodPut, s.prefix+name, nil, data, nil)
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

func (s *s3) List(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	q := url.Values{"list-type": {"2"}, "prefix": {s.prefix + prefix}}
	for {
		var page struct {
			Contents []struct{ Key string }
			Next     string `xml:"NextContinuationToken"`
		}
		if _, err := s.must(ctx, http.MethodGet, "", q, nil, &page); err != nil {
			return nil, err
		}
		for _, c := range page.Contents {
			if n := strings.TrimPrefix(c.Key, s.prefix); nameRe.MatchString(n) { // 更深一层的不算
				out = append(out, n)
			}
		}
		if page.Next == "" {
			slices.Sort(out)
			return out, nil
		}
		q.Set("continuation-token", page.Next)
	}
}

// Write 一段一段地上传；不到一段的一次传完。
func (s *s3) Write(ctx context.Context, name string, write func(io.Writer) error) error {
	if err := check(name); err != nil {
		return err
	}
	w := &upload{ctx: ctx, s: s, key: s.prefix + name}
	err := write(w)
	if err == nil {
		err = w.finish()
	}
	if err != nil && w.id != "" { // 不取消的话，传好的段会一直占着空间
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, _, _, _ = s.send(c, http.MethodDelete, w.key, url.Values{"uploadId": {w.id}}, nil)
	}
	return err
}

type part struct {
	PartNumber int
	ETag       string
}

type upload struct {
	ctx   context.Context //nolint:containedctx // 只在一次 Write 里用
	s     *s3
	key   string
	id    string
	buf   []byte
	parts []part
}

func (w *upload) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		if len(w.buf) == partSize { // 后面还有内容，才知道这不是最后一段
			if err := w.flush(); err != nil {
				return 0, err
			}
		}
		if w.buf == nil {
			w.buf = make([]byte, 0, partSize)
		}
		k := min(len(p), partSize-len(w.buf))
		w.buf, p = append(w.buf, p[:k]...), p[k:]
	}
	return n, nil
}

func (w *upload) flush() error {
	if w.id == "" {
		var made struct{ UploadId string } //nolint:revive // S3 的字段名
		if _, err := w.s.must(w.ctx, http.MethodPost, w.key, url.Values{"uploads": {""}}, nil, &made); err != nil {
			return err
		}
		if made.UploadId == "" {
			return errors.New("对象存储没有返回分段上传的编号")
		}
		w.id = made.UploadId
	}
	n := len(w.parts) + 1
	q := url.Values{"partNumber": {strconv.Itoa(n)}, "uploadId": {w.id}}
	var h http.Header
	var err error
	for try := range 3 { // 前面已经传了很多，不因为一段断线就从头来
		if try > 0 {
			select {
			case <-w.ctx.Done():
				return w.ctx.Err()
			case <-time.After(time.Duration(try) * 2 * time.Second):
			}
		}
		if h, err = w.s.must(w.ctx, http.MethodPut, w.key, q, w.buf, nil); err == nil {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("上传第 %d 段失败：%w", n, err)
	}
	w.parts = append(w.parts, part{n, h.Get("ETag")})
	w.buf = w.buf[:0]
	return nil
}

func (w *upload) finish() error {
	if w.id == "" {
		_, err := w.s.must(w.ctx, http.MethodPut, w.key, nil, w.buf, nil)
		return err
	}
	if err := w.flush(); err != nil {
		return err
	}
	body, err := xml.Marshal(struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Part    []part
	}{Part: w.parts})
	if err != nil {
		return err
	}
	// 合并失败时也可能返回 200，错误写在内容里。
	var done struct {
		XMLName xml.Name
		Message string
	}
	if _, err := w.s.must(w.ctx, http.MethodPost, w.key, url.Values{"uploadId": {w.id}}, body, &done); err != nil {
		return err
	}
	if done.XMLName.Local != "CompleteMultipartUploadResult" {
		return fmt.Errorf("对象存储没能合并分段：%s", done.Message)
	}
	return nil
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

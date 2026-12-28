// SPDX-License-Identifier: Apache-2.0

package objstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// 用 AWS 文档“Signature Calculations for the Authorization Header”里公开的例子核对签名。
func TestSignVectors(t *testing.T) {
	k := Keys{"AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	now := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct{ method, url, header, value, body, want string }{
		{"GET", "https://examplebucket.s3.amazonaws.com/test.txt", "Range", "bytes=0-9", "", "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		{"GET", "https://examplebucket.s3.amazonaws.com/?lifecycle", "", "", "", "fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543"},
		{"GET", "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", "", "", "", "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	} {
		r, _ := http.NewRequest(c.method, c.url, nil)
		if c.header != "" {
			r.Header.Set(c.header, c.value)
		}
		sign(r, []byte(c.body), "us-east-1", k, now)
		if !strings.HasSuffix(r.Header.Get("Authorization"), "Signature="+c.want) {
			t.Errorf("%s：%s", c.url, r.Header.Get("Authorization"))
		}
	}
}

func exercise(t *testing.T, s Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	data := bytes.Repeat([]byte{0, 1, 2, 255}, 1<<18)
	if err := s.Put(ctx, "a-1.bin", data); err != nil {
		t.Fatal(err)
	}
	if b, err := s.Get(ctx, "a-1.bin"); err != nil || !bytes.Equal(b, data) {
		t.Fatal(len(b), err)
	}
	for range 2 { // 删除不存在的不算错
		if err := s.Delete(ctx, "a-1.bin"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Get(ctx, "a-1.bin"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for _, n := range []string{"", "../x", "a/b", ".hidden"} {
		if s.Put(ctx, n, nil) == nil {
			t.Errorf("应拒绝 %q", n)
		}
	}

	// 边写边存：不到一段、正好一段、好几段。
	big := make([]byte, 2*partSize+12345)
	_, _ = rand.Read(big)
	for i, n := range []int{0, 10, partSize, len(big)} {
		name := fmt.Sprintf("w-%d", i)
		if err := s.Write(ctx, name, func(w io.Writer) error {
			_, err := io.CopyBuffer(w, struct{ io.Reader }{bytes.NewReader(big[:n])}, make([]byte, 70_000))
			return err
		}); err != nil {
			t.Fatal(n, err)
		}
		if b, err := s.Get(ctx, name); err != nil || !bytes.Equal(b, big[:n]) {
			t.Fatal(n, len(b), err)
		}
	}
	broken := errors.New("写到一半出错")
	if err := s.Write(ctx, "w-9", func(w io.Writer) error { _, _ = w.Write(big); return broken }); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "v-1", nil); err != nil {
		t.Fatal(err)
	}
	if ns, err := s.List(ctx, "w-"); err != nil || !slices.Equal(ns, []string{"w-0", "w-1", "w-2", "w-3"}) {
		t.Fatal("出错的不该留下，别的前缀不该列出来", ns, err)
	}
	for _, n := range []string{"w-0", "w-1", "w-2", "w-3", "v-1"} {
		if err := s.Delete(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
}

// fakeS3 核对签名，支持分段上传和分页。
type fakeS3 struct {
	t       *testing.T
	mu      sync.Mutex
	objects map[string][]byte
	parts   map[string]map[int][]byte
	fail    func(r *http.Request) (int, string) // 要不要让这个请求失败
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	again, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	at, _ := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if sign(again, body, "cn-1", Keys{"id", "key"}, at); again.Header.Get("Authorization") != r.Header.Get("Authorization") {
		http.Error(w, "SignatureDoesNotMatch", http.StatusForbidden)
		return
	}
	if f.fail != nil {
		if code, text := f.fail(r); code != 0 {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, text)
			return
		}
	}
	key, ok := strings.CutPrefix(r.URL.Path, "/bucket/")
	if !ok {
		http.Error(w, "NoSuchBucket", http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	id := q.Get("uploadId")
	switch {
	case key == "": // 每页两个
		var names []string
		for n := range f.objects {
			if strings.HasPrefix(n, q.Get("prefix")) && n > q.Get("continuation-token") {
				names = append(names, n)
			}
		}
		slices.Sort(names)
		_, _ = io.WriteString(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
		for _, n := range names[:min(2, len(names))] {
			_, _ = fmt.Fprintf(w, "<Contents><Key>%s</Key></Contents>", n)
		}
		if len(names) > 2 {
			_, _ = fmt.Fprintf(w, "<NextContinuationToken>%s</NextContinuationToken>", names[1])
		}
		_, _ = io.WriteString(w, `</ListBucketResult>`)
	case q.Has("uploads"):
		id = fmt.Sprint("u", len(f.parts))
		f.parts[id] = map[int][]byte{}
		_, _ = fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>", id)
	case r.Method == http.MethodPut && id != "":
		n, _ := strconv.Atoi(q.Get("partNumber"))
		f.parts[id][n] = body
		w.Header().Set("ETag", fmt.Sprintf(`"%s"`, hash(body)))
	case r.Method == http.MethodPost:
		var in struct{ Part []part }
		if err := xml.Unmarshal(body, &in); err != nil {
			f.t.Error(err)
		}
		var all []byte
		for i, p := range in.Part {
			b := f.parts[id][p.PartNumber]
			if p.PartNumber != i+1 || p.ETag != `"`+hash(b)+`"` || i < len(in.Part)-1 && len(b) < 5<<20 {
				f.t.Errorf("第 %d 段不对：%+v %d", i, p, len(b))
			}
			all = append(all, b...)
		}
		f.objects[key] = all
		delete(f.parts, id)
		_, _ = io.WriteString(w, `<CompleteMultipartUploadResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Key>x</Key></CompleteMultipartUploadResult>`)
	case r.Method == http.MethodDelete && id != "":
		delete(f.parts, id)
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
	case r.Method == http.MethodPut:
		f.objects[key] = body
	default:
		b, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = w.Write(b)
	}
}

func TestFakeS3(t *testing.T) { // 2-K6
	f := &fakeS3{t: t, objects: map[string][]byte{"db/deeper/w-7": {1}}, parts: map[string]map[int][]byte{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	loc := "s3://bucket/db?region=cn-1&endpoint=" + srv.URL
	s, err := Open(loc, "", Keys{"id", "key"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	exercise(t, s)
	if len(f.parts) != 0 {
		t.Error("写到一半出错时没有取消分段上传", len(f.parts))
	}
	big := make([]byte, partSize+1)
	put := func() error {
		return s.Write(t.Context(), "big", func(w io.Writer) error { _, err := w.Write(big); return err })
	}
	n := 0
	f.fail = func(r *http.Request) (int, string) { // 一段断一次，接着传
		if r.URL.Query().Get("partNumber") == "1" {
			if n++; n == 1 {
				return http.StatusServiceUnavailable, "SlowDown"
			}
		}
		return 0, ""
	}
	if err := put(); err != nil || n != 2 {
		t.Error(n, err)
	}
	f.fail = func(r *http.Request) (int, string) { // 合并失败也返回 200
		if r.Method == http.MethodPost && r.URL.Query().Has("uploadId") {
			return http.StatusOK, "<Error><Code>InternalError</Code><Message>We encountered an internal error</Message></Error>"
		}
		return 0, ""
	}
	if err := put(); err == nil || !strings.Contains(err.Error(), "We encountered") || len(f.parts) != 0 {
		t.Error(err, len(f.parts))
	}
	f.fail = nil
	bad, _ := Open(strings.Replace(loc, "bucket", "other", 1), "", Keys{"id", "key"}, nil)
	if err := bad.Put(t.Context(), "x", nil); err == nil || !strings.Contains(err.Error(), "没有桶 other") {
		t.Error(err)
	}
}

func TestDir(t *testing.T) {
	d := t.TempDir() + "/voices"
	s, err := Open("", d, Keys{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	exercise(t, s)
	_ = s.Put(t.Context(), "x", []byte("1"))
	if i, err := os.Stat(d + "/x"); err != nil || i.Mode().Perm() != 0o600 {
		t.Fatal(i, err)
	}
}

// TestS3 在设置了 YAIHUB_TEST_S3 时对真实的 S3 兼容服务运行，桶要先建好。
func TestS3(t *testing.T) {
	loc := os.Getenv("YAIHUB_TEST_S3")
	if loc == "" {
		t.Skip("没有设置 YAIHUB_TEST_S3")
	}
	s, err := Open(loc, "", Keys{os.Getenv("YAIHUB_S3_ACCESS_KEY"), os.Getenv("YAIHUB_S3_SECRET_KEY")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	exercise(t, s)
	bad, _ := Open(loc, "", Keys{os.Getenv("YAIHUB_S3_ACCESS_KEY"), "wrong"}, nil)
	if bad.Put(t.Context(), "x", nil) == nil {
		t.Error("错误的密钥应被拒绝")
	}
}

func TestOpenErrors(t *testing.T) {
	for _, l := range []string{"s3://", "s3://b?secret=x", "s3://b?endpoint=ftp://x", "s3://b"} {
		if _, err := Open(l, "", Keys{}, nil); err == nil {
			t.Errorf("应拒绝 %q", l)
		}
	}
}

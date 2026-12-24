// SPDX-License-Identifier: Apache-2.0

package objstore

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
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
}

func TestDir(t *testing.T) {
	d := t.TempDir() + "/voices"
	s, err := Open("", d, Keys{})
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
	s, err := Open(loc, "", Keys{os.Getenv("YAIHUB_S3_ACCESS_KEY"), os.Getenv("YAIHUB_S3_SECRET_KEY")})
	if err != nil {
		t.Fatal(err)
	}
	exercise(t, s)
	bad, _ := Open(loc, "", Keys{os.Getenv("YAIHUB_S3_ACCESS_KEY"), "wrong"})
	if bad.Put(t.Context(), "x", nil) == nil {
		t.Error("错误的密钥应被拒绝")
	}
}

func TestOpenErrors(t *testing.T) {
	for _, l := range []string{"s3://", "s3://b?secret=x", "s3://b?endpoint=ftp://x", "s3://b"} {
		if _, err := Open(l, "", Keys{}); err == nil {
			t.Errorf("应拒绝 %q", l)
		}
	}
}

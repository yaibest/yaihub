// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"testing"
	"time"
)

// 改了目录要重新记发布时间，否则改动比不过以前更新来的目录。
func TestReleased(t *testing.T) { // 2-J1
	if _, err := Released(); err != nil {
		t.Fatal(err)
	}
}

func TestSignedCatalog(t *testing.T) { // 2-J1
	pub, key, _ := ed25519.GenerateKey(nil)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	b, err := Sign(&Payload{Released: at, Files: Files{"recipes/a.yaml": "x: <1>"}}, key)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Open(b, pub)
	if err != nil || !p.Released.Equal(at) || p.Files["recipes/a.yaml"] != "x: <1>" {
		t.Fatalf("%+v %v", p, err)
	}
	other, _, _ := ed25519.GenerateKey(nil)
	if _, err := Open(b, other); !errors.Is(err, ErrSignature) {
		t.Errorf("别人的公钥：%v", err)
	}
	if _, err := Open(bytes.Replace(b, []byte("a.yaml"), []byte("b.yaml"), 1), pub); !errors.Is(err, ErrSignature) {
		t.Errorf("改过内容：%v", err)
	}
	for _, bad := range []string{"", "[]", "{}", `{"payload":"{}"}`} {
		if _, err := Open([]byte(bad), pub); err == nil {
			t.Errorf("%q 应当报错", bad)
		}
	}
	if b, _ := Sign(&Payload{Files: Files{"a": "b"}}, key); b != nil {
		if _, err := Open(b, pub); err == nil {
			t.Error("没有发布时间应当报错")
		}
	}
}

func TestFilesOver(t *testing.T) {
	old := Files{"recipes/a.yaml": "1", "recipes/b.yaml": "2", "diagnosis/r.yaml": "3"}
	got := old.Over(Files{"recipes/c.yaml": "4"})
	if len(got) != 2 || got["recipes/c.yaml"] != "4" || got["diagnosis/r.yaml"] != "3" {
		t.Errorf("整类替换，没有写的类沿用：%v", got)
	}
	if len(old) != 3 {
		t.Error("不能改原来的")
	}
}

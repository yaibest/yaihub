// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/testdb"
)

func newKey(t *testing.T) (file, public string) {
	t.Helper()
	file, public, err := NewKey(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return file, public
}

func TestKeys(t *testing.T) { // 2-K6
	file, public := newKey(t)
	if _, err := CheckKey(" " + public + "\n"); err != nil {
		t.Error(err)
	}
	private := strings.Split(strings.TrimSpace(file), "\n")[2]
	for in, want := range map[string]string{private: "这是私钥", strings.ToLower(private): "这是私钥", "": "age1", "age1abc": "age1", public + "\n" + public: "age1", "ssh-ed25519 AAAA": "age1"} {
		if _, err := CheckKey(in); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), private) {
			t.Errorf("%.20q：%v", in, err)
		}
	}
}

func TestEncrypt(t *testing.T) { // 2-K6
	file, public := newKey(t)
	other, _ := newKey(t)
	text := bytes.Repeat([]byte("主密钥 master key "), 20_000)
	var b bytes.Buffer
	if err := Encrypt(&b, public, func(w io.Writer) error { _, err := w.Write(text); return err }); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b.Bytes(), []byte("master key")) {
		t.Fatal("密文里有原文")
	}
	open := func(data []byte, key string) ([]byte, error) {
		var k io.Reader
		if key != "" {
			k = strings.NewReader(key)
		}
		r, err := Open(bytes.NewReader(data), k)
		if err != nil {
			return nil, err
		}
		return io.ReadAll(r)
	}
	if got, err := open(b.Bytes(), file); err != nil || !bytes.Equal(got, text) {
		t.Fatal(len(got), err)
	}
	if got, err := open([]byte("没有加密的"), ""); err != nil || string(got) != "没有加密的" {
		t.Fatal(string(got), err)
	}
	for want, key := range map[string]string{"--key": "", "解不开": other, "私钥文件不对": "随便写的"} {
		if _, err := open(b.Bytes(), key); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s：%v", want, err)
		}
	}
	if _, err := open(b.Bytes()[:b.Len()-10], file); err == nil {
		t.Error("截断的备份没有报错")
	}
	bad := bytes.Clone(b.Bytes())
	bad[len(bad)/2] ^= 1
	if _, err := open(bad, file); err == nil {
		t.Error("改过的备份没有报错")
	}
	// 用 age-keygen -pq 生成的抗量子密钥也行
	pq, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	b.Reset()
	if err := Encrypt(&b, pq.Recipient().String(), func(w io.Writer) error { _, err := w.Write(text); return err }); err != nil {
		t.Fatal(err)
	}
	if got, err := open(b.Bytes(), pq.String()); err != nil || !bytes.Equal(got, text) {
		t.Fatal(len(got), err)
	}
}

// 存在数据目录里的备份不会被备份进去，恢复时也不会被清掉。
func TestBackupsInDataDir(t *testing.T) { // 2-K6
	ctx := t.Context()
	db, dir := testdb.New(t), t.TempDir()
	old := filepath.Join(dir, Dir, "old.age")
	for p, text := range map[string]string{old: "很大的旧备份", filepath.Join(dir, "master.key"): "key"} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var b bytes.Buffer
	if err := Create(ctx, db, dir, &b); err != nil {
		t.Fatal(err)
	}
	fresh, err := store.Open(ctx, testdb.URL(t), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fresh.Close)
	out := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(filepath.Join(out, Dir), 0o700); err != nil { // 只有旧备份，也算空的
		t.Fatal(err)
	}
	if _, err := Restore(ctx, fresh, out, bytes.NewReader(b.Bytes()), false); err != nil {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(filepath.Join(out, Dir)); len(es) != 0 {
		t.Error("旧备份被备份进去了", es)
	}
	if _, err := Restore(ctx, db, dir, bytes.NewReader(b.Bytes()), true); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(old); err != nil || string(got) != "很大的旧备份" {
		t.Error("恢复时清掉了旧备份", err)
	}
}

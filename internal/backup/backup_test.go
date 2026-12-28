// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/testdb"
)

// 新增表时必须决定要不要备份。
func TestEveryTableIsDecided(t *testing.T) {
	db := testdb.New(t)
	rows, err := db.Query(context.Background(), `SELECT tablename FROM pg_tables WHERE schemaname='public'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		if slices.Contains(Tables, n) == slices.Contains(Skipped, n) {
			t.Errorf("表 %s 应该且只应该出现在 Tables 或 Skipped 之一", n)
		}
	}
}

// 每一段都只放一行，引号里的逗号和换行也不能切错。
func TestBackupRestore(t *testing.T) {
	defer func(n int) { chunkSize = n }(chunkSize)
	chunkSize = 1
	ctx := context.Background()
	src := testdb.New(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "ca"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ca", "ca.key"), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users (name, role, password_hash) VALUES ('admin','admin','含逗号,"引号"和
换行')`,
		`INSERT INTO nodes (name, cert_serial, manifest_version) VALUES ('gpu-01','1',42)`,
		`INSERT INTO events (time, level, object, reason, message, actor) VALUES (now(),'info','x','r','m','a'),(now(),'info','x','r','m','a')`,
		`INSERT INTO usage_minutes (minute, key_id, service, ttft_hist, latency_hist) SELECT date_trunc('minute', now())-n*interval '1 minute','k','s','{1,2}','{3,4}' FROM generate_series(1,50) n`,
		`INSERT INTO projects (name) VALUES ('speech')`,
	} {
		if _, err := src.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	var before int64
	if err := src.QueryRow(ctx, `SELECT epoch FROM cluster`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := Create(ctx, src, dir, &buf); err != nil {
		t.Fatal(err)
	}
	file := buf.Bytes()
	dst, err := store.Open(ctx, testdb.URL(t), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dst.Close)
	out := filepath.Join(t.TempDir(), "data")
	if _, err := Restore(ctx, dst, out, bytes.NewReader(file), false); err != nil {
		t.Fatal(err)
	}
	var hash string
	var epoch, manifest int64
	if err := dst.QueryRow(ctx, `SELECT password_hash, (SELECT epoch FROM cluster), (SELECT manifest_version FROM nodes) FROM users`).Scan(&hash, &epoch, &manifest); err != nil {
		t.Fatal(err)
	}
	if hash != "含逗号,\"引号\"和\n换行" || epoch <= before || manifest != 42 {
		t.Fatalf("恢复的内容不对：%q 纪元 %d→%d 清单 %d", hash, before, epoch, manifest)
	}
	var usage, projects int
	if err := dst.QueryRow(ctx, `SELECT (SELECT count(*) FROM usage_minutes WHERE ttft_hist='{1,2}'), (SELECT count(*) FROM projects)`).Scan(&usage, &projects); err != nil || usage != 50 || projects != 2 {
		t.Fatalf("分成几段的表没有恢复完整：用量 %d，项目 %d，%v", usage, projects, err)
	}
	if _, err := dst.Exec(ctx, `INSERT INTO events (time, level, object, reason, message, actor) VALUES (now(),'info','x','r','m','a')`); err != nil {
		t.Fatalf("自增编号没有接上：%v", err)
	}
	if b, err := os.ReadFile(filepath.Join(out, "ca", "ca.key")); err != nil || string(b) != "key" {
		t.Fatalf("数据目录没有恢复：%q %v", b, err)
	}
	if _, err := Restore(ctx, dst, out, bytes.NewReader(file), false); err == nil {
		t.Fatal("不加 force 时覆盖了已有数据")
	}
	if _, err := Restore(ctx, dst, out, bytes.NewReader(file), true); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, dst, out, bytes.NewReader(file[:len(file)/2]), true); err == nil {
		t.Fatal("损坏的备份没有报错")
	}
}

// SPDX-License-Identifier: Apache-2.0

// Package testdb 为集成测试提供独立的数据库。
// 设置 YAIHUB_TEST_DB 指向一个可建库的 PostgreSQL；没有设置时跳过测试，CI 里必须设置。
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yaibest/yaihub/internal/store"
)

// New 新建一个空库并完成迁移，测试结束后删除。
func New(t testing.TB) *store.DB {
	t.Helper()
	db, err := store.Open(context.Background(), URL(t), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db
}

// URL 新建一个空库，返回连接地址，测试结束后删除。
func URL(t testing.TB) string {
	t.Helper()
	base := os.Getenv("YAIHUB_TEST_DB")
	if base == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("CI 里必须设置 YAIHUB_TEST_DB")
		}
		t.Skip("没有设置 YAIHUB_TEST_DB，跳过需要数据库的测试；运行 make test-db 可以启动一个")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	name := "yaihub_test_" + hex.EncodeToString(b[:])
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		_ = admin.Close(ctx)
	})
	return u.String()
}

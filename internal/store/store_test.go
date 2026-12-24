// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"testing"

	"github.com/yaibest/yaihub/internal/testdb"
)

func TestMigrateUpDownUp(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()
	if err := db.MigrateDown(ctx, 0); err != nil {
		t.Fatal("回退：", err)
	}
	var n int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname=current_schema() AND tablename<>'goose_db_version'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("回退后还剩 %d 张表，%v", n, err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal("再次升级：", err)
	}
}

func TestAuditIsAppendOnly(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()
	if _, err := db.Exec(ctx, `INSERT INTO audit_logs (actor,source,action,object,status) VALUES ('a','b','c','d',200)`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`UPDATE audit_logs SET actor='x'`, `DELETE FROM audit_logs`} {
		if _, err := db.Exec(ctx, q); err == nil {
			t.Errorf("%s 应当被拒绝", q)
		}
	}
}

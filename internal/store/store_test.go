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

// 升级时把已有的用量补成额度的已用量；回退时合并拆开的行，数不变。
func TestQuotaMigration(t *testing.T) { // 2-L3
	db := testdb.New(t)
	ctx := context.Background()
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	num := func(q string) (n int64) {
		t.Helper()
		if err := db.QueryRow(ctx, q).Scan(&n); err != nil {
			t.Fatal(q, err)
		}
		return n
	}
	if err := db.MigrateDown(ctx, 61); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO projects (name) VALUES ('red')`)
	exec(`INSERT INTO services (name, project, spec) VALUES ('svc', 'red', '{}')`)
	exec(`INSERT INTO api_keys (id, name, hash, prefix, owner, person, project) VALUES ('k1', 'a', 'h1', 'p', '', '', 'red'), ('k2', 'b', 'h2', 'p', 'uma', 'uma', 'red')`)
	for _, k := range []string{"k1", "k2", "playground/pam", "gone"} {
		exec(`INSERT INTO usage_minutes (minute, key_id, service, requests, input_tokens, output_tokens, errors, images, ttft_hist, latency_hist) VALUES
			(date_trunc('minute', now()), '` + k + `', 'svc', 10, 100, 20, 4, 2, '{1,2}', '{3,4}'), (now()-interval '200 days', '` + k + `', 'svc', 7, 7, 7, 0, 0, '{1,2}', '{3,4}')`)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for subject, times := range map[string]int64{"project/red": 4, "person/red/uma": 1, "person/red/pam": 1, "key/k1": 1, "key/k2": 1, "key/gone": 1} {
		for _, period := range []string{"day", "month"} {
			where := ` FROM quota_usage WHERE subject='` + subject + `' AND period='` + period + `'`
			if a, b, c := num(`SELECT sum(tokens)::bigint`+where), num(`SELECT sum(requests)::bigint`+where), num(`SELECT sum(images)::bigint`+where); a != 120*times || b != 6*times || c != 2*times {
				t.Errorf("%s 按 %s：%d token、%d 个请求、%d 张图片", subject, period, a, b, c)
			}
		}
	}
	if n := num(`SELECT count(*) FROM quota_usage WHERE subject LIKE 'key/playground%'`); n != 0 {
		t.Error("体验页不是密钥")
	}
	exec(`INSERT INTO usage_minutes (minute, key_id, service, project, target, requests, input_tokens, output_tokens, errors, images, ttft_hist, latency_hist)
		SELECT minute, key_id, service, project, 'dep', 1, 1, 1, 1, 1, '{10,20}', '{30,40}' FROM usage_minutes WHERE key_id='k1'`)
	was := num(`SELECT sum(requests+input_tokens+output_tokens+errors+images)::bigint FROM usage_minutes`)
	if err := db.MigrateDown(ctx, 61); err != nil {
		t.Fatal(err)
	}
	if n := num(`SELECT sum(requests+input_tokens+output_tokens+errors+images)::bigint FROM usage_minutes`); n != was {
		t.Errorf("回退后 %d，之前 %d", n, was)
	}
	if n := num(`SELECT count(*) FROM usage_minutes WHERE key_id='k1' AND ttft_hist='{11,22}' AND latency_hist='{33,44}'`); n != 2 {
		t.Error("直方图没有逐桶相加")
	}
}

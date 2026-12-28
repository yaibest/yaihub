// SPDX-License-Identifier: Apache-2.0

// Package backup 备份和恢复控制面：数据库、CA、凭据主密钥和各种令牌。
// 备份文件里有解开凭据所需的全部密钥。没有加密的，必须和密码一样保管。
package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yaibest/yaihub/internal/store"
	"github.com/yaibest/yaihub/internal/version"
)

const format = 1

// Tables 是要备份的表，按外键依赖排序。
var Tables = []string{"cluster", "users", "projects", "project_members", "member_settings", "service_tokens", "pools", "node_tokens", "nodes", "devices", "models", "cache_entries", "cache_wants", "engines", "engine_versions", "catalog_state",
	"deployments", "revisions", "replicas", "members", "gateways", "services", "api_keys", "secrets", "external_providers", "events", "audit_logs", "ship_cursors", "usage_minutes", "quota_usage", "quota_alerts",
	"voices", "voice_trash", "voice_usage", "node_upgrades", "benchmarks", "capacity_profiles", "presets", "tunings"}

// Skipped 是不备份的表：都是临时数据，或能重新取到的，丢了不影响使用。
var Skipped = []string{"sessions", "deliveries", "login_flows", "usage_batches", "traffic_shapes", "request_logs", "request_omitted", "end_user_days", "end_user_counts", "service_fallbacks", "service_overloads", "metric_minutes", "controllers", "upstream_recipes", "upstream_state", "goose_db_version"}

// Meta 描述备份文件。
type Meta struct {
	Format  int       `json:"format"`
	Version string    `json:"version"`
	Schema  int64     `json:"schema"`
	Time    time.Time `json:"time"`
}

// Dir 是数据目录里存放定时备份的子目录。它自己不进备份，恢复时也不清空。
const Dir = "backups"

// Create 把数据库和数据目录写成一个压缩包。数据库部分取自同一个快照，控制面可以照常运行。
func Create(ctx context.Context, db *store.DB, dataDir string, out io.Writer) error {
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	put := func(name string, b []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(b)), ModTime: time.Now()}); err != nil {
			return err
		}
		_, err := tw.Write(b)
		return err
	}
	schema, _, err := db.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	if err := put("meta.json", store.JSON(Meta{format, version.Version, schema, time.Now().UTC()})); err != nil {
		return err
	}
	conn, err := db.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, t := range Tables {
		c := chunks{put: func(b []byte) error { return put("db/"+t+".csv", b) }}
		if _, err := tx.Conn().PgConn().CopyTo(ctx, &c, `COPY `+pgx.Identifier{t}.Sanitize()+` TO STDOUT (FORMAT csv, HEADER)`); err != nil {
			return fmt.Errorf("导出 %s 失败：%w", t, err)
		}
		if err := c.flush(); err != nil {
			return err
		}
	}
	err = filepath.WalkDir(dataDir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && p == filepath.Join(dataDir, Dir) {
			return filepath.SkipDir
		}
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(dataDir, p)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // 只读自己的数据目录
		if err != nil {
			return err
		}
		return put("data/"+filepath.ToSlash(rel), b)
	})
	if err != nil {
		return fmt.Errorf("读取数据目录失败：%w", err)
	}
	return errors.Join(tw.Close(), gz.Close())
}

// chunkSize 是一段最多攒多少字节。测试里会改小。
var chunkSize = 8 << 20

// chunks 把一张表切成几段写进压缩包，每段都带表头，可以单独导入。
// tar 要先知道长度，而用量这样的表可能有几个 GB，不能整张放进内存或临时文件：容器里的 /tmp 也在内存里。
// PostgreSQL 保证 COPY 时每行（包括表头）单独发一次，所以一次 Write 就是完整的一行。
type chunks struct {
	put       func([]byte) error
	head, buf []byte
}

func (c *chunks) Write(row []byte) (int, error) {
	if c.head == nil {
		c.head = bytes.Clone(row)
		c.buf = bytes.Clone(row)
		return len(row), nil
	}
	if len(c.buf) > len(c.head) && len(c.buf)+len(row) > chunkSize {
		if err := c.flush(); err != nil {
			return 0, err
		}
	}
	c.buf = append(c.buf, row...)
	return len(row), nil
}

func (c *chunks) flush() error {
	err := c.put(c.buf)
	c.buf = append(c.buf[:0], c.head...)
	return err
}

// Done 记下备份成功的时间，用来发现很久没有备份。
func Done(ctx context.Context, db *store.DB) error {
	if _, err := db.Exec(ctx, `UPDATE cluster SET backed_up_at=now()`); err != nil {
		return fmt.Errorf("备份已经写好，但没能记下备份的时间：%w", err)
	}
	return nil
}

// Restore 把备份恢复到空数据库和空数据目录。force 为真时先清空原有内容。
// 恢复后集群纪元号改变：节点代理据此识别，不会因为清单版本号变小而误停较新的容器。
func Restore(ctx context.Context, db *store.DB, dataDir string, in io.Reader, force bool) (Meta, error) {
	var m Meta
	gz, err := gzip.NewReader(in)
	if err != nil {
		return m, fmt.Errorf("不是 yaihub 的备份文件：%w", err)
	}
	tr := tar.NewReader(gz)
	h, err := tr.Next()
	if err != nil || h.Name != "meta.json" {
		return m, errors.New("不是 yaihub 的备份文件")
	}
	if err := json.NewDecoder(io.LimitReader(tr, 1<<20)).Decode(&m); err != nil {
		return m, fmt.Errorf("备份文件损坏：%w", err)
	}
	if m.Format != format {
		return m, fmt.Errorf("备份格式是 %d，这个版本只支持 %d；请用更新的 yaihub 恢复", m.Format, format)
	}
	var used bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname=current_schema())`).Scan(&used); err != nil {
		return m, err
	}
	old, err := os.ReadDir(dataDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return m, err
	}
	old = slices.DeleteFunc(old, func(e os.DirEntry) bool { return e.Name() == Dir })
	if (used || len(old) > 0) && !force {
		return m, fmt.Errorf("数据库或数据目录 %s 不是空的。确认要覆盖时加 --force，原有内容会被删除", dataDir)
	}
	if used {
		if _, err := db.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
			return m, err
		}
	}
	for _, e := range old {
		if err := os.RemoveAll(filepath.Join(dataDir, e.Name())); err != nil {
			return m, err
		}
	}
	if _, latest, err := db.SchemaVersion(ctx); err != nil {
		return m, err
	} else if m.Schema > latest {
		return m, fmt.Errorf("备份来自更新的版本 %s，请用同版本或更新的 yaihub 恢复", m.Version)
	}
	if err := db.MigrateTo(ctx, m.Schema); err != nil {
		return m, err
	}
	conn, err := db.Acquire(ctx)
	if err != nil {
		return m, err
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return m, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, t := range []string{"projects", "pools"} { // 迁移时已经建好默认的那一条，以备份为准
		if _, err := tx.Exec(ctx, `DELETE FROM `+pgx.Identifier{t}.Sanitize()); err != nil {
			return m, err
		}
	}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return m, fmt.Errorf("备份文件损坏：%w", err)
		}
		if name, ok := strings.CutPrefix(h.Name, "data/"); ok {
			if !fs.ValidPath(name) || path.IsAbs(name) {
				return m, fmt.Errorf("备份里有不安全的路径 %q", h.Name)
			}
			p := filepath.Join(dataDir, filepath.FromSlash(name))
			dir := os.FileMode(0o700)
			if strings.HasPrefix(name, "gateway/") {
				dir = 0o755
			}
			mode := os.FileMode(0o600)
			if strings.HasSuffix(name, ".crt") {
				mode = 0o644
			}
			b, err := io.ReadAll(io.LimitReader(tr, 64<<20))
			if err != nil {
				return m, err
			}
			if err := os.MkdirAll(filepath.Dir(p), dir); err != nil {
				return m, err
			}
			if err := os.WriteFile(p, b, mode); err != nil {
				return m, err
			}
			continue
		}
		t := strings.TrimSuffix(strings.TrimPrefix(h.Name, "db/"), ".csv")
		if !slices.Contains(Tables, t) {
			continue
		}
		if err := load(ctx, tx, t, tr); err != nil { // 大的表分成几段，同一个名字会出现几次
			return m, fmt.Errorf("恢复 %s 失败：%w", t, err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE cluster SET epoch=greatest(epoch+1, $1)`, int64(store.NewEpoch())); err != nil { //nolint:gosec // 不会超出 int64
		return m, err
	}
	// 自增编号接着备份里的最大值。
	for _, t := range []string{"events", "audit_logs"} {
		if _, err := tx.Exec(ctx, `SELECT setval(pg_get_serial_sequence($1,'id'), greatest((SELECT max(id) FROM `+pgx.Identifier{t}.Sanitize()+`), 1))`, t); err != nil {
			return m, err
		}
	}
	// 请求记录没有备份，编号从头开始，外送的进度也要从头记。
	if _, err := tx.Exec(ctx, `DELETE FROM ship_cursors WHERE stream='requests'`); err != nil {
		return m, err
	}
	if _, err := tx.Exec(ctx, `SELECT setval('deployment_color', greatest((SELECT max(color) FROM deployments), 1))`); err != nil {
		return m, err
	}
	if err := tx.Commit(ctx); err != nil {
		return m, err
	}
	return m, db.Migrate(ctx)
}

// load 按表头里的列名导入，不依赖列的顺序。
func load(ctx context.Context, tx pgx.Tx, table string, r io.Reader) error {
	var head bytes.Buffer
	one := make([]byte, 1)
	for {
		if _, err := io.ReadFull(r, one); err != nil {
			return err
		}
		if one[0] == '\n' {
			break
		}
		head.WriteByte(one[0])
	}
	var cols []string
	for c := range strings.SplitSeq(strings.TrimSpace(head.String()), ",") {
		cols = append(cols, pgx.Identifier{strings.Trim(c, `"`)}.Sanitize())
	}
	_, err := tx.Conn().PgConn().CopyFrom(ctx, r, `COPY `+pgx.Identifier{table}.Sanitize()+` (`+strings.Join(cols, ",")+`) FROM STDIN (FORMAT csv)`)
	return err
}

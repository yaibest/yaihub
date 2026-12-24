// SPDX-License-Identifier: Apache-2.0

// Package store 负责数据库连接、迁移和少量通用读写。
package store

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Timeout 是单次数据库操作的上限。
const Timeout = 15 * time.Second

// DB 是连接池。
type DB struct{ *pgxpool.Pool }

// Querier 由连接池和事务共同实现。
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Open 连接数据库，在 wait 时间内重试。
func Open(ctx context.Context, url string, wait time.Duration) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("数据库地址不合法：%w", err)
	}
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "15000"
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = pool.Ping(c)
		cancel()
		if err == nil {
			return &DB{pool}, nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			pool.Close()
			return nil, fmt.Errorf("连接数据库失败：%w", err)
		}
		time.Sleep(time.Second)
	}
}

func (db *DB) provider() (*goose.Provider, func(), error) {
	sub, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return nil, nil, err
	}
	sqlDB := stdlib.OpenDBFromPool(db.Pool)
	locker, err := lock.NewPostgresSessionLocker() // 几个实例同时启动时，只有一个在迁移
	if err != nil {
		return nil, nil, err
	}
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, sub, goose.WithSessionLocker(locker))
	return p, func() { _ = sqlDB.Close() }, err
}

// Migrate 升级到最新结构，并保证集群记录存在。
func (db *DB) Migrate(ctx context.Context) error {
	p, done, err := db.provider()
	if err != nil {
		return err
	}
	defer done()
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("数据库迁移失败：%w", err)
	}
	_, err = db.Exec(ctx, `INSERT INTO cluster (epoch) VALUES ($1) ON CONFLICT DO NOTHING`, int64(NewEpoch())) //nolint:gosec // 纪元号的高位是时间，远小于 int64 上限
	return err
}

// MigrateDown 回退到指定版本。
func (db *DB) MigrateDown(ctx context.Context, version int64) error {
	p, done, err := db.provider()
	if err != nil {
		return err
	}
	defer done()
	_, err = p.DownTo(ctx, version)
	return err
}

// MigrateTo 升级到指定版本，用于恢复旧版本的备份。
func (db *DB) MigrateTo(ctx context.Context, version int64) error {
	p, done, err := db.provider()
	if err != nil {
		return err
	}
	defer done()
	_, err = p.UpTo(ctx, version)
	return err
}

// SchemaVersion 返回数据库当前的结构版本；latest 是这个程序带的最新版本。
func (db *DB) SchemaVersion(ctx context.Context) (current, latest int64, err error) {
	p, done, err := db.provider()
	if err != nil {
		return 0, 0, err
	}
	defer done()
	return p.GetVersions(ctx)
}

// NewEpoch 生成集群纪元号。高位是时间，保证后生成的更大；低位随机，避免同一秒冲突。
func NewEpoch() uint64 {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return uint64(time.Now().Unix())<<16 | uint64(binary.BigEndian.Uint16(b[:])) //nolint:gosec // 当前时间不会是负数
}

// Tx 在事务里执行 fn。
func (db *DB) Tx(ctx context.Context, fn func(pgx.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	return pgx.BeginFunc(ctx, db.Pool, fn)
}

// ErrNotFound 表示对象不存在。
var ErrNotFound = errors.New("不存在")

// One 查询一行并映射到结构体（按 db 标签）。
func One[T any](ctx context.Context, q Querier, sql string, args ...any) (T, error) {
	var zero T
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return zero, err
	}
	v, err := pgx.CollectExactlyOneRow(rows, toStruct[T])
	if errors.Is(err, pgx.ErrNoRows) {
		return zero, ErrNotFound
	}
	return v, err
}

// toStruct 按 db 标签把一行放进结构体。多出来的列忽略：升级时新版本加了列，旧版本的程序仍能读。
func toStruct[T any](row pgx.CollectableRow) (v T, err error) {
	rv := reflect.ValueOf(&v).Elem()
	byName := map[string]any{}
	collect(rv, byName)
	cols := row.FieldDescriptions()
	dst := make([]any, len(cols))
	for i, c := range cols {
		dst[i] = byName[c.Name] // 没有对应字段时是 nil，pgx 会跳过这一列
	}
	return v, row.Scan(dst...)
}

func collect(rv reflect.Value, out map[string]any) {
	for i := range rv.NumField() {
		f := rv.Type().Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			collect(rv.Field(i), out)
		} else if tag := f.Tag.Get("db"); tag != "" {
			out[tag] = rv.Field(i).Addr().Interface()
		}
	}
}

// Many 查询多行。
func Many[T any](ctx context.Context, q Querier, sql string, args ...any) ([]T, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, toStruct[T])
}

// JSON 编码为 jsonb 参数。
func JSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // 只用于自己定义的类型，不会失败
	}
	return b
}

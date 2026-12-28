// SPDX-License-Identifier: Apache-2.0

// Package objstore 保存不适合放进数据库的小文件，例如音色的参考音频。
// 内容由调用方先加密；这里只负责存取，支持本地目录和 S3 兼容的对象存储。
package objstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ErrNotFound 表示对象不存在。
var ErrNotFound = errors.New("对象不存在")

// Store 按名字存取整个对象。名字只能含字母、数字和 . _ -。
type Store interface {
	Put(ctx context.Context, name string, data []byte) error
	Get(ctx context.Context, name string) ([]byte, error)
	Delete(ctx context.Context, name string) error // 不存在时不算错
	// Write 边写边存，大小不限，内存里最多放一段。write 出错或中断时什么都不留下。
	Write(ctx context.Context, name string, write func(io.Writer) error) error
	// List 按名字顺序列出以 prefix 开头的对象。
	List(ctx context.Context, prefix string) ([]string, error)
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func check(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("对象名不合法：%q", name)
	}
	return nil
}

// Keys 是 S3 的访问密钥。
type Keys struct{ Access, Secret string }

// Open 按地址打开存储：空或目录路径用本地目录；
// s3://桶/前缀?endpoint=https://主机&region=区域 用对象存储。client 为空时用默认的。
func Open(location, defaultDir string, k Keys, client *http.Client) (Store, error) {
	if location == "" {
		location = defaultDir
	}
	if !strings.HasPrefix(location, "s3://") {
		if err := os.MkdirAll(location, 0o700); err != nil {
			return nil, err
		}
		return dir(location), nil
	}
	u, err := url.Parse(location)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("对象存储地址不合法，应为 s3://桶/前缀?endpoint=https://主机&region=区域")
	}
	q := u.Query()
	for n := range q {
		if n != "endpoint" && n != "region" {
			return nil, fmt.Errorf("对象存储地址不认识参数 %s；访问密钥请用环境变量提供", n)
		}
	}
	region := q.Get("region")
	if region == "" {
		region = "us-east-1"
	}
	end := q.Get("endpoint")
	if end == "" {
		end = "https://s3." + region + ".amazonaws.com"
	}
	e, err := url.Parse(end)
	if err != nil || e.Host == "" || (e.Scheme != "https" && e.Scheme != "http") {
		return nil, fmt.Errorf("对象存储的 endpoint 应为 https://主机:端口：%q", end)
	}
	if k.Access == "" || k.Secret == "" {
		return nil, errors.New("使用对象存储要提供访问密钥")
	}
	prefix := strings.Trim(u.Path, "/")
	if prefix != "" {
		prefix += "/"
	}
	if client == nil {
		client = &http.Client{Timeout: s3Timeout}
	}
	return &s3{endpoint: e, bucket: u.Host, prefix: prefix, region: region, keys: k, client: client}, nil
}

// dir 把每个对象存成目录里的一个文件，只有控制面自己能读。
type dir string

func (d dir) Put(ctx context.Context, name string, data []byte) error {
	return d.Write(ctx, name, func(w io.Writer) error { _, err := w.Write(data); return err })
}

func (d dir) Write(_ context.Context, name string, write func(io.Writer) error) error {
	if err := check(name); err != nil {
		return err
	}
	f, err := os.CreateTemp(string(d), ".tmp-*") // 权限是 0600
	if err != nil {
		return err
	}
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(string(d), name))
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

func (d dir) List(_ context.Context, prefix string) ([]string, error) {
	es, err := os.ReadDir(string(d)) // 已经按名字排好
	var out []string
	for _, e := range es {
		if e.Type().IsRegular() && strings.HasPrefix(e.Name(), prefix) && nameRe.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, err
}

func (d dir) Get(_ context.Context, name string) ([]byte, error) {
	if err := check(name); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(string(d), name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return b, err
}

func (d dir) Delete(_ context.Context, name string) error {
	if err := check(name); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(string(d), name)); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

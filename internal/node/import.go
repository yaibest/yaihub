// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
)

// importDir 把一个目录复制成完整的缓存条目：计算每个文件的 sha256，最后写清单。
func importDir(ctx context.Context, src, modelsDir, id string, ref api.ModelRef, progress func(done, total int64)) error {
	root, err := os.OpenRoot(src) // 之后的访问都限制在这个目录里，符号链接也跳不出去
	if err != nil {
		return fmt.Errorf("打开导入目录失败：%w", err)
	}
	defer func() { _ = root.Close() }()
	var files []api.ModelFile
	var total int64
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == ".cache" {
				return fs.SkipDir
			}
			return nil
		}
		if p == manifestName || p == taskName {
			return nil
		}
		st, err := root.Stat(p)
		if err != nil {
			if d.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("符号链接 %s 指向导入目录之外；请先用 cp -rL 复制成普通文件再导入", p)
			}
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("%s 不是普通文件，不能导入", p)
		}
		files = append(files, api.ModelFile{Path: p, Size: st.Size()})
		total += st.Size()
		return nil
	})
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return errors.New("导入目录里没有文件")
	}
	dst := filepath.Join(modelsDir, wire.ModelDir(ref))
	if _, err := os.Stat(filepath.Join(dst, manifestName)); err == nil {
		return errors.New("这个模型版本已经存在；内容不同时请换一个版本号")
	}
	if _, free, err := diskUsage(modelsDir); err != nil {
		return err
	} else if free < total {
		return fmt.Errorf("%w：需要 %s，可用 %s，缺 %s", errNoSpace, bytesText(total), bytesText(free), bytesText(total-free))
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dst, taskName), modelManifest{ModelID: id, Ref: ref}, 0o644); err != nil {
		return err
	}
	var done int64
	for i := range files {
		f := &files[i]
		to := filepath.Join(dst, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		base := done
		if f.Sha256, err = copyHash(ctx, root, f.Path, to, func(n int64) { progress(base+n, total) }); err != nil {
			return fmt.Errorf("复制 %s 失败：%w", f.Path, err)
		}
		done += f.Size
	}
	mf := modelManifest{ModelID: id, Ref: ref, Files: files, DownloadedAt: time.Now(), VerifiedAt: time.Now()}
	if err := makeReadable(dst); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dst, manifestName), mf, 0o644); err != nil {
		return err
	}
	return os.Remove(filepath.Join(dst, taskName))
}

func copyHash(ctx context.Context, root *os.Root, from, to string, progress func(int64)) (string, error) {
	in, err := root.Open(from)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	buf := make([]byte, 4<<20)
	var n int64
	for err == nil {
		if err = ctx.Err(); err != nil {
			break
		}
		var k int
		k, err = in.Read(buf)
		if k > 0 {
			h.Write(buf[:k])
			if _, werr := out.Write(buf[:k]); werr != nil {
				err = werr
			}
			n += int64(k)
			progress(n)
		}
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return hex.EncodeToString(h.Sum(nil)), errors.Join(err, out.Close())
}

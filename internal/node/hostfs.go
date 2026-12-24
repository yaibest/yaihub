// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
)

// hostFS 访问主机上任意目录。节点代理容器只挂载了自己的数据目录，
// 要读其他目录时，用自己的镜像起一个一次性的容器，把那个目录只读挂进去。
type hostFS struct {
	d       *docker
	dataDir string
	self    string // 自己的容器标识，空表示直接在主机上运行
	image   string
}

const (
	hostMount = "/host-dir"
	hostOut   = "/host-out"
)

// direct 判断能否直接访问。
func (h *hostFS) direct(p string) bool {
	return h.self == "" || strings.HasPrefix(p, h.dataDir+"/")
}

// run 在一次性容器里执行一个操作：dir 只读挂在 hostMount；out 不为空时可写挂在 hostOut。
func (h *hostFS) run(ctx context.Context, dir, out string, args []string, line func(string)) ([]string, error) {
	o := client.ContainerCreateOptions{
		Config: &container.Config{Image: h.image, Entrypoint: []string{"yaihub-node"}, Cmd: append([]string{"host-helper"}, args...)},
		HostConfig: &container.HostConfig{NetworkMode: "none", SecurityOpt: []string{"no-new-privileges"},
			Mounts: []mount.Mount{{Type: mount.TypeBind, Source: dir, Target: hostMount, ReadOnly: true}}},
	}
	if out != "" {
		o.HostConfig.Mounts = append(o.HostConfig.Mounts, mount.Mount{Type: mount.TypeBind, Source: out, Target: hostOut})
	}
	lines, code, err := h.d.runOnce(ctx, o, line)
	if err != nil {
		if strings.Contains(err.Error(), "bind source path does not exist") {
			return nil, fmt.Errorf("节点上没有目录 %s", strings.TrimSpace(dir+" "+out))
		}
		return nil, err
	}
	if code != 0 {
		return nil, errors.New(strings.Join(lastN(lines, 3), " "))
	}
	return lines, nil
}

func lastN[T any](s []T, n int) []T { return s[max(0, len(s)-n):] }

// exists 确认目录存在。
func (h *hostFS) exists(ctx context.Context, dir string) error {
	if h.direct(dir) {
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			return fmt.Errorf("节点上没有目录 %s", dir)
		}
		return nil
	}
	_, err := h.run(ctx, dir, "", []string{"stat"}, nil)
	return err
}

const maxMetaFile = 4 << 20

// readFile 读取目录里的一个小文件。
func (h *hostFS) readFile(ctx context.Context, dir, name string) ([]byte, error) {
	if h.direct(dir) {
		return readRooted(dir, name)
	}
	out, err := h.run(ctx, dir, "", []string{"read", name}, nil)
	if err != nil {
		return nil, err
	}
	var b []byte
	if err := json.Unmarshal([]byte(strings.Join(out, "")), &b); err != nil {
		return nil, fmt.Errorf("读取 %s/%s 失败：%w", dir, name, err)
	}
	return b, nil
}

func readRooted(dir, name string) ([]byte, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	f, err := r.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxMetaFile+1))
	if err == nil && len(b) > maxMetaFile {
		err = fmt.Errorf("%s 太大", name)
	}
	return b, err
}

type importProgress struct {
	Done  int64 `json:"done"`
	Total int64 `json:"total"`
}

// importModel 把 dir 导入到 to；to 的目录结构与本地缓存相同。
func (h *hostFS) importModel(ctx context.Context, dir, to, id string, ref api.ModelRef, progress func(done, total int64)) error {
	if h.direct(dir) && h.direct(to) {
		return importDir(ctx, dir, to, id, ref, progress)
	}
	arg, err := json.Marshal(wire.ImportArgs{ModelID: id, Path: hostOut, Ref: ref})
	if err != nil {
		return err
	}
	_, err = h.run(ctx, dir, to, []string{"import", string(arg)}, func(l string) {
		var p importProgress
		if json.Unmarshal([]byte(l), &p) == nil {
			progress(p.Done, p.Total)
		}
	})
	return err
}

// HostHelper 是一次性辅助容器里执行的命令。
func HostHelper(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("缺少参数")
	}
	switch args[0] {
	case "stat":
		return nil
	case "memlock":
		for _, l := range strings.Split(readTrim("/proc/self/limits"), "\n") {
			if f := strings.Fields(strings.TrimPrefix(l, "Max locked memory")); strings.HasPrefix(l, "Max locked memory") && len(f) > 0 {
				if f[0] == "unlimited" {
					return nil
				}
				return fmt.Errorf("上限是 %s 字节", f[0])
			}
		}
		return errors.New("无法读取限制")
	case "read":
		if len(args) != 2 {
			return errors.New("缺少文件名")
		}
		b, err := readRooted(hostMount, args[1])
		if err != nil {
			return err
		}
		// 日志按行截断长行，所以分段输出 JSON。
		enc, err := json.Marshal(b)
		if err != nil {
			return err
		}
		for len(enc) > 0 {
			n := min(len(enc), 8<<10)
			if _, err := fmt.Fprintf(out, "%s\n", enc[:n]); err != nil {
				return err
			}
			enc = enc[n:]
		}
		return nil
	case "import":
		var a wire.ImportArgs
		if len(args) != 2 || json.Unmarshal([]byte(args[1]), &a) != nil {
			return errors.New("参数不合法")
		}
		enc := json.NewEncoder(out)
		var last int64
		return importDir(ctx, hostMount, a.Path, a.ModelID, a.Ref, func(done, total int64) {
			if done-last > 256<<20 || done == total {
				last = done
				_ = enc.Encode(importProgress{done, total})
			}
		})
	}
	return fmt.Errorf("未知的操作 %q", args[0])
}

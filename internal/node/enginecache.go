// SPDX-License-Identifier: Apache-2.0

package node

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/wire"
)

// 引擎的编译缓存，见 docs/design/13-node-agent.md#编译缓存。
// 目录：engine-cache/<模型标识>/<项目、镜像、加速卡>/<cache_dirs 的序号>。

func (d dirs) engineCache() string { return filepath.Join(d.root, "engine-cache") }

// useEngineCache 给将要启动的引擎挂上编译缓存。同一份缓存同时只给一个正在启动的成员，别的成员这次不用缓存；
// 返回的函数在就绪或失败后调用，让出缓存。缓存只是加速，出任何错都照常启动。
func (m *member) useEngineCache(in *launch.Input) (release func()) {
	in.CacheMounts = nil
	model := wire.ModelID(m.spec.Model)
	if len(m.engine.CacheDirs) == 0 || model == "" {
		return func() {}
	}
	dir := filepath.Join(m.a.d.engineCache(), model, launch.CacheKey(in.Member, in.Image, m.a.inv.kind(in.Member.Devices)))
	if !m.a.lockCache(dir) {
		slog.Info("编译缓存正被另一个启动中的副本使用，这次不用", "member", m.key)
		return func() {}
	}
	if m.dropCache { // 上次带着缓存没有启动成功：可能是缓存坏了，清空再试
		if err := os.RemoveAll(dir); err != nil {
			slog.Warn("清空编译缓存失败", "dir", dir, "err", err)
			m.a.unlockCache(dir)
			return func() {}
		}
		m.dropCache = false
	}
	var out []launch.CacheMount
	for i, to := range m.engine.CacheDirs {
		p := filepath.Join(dir, strconv.Itoa(i))
		// 引擎不一定以 root 运行，所以最里层所有人可写；上层目录只有 root 能进，主机上的其他用户改不了它。
		err := os.MkdirAll(p, 0o700)
		if err == nil {
			err = os.Chmod(p, 0o777)
		}
		if err != nil {
			slog.Warn("不能使用编译缓存", "dir", p, "err", err)
			m.a.unlockCache(dir)
			return func() {}
		}
		out = append(out, launch.CacheMount{Host: p, Container: to})
	}
	in.CacheMounts = out
	return func() { m.a.unlockCache(dir) }
}

func (a *Agent) lockCache(dir string) bool {
	a.portMu.Lock()
	defer a.portMu.Unlock()
	if a.caching[dir] {
		return false
	}
	a.caching[dir] = true
	return true
}

func (a *Agent) unlockCache(dir string) {
	a.portMu.Lock()
	defer a.portMu.Unlock()
	delete(a.caching, dir)
}

// kind 是几张卡的型号和驱动版本：编译结果只能用在同样的卡和驱动上。
func (s *inventoryState) kind(uuids []string) string {
	inv, devices := s.snapshot()
	out := []string{inv.DriverVersion}
	for _, u := range uuids {
		for _, d := range devices {
			if d.Uuid == u {
				out = append(out, d.Model)
			}
		}
	}
	return strings.Join(out, "\n")
}

// removeEngineCache 删除一个模型的全部编译缓存。
func removeEngineCache(root, model string) {
	if model == "" {
		return
	}
	if err := os.RemoveAll(filepath.Join(root, model)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("删除编译缓存失败", "model", model, "err", err)
	}
}

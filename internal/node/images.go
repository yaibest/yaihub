// SPDX-License-Identifier: Apache-2.0

package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/system"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

type deviceInfo = system.DeviceInfo

func toJSON(v any) []byte {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		slog.Error("生成 JSON 失败", "err", err)
	}
	return b
}

func (a *Agent) secrets() map[string]*pb.SecretValue {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.manifest == nil {
		return nil
	}
	return a.manifest.Secrets
}

// ensureImage 改写地址，并在本地没有时拉取，返回实际使用的地址。
func (a *Agent) ensureImage(ctx context.Context, image string, s *api.EnvSettings, progress func(pullState)) (string, error) {
	ref, err := launch.RewriteImage(image, s.ImageRewrites)
	if err != nil {
		return "", err
	}
	pulled := false
	if !a.dk.hasImage(ctx, ref) {
		progress(pullState{})
		if err := a.dk.pull(ctx, ref, launch.RegistryAuth(ref, s.RegistrySecrets, a.secrets()), progress); err != nil {
			return "", err
		}
		pulled = true
	}
	full, err := launch.Normalize(ref)
	if err != nil {
		return "", err
	}
	a.st.touchImage(full, pulled, false)
	return ref, nil
}

// keepImages 是不能清理的镜像：部署修订引用的，以及现有成员正在用的。
func (a *Agent) keepImages() map[string]bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	keep := map[string]bool{}
	if a.manifest == nil {
		return keep
	}
	add := func(ref string, rules []api.ImageRewrite) {
		if r, err := launch.RewriteImage(ref, rules); err == nil {
			if n, err := launch.Normalize(r); err == nil {
				keep[n] = true
			}
		}
	}
	for _, i := range a.manifest.KeepImages {
		add(i, a.settings.ImageRewrites)
	}
	for _, m := range a.members {
		add(m.desired().Image, m.settings.ImageRewrites)
	}
	return keep
}

// gcImages 在 Docker 所在的磁盘超过高水位时，清理平台拉取或构建的旧镜像。
func (a *Agent) gcImages(ctx context.Context) {
	a.mu.Lock()
	known := a.manifest != nil
	high, low := a.settings.CacheHighWatermark, a.settings.CacheLowWatermark
	a.mu.Unlock()
	high, low = watermarks(high, low)
	root := "/" // 容器的根文件系统就在 Docker 的数据目录里
	if a.self == "" {
		info, err := a.dk.info(ctx)
		if err != nil {
			return
		}
		root = info.DockerRootDir
	}
	over := func(limit int) bool {
		total, free, err := diskUsage(root)
		return err == nil && total > 0 && (total-free)*100 > total*int64(limit)
	}
	if !known || !over(high) {
		return
	}
	cs, err := a.dk.owned(ctx, "member")
	if err != nil {
		return
	}
	keep := a.keepImages()
	for _, c := range cs {
		if n, err := launch.Normalize(c.Image); err == nil {
			keep[n] = true
		}
	}
	for _, ref := range imageCandidates(a.st.imageRecords(), keep, time.Now()) {
		if !over(low) || ctx.Err() != nil {
			return
		}
		if err := a.dk.removeImage(ctx, ref); err != nil {
			slog.Info("镜像没有清理", "image", ref, "err", err)
			continue
		}
		a.st.dropImage(ref)
		a.event(api.LevelInfo, "", "ImageCleaned", "磁盘空间紧张，已清理最久未使用的镜像 "+ref)
	}
}

// imageCandidates 按最久未使用排列可以清理的镜像。刚用过的先不动，可能正在启动。
func imageCandidates(rec map[string]imageRecord, keep map[string]bool, now time.Time) []string {
	var out []string
	for ref, r := range rec {
		if (r.Pulled || r.Derived) && !keep[ref] && now.Sub(r.LastUsed) > time.Hour {
			out = append(out, ref)
		}
	}
	slices.SortFunc(out, func(x, y string) int {
		return cmp.Or(rec[x].LastUsed.Compare(rec[y].LastUsed), cmp.Compare(x, y))
	})
	return out
}

func watermarks(high, low int) (int, int) {
	if high <= 0 || high > 100 {
		high = 85
	}
	if low <= 0 || low > high {
		low = min(75, high)
	}
	return high, low
}

// imageEntries 列出平台用过、本地还有的镜像。
func (a *Agent) imageEntries(ctx context.Context) []api.ImageEntry {
	sizes, err := a.dk.images(ctx)
	if err != nil {
		return nil
	}
	used := map[string]bool{}
	if cs, err := a.dk.owned(ctx, "member"); err == nil {
		for _, c := range cs {
			if n, err := launch.Normalize(c.Image); err == nil {
				used[n] = true
			}
		}
	}
	out := []api.ImageEntry{}
	for ref, r := range a.st.imageRecords() {
		n, err := launch.Normalize(ref)
		if err != nil {
			continue
		}
		if size, ok := sizes[n]; ok {
			out = append(out, api.ImageEntry{Ref: ref, SizeBytes: size, LastUsedAt: r.LastUsed, InUse: used[n]})
		}
	}
	slices.SortFunc(out, func(x, y api.ImageEntry) int { return strings.Compare(x.Ref, y.Ref) })
	return out
}

// sharedModel 在共享目录里找模型。目录结构与本地缓存相同，必须带有清单。
func (a *Agent) sharedModel(ctx context.Context, dirs []string, id string, ref api.ModelRef) (string, *modelManifest) {
	for _, d := range dirs {
		p := filepath.Join(d, wire.ModelDir(ref))
		pol, err := loadPolicy(a.d.policy())
		if err == nil {
			err = pol.checkHostPath(p, a.opt.DataDir)
		}
		if err != nil {
			slog.Warn("共享目录不可用", "dir", d, "err", err)
			continue
		}
		c, cancel := context.WithTimeout(ctx, time.Minute)
		b, err := a.host.readFile(c, p, manifestName)
		cancel()
		var mf modelManifest
		if err == nil && json.Unmarshal(b, &mf) == nil && mf.ModelID == id && len(mf.Files) > 0 {
			return p, &mf
		}
	}
	return "", nil
}

var errNotInContainer = errors.New("节点代理没有以容器方式运行")

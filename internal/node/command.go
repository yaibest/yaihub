// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/client"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/bench"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/wire"
)

// execute 执行一条指令。返回 []byte 时原样作为结果，其余类型转成 JSON。
func (a *Agent) execute(ctx context.Context, typ string, args []byte, partial func(msg string, data any)) (any, error) {
	parse := func(v any) error {
		if err := json.Unmarshal(args, v); err != nil {
			return fmt.Errorf("指令参数不合法：%w", err)
		}
		return nil
	}
	switch typ {
	case wire.CmdConnectivity:
		return a.connectivity(ctx, partial)
	case wire.CmdAcceptance:
		return a.acceptance(ctx, func(msg string) { partial(msg, nil) })
	case launch.CmdCommTest:
		var v launch.CommTestArgs
		if err := parse(&v); err != nil {
			return nil, err
		}
		return a.crossTest(ctx, v)
	case wire.CmdCacheVerify:
		var v wire.CacheArgs
		if err := parse(&v); err != nil {
			return nil, err
		}
		return nil, a.models.verify(ctx, v.ModelID)
	case wire.CmdCacheDelete:
		var v wire.CacheArgs
		if err := parse(&v); err != nil {
			return nil, err
		}
		return nil, a.models.remove(ctx, v.ModelID, true)
	case wire.CmdModelImport:
		var v wire.ImportArgs
		if err := parse(&v); err != nil {
			return nil, err
		}
		return nil, a.importModel(ctx, v, partial)
	case wire.CmdUpgrade:
		var v wire.ImageArgs
		if err := parse(&v); err != nil {
			return nil, err
		}
		return nil, a.upgrade(ctx, v.Image, partial)
	case wire.CmdResolveImage:
		var v wire.ImageArgs
		if err := parse(&v); err != nil {
			return nil, err
		}
		return a.resolveImage(ctx, v.Image)
	case wire.CmdRemoveOrphans:
		n, err := a.removeOrphans(ctx)
		if err == nil && n > 0 {
			a.event(api.LevelInfo, "", "OrphansRemoved", fmt.Sprintf("已清理 %d 个旧容器", n))
		}
		return nil, err
	case wire.CmdLeave:
		var v wire.LeaveArgs
		if err := parse(&v); err != nil {
			return nil, err
		}
		return nil, a.leave(ctx, v.CleanCache)
	case bench.Cmd:
		var v bench.Args
		if err := parse(&v); err != nil {
			return nil, err
		}
		return a.benchmark(ctx, v, partial)
	case bench.CmdStop:
		var v bench.StopArgs
		if err := parse(&v); err != nil {
			return nil, err
		}
		a.stopBench(v.ID)
		return nil, nil
	case wire.CmdReadModelMeta:
		var v wire.PathArgs
		if err := parse(&v); err != nil {
			return nil, err
		}
		return a.readModelMeta(ctx, v.Path)
	}
	return nil, fmt.Errorf("这个版本的节点代理不支持指令 %q，请升级", typ)
}

func (a *Agent) checkPath(dir string) error {
	p, err := loadPolicy(a.d.policy())
	if err != nil {
		return err
	}
	return p.checkHostPath(dir, a.opt.DataDir)
}

func (a *Agent) readModelMeta(ctx context.Context, p string) ([]byte, error) {
	dir := p
	if id, ok := strings.CutPrefix(p, "cache:"); ok {
		if dir, ok = a.models.path(id); !ok {
			return nil, errors.New("本节点没有这个模型的完整缓存")
		}
	} else if err := a.checkPath(p); err != nil {
		return nil, err
	}
	name := "config.json"
	b, err := a.host.readFile(ctx, dir, name)
	if err != nil { // 由几个组件组成的图片模型只有这个文件
		if x, e := a.host.readFile(ctx, dir, wire.PipelineIndex); e == nil {
			b, err, name = x, nil, wire.PipelineIndex
		}
	}
	if err != nil {
		return nil, fmt.Errorf("读取 %s/%s 失败：%w", dir, name, err)
	}
	if !json.Valid(b) {
		return nil, fmt.Errorf("%s/%s 不是合法的 JSON", dir, name)
	}
	return b, nil
}

func (a *Agent) importModel(ctx context.Context, v wire.ImportArgs, partial func(string, any)) error {
	if err := a.checkPath(v.Path); err != nil {
		return err
	}
	if v.ModelID != wire.ModelID(v.Ref) {
		return errors.New("模型标识与来源、名字、版本不一致")
	}
	to := a.d.models()
	if v.SharedDir != "" {
		a.mu.Lock()
		dirs := a.settings.SharedDirs
		a.mu.Unlock()
		if !slices.Contains(dirs, v.SharedDir) {
			return fmt.Errorf("%s 不是本节点设置里的共享目录", v.SharedDir)
		}
		if err := a.checkPath(v.SharedDir); err != nil {
			return err
		}
		to = v.SharedDir
	}
	var last time.Time
	if err := a.host.importModel(ctx, v.Path, to, v.ModelID, v.Ref, func(done, total int64) {
		if time.Since(last) > time.Second {
			last = time.Now()
			partial(fmt.Sprintf("已导入 %s / %s", bytesText(done), bytesText(total)), nil)
		}
	}); err != nil {
		return fmt.Errorf("导入失败：%w", err)
	}
	if v.SharedDir != "" {
		if !a.models.adoptShared(ctx, v.ModelID, v.Ref, []string{v.SharedDir}) {
			return fmt.Errorf("已写入 %s，但读不到它的清单", v.SharedDir)
		}
		return nil
	}
	return a.models.adoptImport(v.ModelID, v.Ref)
}

func (a *Agent) resolveImage(ctx context.Context, image string) (*wire.ImageResult, error) {
	a.mu.Lock()
	s := a.settings
	a.mu.Unlock()
	ref, err := launch.RewriteImage(image, s.ImageRewrites)
	if err != nil {
		return nil, err
	}
	dg, err := a.dk.digest(ctx, ref, launch.RegistryAuth(ref, s.RegistrySecrets, a.secrets()))
	if err != nil {
		return nil, fmt.Errorf("查询镜像 %s 的摘要失败：%w", ref, err)
	}
	repo, err := launch.RepoName(image)
	if err != nil {
		return nil, err
	}
	return &wire.ImageResult{Image: repo + "@" + dg}, nil
}

// leave 在节点被移除时清理：停掉全部引擎，删除身份、清单和防火墙规则。
func (a *Agent) leave(ctx context.Context, cleanCache bool) error {
	a.mu.Lock()
	a.manifest = nil // 调和循环从此不再启动任何东西
	for _, m := range a.members {
		m.stop()
	}
	a.mu.Unlock()
	// 等成员协程都结束，之后不会再有人写状态文件。
	for {
		a.mu.Lock()
		n := len(a.members)
		a.mu.Unlock()
		if n == 0 {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("还有 %d 个成员没有停止", n)
		case <-time.After(200 * time.Millisecond):
		}
	}
	cs, err := a.dk.owned(ctx, "member")
	if err != nil {
		return err
	}
	for _, c := range cs {
		if err := a.dk.remove(ctx, c.ID, stopGrace); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(a.d.state("")); err != nil {
		return err
	}
	if cleanCache {
		if err := os.RemoveAll(a.d.models()); err != nil {
			return err
		}
	}
	if !a.opt.NoFirewall {
		removeFirewall()
	}
	return os.Remove(a.d.identity())
}

// leaveNow 停掉自己。用 docker stop 停止的容器不会再被 --restart unless-stopped 拉起。
func (a *Agent) leaveNow() {
	slog.Info("节点已被移除，节点代理停止工作")
	if a.self != "" {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), dockerSlow)
			defer cancel()
			_, _ = a.dk.c.ContainerStop(ctx, a.self, client.ContainerStopOptions{})
		}()
		time.Sleep(3 * time.Second)
	}
	a.quit(nil)
}

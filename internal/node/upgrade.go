// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/wire"
)

// 升级过程（引擎容器全程不动）：
//
//	旧：拉镜像 → 用同样的参数创建新容器 → 等它自检通过 → 写 go，断开控制面并停止工作
//	新：自检 → 写 ready → 等到 go → 正常运行 → 连上控制面后写 done，删除旧容器并接过它的名字
//
// 任何一步超时，旧容器删掉新容器，然后重启自己恢复工作。
const (
	upgradeFile   = "upgrade.json"
	upgradeEnv    = "YAIHUB_UPGRADE_FROM"
	upgradeChecks = 3
	checkInterval = 20 * time.Second
	takeoverLimit = 90 * time.Second
	stepReady     = "ready"
	stepGo        = "go"
	stepDone      = "done"
	stepFailed    = "failed"
)

type upgradeState struct {
	From    string `json:"from"`
	Step    string `json:"step"`
	Image   string `json:"image"`
	Message string `json:"message,omitempty"`
}

func (a *Agent) upgradeState() upgradeState {
	var s upgradeState
	_ = readJSON(a.d.state(upgradeFile), &s)
	return s
}

func (a *Agent) setUpgrade(s upgradeState) {
	if err := writeJSON(a.d.state(upgradeFile), s, 0o600); err != nil {
		slog.Error("保存升级状态失败", "err", err)
	}
}

func (a *Agent) waitStep(ctx context.Context, limit time.Duration, steps ...string) (upgradeState, bool) {
	for end := time.Now().Add(limit); time.Now().Before(end) && ctx.Err() == nil; time.Sleep(300 * time.Millisecond) {
		if s := a.upgradeState(); slices.Contains(steps, s.Step) {
			return s, true
		}
	}
	return a.upgradeState(), false
}

// upgrade 由旧版本执行。
func (a *Agent) upgrade(ctx context.Context, image string, partial func(string, any)) error {
	if a.self == "" {
		return fmt.Errorf("%w，请手动升级", errNotInContainer)
	}
	a.mu.Lock()
	s := a.settings
	a.mu.Unlock()
	partial("正在拉取新镜像", nil)
	ref, err := a.ensureImage(ctx, image, &s, func(pullState) {})
	if err != nil {
		return fmt.Errorf("拉取新镜像失败，继续使用旧版本：%w", err)
	}
	me, err := a.dk.inspect(ctx, a.self)
	if err != nil {
		return err
	}
	next := strings.TrimPrefix(me.Name, "/") + "-next"
	if err := a.dk.remove(ctx, next, 0); err != nil {
		return err
	}
	cfg := *me.Config
	h := *me.HostConfig
	cfg.Image, cfg.Hostname = ref, ""
	cfg.Env = append(slices.DeleteFunc(slices.Clone(cfg.Env), func(e string) bool { return strings.HasPrefix(e, upgradeEnv+"=") }), upgradeEnv+"="+a.self)
	cfg.Labels = map[string]string{wire.LabelOwned: "true", wire.LabelKind: "agent"}
	maps.Copy(cfg.Labels, userLabels(me.Config.Labels))
	h.RestartPolicy = container.RestartPolicy{Name: container.RestartPolicyDisabled} // 确认能用之前，失败就让它停着
	a.setUpgrade(upgradeState{From: a.self, Step: "starting", Image: ref})
	id, err := a.dk.create(ctx, client.ContainerCreateOptions{Config: &cfg, HostConfig: &h, Name: next})
	if err == nil {
		err = a.dk.start(ctx, id)
	}
	if err != nil {
		_ = a.dk.remove(context.WithoutCancel(ctx), next, 0)
		return fmt.Errorf("新版本启动失败，继续使用旧版本：%w", err)
	}
	partial("新版本正在自检", nil)
	ok := false
	why := ""
	for i := 1; i <= upgradeChecks && !ok; i++ {
		st, done := a.waitStep(ctx, checkInterval, stepReady, stepFailed)
		switch c, err := a.dk.inspect(ctx, id); {
		case done && st.Step == stepReady:
			ok = true
		case done:
			why = st.Message
		case err != nil:
			why = err.Error()
		case !c.State.Running:
			why = fmt.Sprintf("新容器已退出（%d）：%s", c.State.ExitCode, strings.Join(a.dk.tailLogs(ctx, id, 3), " "))
		default:
			why = "没有在规定时间内完成自检"
			continue
		}
		if !ok {
			break
		}
	}
	if !ok {
		_ = a.dk.remove(context.WithoutCancel(ctx), id, 0)
		a.setUpgrade(upgradeState{})
		return fmt.Errorf("新版本自检没有通过，已退回旧版本：%s", why)
	}
	partial("新版本自检通过，正在切换", nil)
	time.Sleep(500 * time.Millisecond) // 让进度发出去
	go a.handOver(id, ref)             //nolint:gosec // 交接要在连接断开之后继续
	<-ctx.Done()                       // 连接即将断开，结果由控制面按“新版本是否连上”判断
	return errors.New("正在切换到新版本")
}

// userLabels 去掉平台自己的标签。
func userLabels(in map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range in {
		if k != wire.LabelOwned && !strings.HasPrefix(k, wire.LabelOwned+".") {
			out[k] = v
		}
	}
	return out
}

// handOver 停下旧版本的全部工作，等新版本接管；失败时恢复。
func (a *Agent) handOver(id, image string) {
	a.quit(nil) // 停止所有循环，断开连接；进程还活着
	a.plug.Close()
	a.setUpgrade(upgradeState{From: a.self, Step: stepGo, Image: image})
	bg := context.Background()
	if _, ok := a.waitStep(bg, takeoverLimit, stepDone); ok {
		time.Sleep(30 * time.Second) // 新版本会删除这个容器
		os.Exit(0)
	}
	slog.Error("新版本没有接管，恢复旧版本")
	why := strings.Join(a.dk.tailLogs(bg, id, 1), " ")
	_ = a.dk.remove(bg, id, 0)
	a.setUpgrade(upgradeState{From: a.self, Step: "rolledback", Image: image, Message: why})
	os.Exit(1) // 由 Docker 重新拉起
}

// HandingOver 判断进程是否正在交接：Run 返回后不能立即退出。
func (a *Agent) HandingOver() bool {
	s := a.upgradeState()
	return s.From == a.self && a.self != "" && (s.Step == stepReady || s.Step == stepGo || s.Step == stepDone)
}

// beginUpgrade 在启动时处理升级：新版本自检并等待交接；旧版本报告上次升级失败。
// 返回的函数在新版本连上控制面后完成收尾。
func (a *Agent) beginUpgrade(ctx context.Context) (func(context.Context), error) {
	s := a.upgradeState()
	from := os.Getenv(upgradeEnv)
	if s.Step == "rolledback" && s.From == a.self {
		a.setUpgrade(upgradeState{})
		s.Step = ""
		a.event(api.LevelSerious, "", "AgentRolledBack", "升级到 "+s.Image+" 失败，已退回旧版本："+s.Message)
	}
	if s.From == a.self && a.self != "" && s.Step != "" {
		// 升级中途自己被重启过（例如主机重启）。
		if s.Step == stepDone {
			time.Sleep(10 * time.Second)
			return nil, errors.New("已由新版本接管，等待清理")
		}
		if me, err := a.dk.inspect(ctx, a.self); err == nil {
			_ = a.dk.remove(ctx, strings.TrimPrefix(me.Name, "/")+"-next", 0)
		}
		a.setUpgrade(upgradeState{})
		a.event(api.LevelWarn, "", "AgentUpgradeAborted", "升级被中断，继续使用旧版本")
	}
	if from == "" || s.From != from || s.Step == "" || s.Step == stepDone {
		return nil, nil
	}
	if s.Step == "starting" {
		if err := a.selfCheck(ctx); err != nil {
			a.setUpgrade(upgradeState{From: from, Step: stepFailed, Message: err.Error()})
			return nil, fmt.Errorf("升级自检没有通过：%w", err)
		}
		a.setUpgrade(upgradeState{From: from, Step: stepReady, Image: s.Image})
	}
	if _, ok := a.waitStep(ctx, takeoverLimit, stepGo); !ok {
		return nil, errors.New("旧版本没有交接")
	}
	// 旧进程可能在自检之后又写过状态，重新读取。
	st, err := openStore(a.d)
	if err != nil {
		return nil, err
	}
	a.st = st
	return func(ctx context.Context) { a.finishUpgrade(ctx, from) }, nil
}

// selfCheck 确认新版本在这台机器上能工作。
func (a *Agent) selfCheck(ctx context.Context) error {
	if _, err := a.dk.owned(ctx, "member"); err != nil {
		return err
	}
	if _, err := a.plug.Inventory(ctx); err != nil {
		return err
	}
	if a.models.h.python != "" {
		if _, err := os.Stat(a.models.h.python); err != nil {
			return fmt.Errorf("镜像里缺少下载器：%w", err)
		}
	}
	id := a.identity()
	tc, err := id.tls()
	if err != nil {
		return err
	}
	servers := splitServers(id.Server)
	if m, err := a.st.loadManifest(); err == nil {
		servers = splitServers(append(servers, m.GetServers()...)...)
	}
	for _, s := range servers {
		if _, _, err = probeServer(ctx, s, tc); err == nil {
			return nil
		}
	}
	return err
}

func (a *Agent) finishUpgrade(ctx context.Context, from string) {
	for { // 连上控制面并收到清单，才算接管成功
		a.mu.Lock()
		ok := a.fresh
		a.mu.Unlock()
		if ok {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
	name := ""
	policy := container.RestartPolicy{Name: container.RestartPolicyUnlessStopped}
	if old, err := a.dk.inspect(ctx, from); err == nil {
		name, policy = strings.TrimPrefix(old.Name, "/"), old.HostConfig.RestartPolicy
	}
	if _, err := a.dk.c.ContainerUpdate(ctx, a.self, client.ContainerUpdateOptions{RestartPolicy: &policy}); err != nil {
		slog.Error("设置重启策略失败", "err", err)
	}
	a.setUpgrade(upgradeState{From: from, Step: stepDone, Image: a.image})
	if err := a.dk.remove(ctx, from, 0); err != nil {
		slog.Error("删除旧的节点代理容器失败", "err", err)
	} else if name != "" {
		if _, err := a.dk.c.ContainerRename(ctx, a.self, client.ContainerRenameOptions{NewName: name}); err != nil {
			slog.Error("改名失败", "err", err)
		}
	}
	a.event(api.LevelGood, "", "AgentUpgraded", "节点代理已升级到 "+a.image+"，引擎没有重启")
}

func certPool(pem []byte) *x509.CertPool {
	p := x509.NewCertPool()
	p.AppendCertsFromPEM(pem)
	return p
}

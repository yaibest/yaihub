// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/plugin"
	"github.com/yaibest/yaihub/internal/wire"
)

// comm 按配置确定跨节点副本用哪块网卡、要不要用 RDMA。配置与机器不符时返回错误。
func (a *Agent) comm(s *api.EnvSettings) (*plugin.Comm, error) {
	bind, _ := a.addresses()
	name, err := commInterface(s.CommInterface, bind)
	if err != nil {
		return nil, err
	}
	inv, _ := a.inv.snapshot()
	return rdmaConfig(name, &s.Rdma, inv.Nics)
}

// commInterface 返回多机通信网卡：配置里写了就用它，否则用数据面地址所在的网卡。
func commInterface(want, bind string) (string, error) {
	if want != "" {
		i, err := net.InterfaceByName(want)
		if err != nil {
			return "", fmt.Errorf("本节点没有多机通信网卡 %s，请在节点设置里改正", want)
		}
		if i.Flags&net.FlagUp == 0 {
			return "", fmt.Errorf("多机通信网卡 %s 没有启用", want)
		}
		return want, nil
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	ip := net.ParseIP(bind)
	for _, i := range ifs {
		as, _ := i.Addrs()
		if slices.ContainsFunc(as, func(x net.Addr) bool { n, ok := x.(*net.IPNet); return ok && n.IP.Equal(ip) }) {
			return i.Name, nil
		}
	}
	return "", fmt.Errorf("找不到数据面地址 %s 所在的网卡，请在节点设置里指定多机通信网卡", bind)
}

func rdmaConfig(name string, s *api.RdmaSettings, nics []api.Nic) (*plugin.Comm, error) {
	var have []string
	for _, n := range nics {
		if n.RdmaDevice != "" {
			have = append(have, n.RdmaDevice)
		}
	}
	c := &plugin.Comm{Interface: name, RDMA: len(have) > 0}
	if s.Enabled != nil {
		c.RDMA = *s.Enabled
	}
	if !c.RDMA {
		return c, nil
	}
	if len(have) == 0 {
		return nil, errors.New("节点设置要求使用 RDMA，但本节点没有检测到 RDMA 网卡；请检查网卡驱动，或关闭 RDMA")
	}
	for _, d := range s.Devices {
		// 允许 mlx5_0:1 这样带端口号的写法。
		if n, _, _ := strings.Cut(d, ":"); !slices.Contains(have, n) {
			return nil, fmt.Errorf("节点设置里的 RDMA 设备 %s 不存在，本节点有：%s", d, strings.Join(have, "、"))
		}
	}
	c.RDMADevices, c.GIDIndex = s.Devices, s.GidIndex
	return c, nil
}

// crossTest 是多机通信测试在本节点的一份。每个节点一个容器：0 号执行测试，其余等它连过来。
func (a *Agent) crossTest(ctx context.Context, v launch.CommTestArgs) ([]api.CheckResult, error) {
	if v.Rank < 0 || v.Rank >= len(v.Hosts) || len(v.Hosts) < 2 || len(v.Devices) == 0 || v.Key == "" {
		return nil, errors.New("多机通信测试的参数不完整")
	}
	for _, h := range v.Hosts { // 会写进测试程序的配置
		if net.ParseIP(h) == nil {
			return nil, fmt.Errorf("节点地址 %q 不是 IP", h)
		}
	}
	_, dist, assigned, err := a.nodePorts()
	if err != nil {
		return nil, err
	}
	used := a.st.ports(memberKey{})
	for _, p := range assigned {
		markDist(used, p)
	}
	if v.Port < dist.from || v.Port > dist.to {
		return nil, fmt.Errorf("测试端口 %d 不在本节点的分布式端口区间 %d-%d 内", v.Port, dist.from, dist.to)
	}
	if v.Rank > 0 && (used[v.Port] || !portFree(v.Port)) {
		return nil, fmt.Errorf("测试端口 %d 已被占用，请换一个", v.Port)
	}
	if err := a.devicesIdle(ctx, v.Devices); err != nil {
		return nil, err
	}
	a.inv.mu.Lock()
	t := a.inv.comm
	a.inv.mu.Unlock()
	if t == nil || len(t.Launch) == 0 || len(t.Worker) == 0 {
		return nil, errors.New("设备插件没有提供多机通信测试")
	}
	a.mu.Lock()
	s := a.settings
	busy := len(a.testing) > 0
	if !busy {
		a.testing = slices.Delete(slices.Clone(v.Hosts), v.Rank, v.Rank+1)
	}
	a.mu.Unlock()
	if busy {
		return nil, errors.New("本节点正在做另一个多机通信测试")
	}
	a.applyFirewall()
	defer func() {
		a.mu.Lock()
		a.testing = nil
		a.mu.Unlock()
		a.applyFirewall()
	}()
	if err := a.fw.ready(); err != nil {
		return nil, err
	}
	image := firstOf(s.CommTestImage, a.opt.CommTestImage, t.Image)
	if image == "" {
		return nil, errors.New("没有配置通信测试镜像，请在设置里填写 commTestImage")
	}
	ref, err := a.ensureImage(ctx, image, &s, func(pullState) {})
	if err != nil {
		return nil, fmt.Errorf("拉取通信测试镜像 %s 失败：%w", image, err)
	}
	c, err := a.comm(&s)
	if err != nil {
		return nil, err
	}
	al, err := a.plug.Allocate(ctx, v.Devices, c)
	if err != nil {
		return nil, err
	}
	dir, err := a.commFiles(&v)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	cmd := t.Worker
	if v.Rank == 0 {
		cmd = t.Launch
	}
	h := &container.HostConfig{NetworkMode: "host", ShmSize: 8 << 30, SecurityOpt: []string{"no-new-privileges"},
		Mounts:    []mount.Mount{{Type: mount.TypeBind, Source: dir, Target: launch.CommMount, ReadOnly: true}},
		Resources: container.Resources{Ulimits: []*container.Ulimit{{Name: "memlock", Soft: -1, Hard: -1}}}}
	a.injectDevices(ctx, h, al)
	cfg := &container.Config{Image: ref, Entrypoint: cmd[:1], Cmd: cmd[1:], Env: []string{
		"YAIHUB_COMM_RANK=" + strconv.Itoa(v.Rank), "YAIHUB_COMM_ADDRESS=" + v.Hosts[v.Rank], "YAIHUB_COMM_PORT=" + strconv.Itoa(v.Port), "YAIHUB_COMM_DEVICES=" + strconv.Itoa(len(v.Devices))}}
	for _, m := range []map[string]string{al.DefaultEnv, s.Env, al.Env} { // 后面的覆盖前面的
		for k, x := range m {
			cfg.Env = append(cfg.Env, k+"="+x)
		}
	}
	lines, code, err := a.dk.runOnce(ctx, client.ContainerCreateOptions{Config: cfg, HostConfig: h}, nil)
	if err == nil && code != 0 {
		err = fmt.Errorf("退出码 %d", code)
	}
	if err != nil {
		err = fmt.Errorf("测试没有完成（%w）：%s", err, a.redact(strings.Join(lastN(lines, 5), " ")))
	}
	if v.Rank > 0 {
		return []api.CheckResult{}, err
	}
	r := failed(launch.CommTestName, "检查节点之间的网络、RDMA 配置和多机通信网卡，再重新测试", "")
	r.Target = strings.Join(v.Hosts[1:], "、")
	if err != nil {
		r.Message = err.Error()
		return []api.CheckResult{r}, nil
	}
	if r.Value, err = bandwidth(t, lines); err != nil {
		r.Message = err.Error()
		return []api.CheckResult{r}, nil
	}
	way := "以太网 " + c.Interface
	if c.RDMA {
		way = "RDMA"
	}
	r.Ok, r.Fix, r.Unit, r.Message = true, "", t.Unit, fmt.Sprintf("%d 个节点、每个 %d 张卡，带宽 %g %s（%s）", len(v.Hosts), len(v.Devices), r.Value, t.Unit, way)
	return []api.CheckResult{r}, nil
}

// bandwidth 从测试输出里取带宽。
func bandwidth(t *plugin.CommTest, lines []string) (float64, error) {
	re, err := regexp.Compile(t.Pattern)
	if err != nil {
		return 0, fmt.Errorf("设备插件给出的结果格式不合法：%w", err)
	}
	g := re.FindStringSubmatch(strings.Join(lines, "\n"))
	if len(g) < 2 {
		return 0, errors.New("测试输出里没有带宽结果")
	}
	return strconv.ParseFloat(g[1], 64)
}

// commFiles 写出测试容器需要的文件。目录只有 root 能读，测试结束后删除。
func (a *Agent) commFiles(v *launch.CommTestArgs) (string, error) {
	dir, err := os.MkdirTemp(a.d.state(""), "comm-") // 默认权限 0700
	if err != nil {
		return "", err
	}
	known := ""
	for _, h := range v.Hosts {
		known += fmt.Sprintf("[%s]:%d %s\n", h, v.Port, v.Public)
	}
	for name, s := range map[string]string{"hosts": strings.Join(v.Hosts, "\n") + "\n", "key": v.Key, "authorized_keys": v.Public + "\n", "known_hosts": known} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return "", err
		}
	}
	return dir, nil
}

// cleanCommFiles 删除上次异常退出时留下的测试文件，里面有私钥。
func (a *Agent) cleanCommFiles() {
	old, _ := filepath.Glob(a.d.state("comm-*"))
	for _, p := range old {
		_ = os.RemoveAll(p)
	}
}

// devicesIdle 确认这些卡都在，并且没有副本在用。
func (a *Agent) devicesIdle(ctx context.Context, uuids []string) error {
	_, devs := a.inv.snapshot()
	for _, u := range uuids {
		i := slices.IndexFunc(devs, func(d api.Device) bool { return d.Uuid == u })
		if i < 0 || devs[i].Missing || devs[i].MigEnabled || devs[i].MigParent != "" {
			return fmt.Errorf("加速卡 %s 不能用于通信测试", u)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cs, err := a.dk.owned(ctx, "member")
	if err != nil {
		return err
	}
	for _, c := range cs {
		if c.State == container.StateRunning && slices.ContainsFunc(uuids, func(u string) bool { return slices.Contains(strings.Split(c.Labels[wire.LabelDevices], ","), u) }) {
			return errors.New("加速卡上还有副本，请先排空节点")
		}
	}
	return nil
}

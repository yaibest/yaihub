// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/plugin"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	minDocker    = "25.0"
	minKernel    = "5.4"
	probeMinWait = 12 * time.Second
	probeAfter   = 3 * time.Second
	diskTestSize = 1 << 30
	netTestBytes = 32 << 20
	netTestTime  = 8 * time.Second
)

func passed(name, format string, args ...any) api.CheckResult {
	return api.CheckResult{Name: name, Ok: true, Message: fmt.Sprintf(format, args...)}
}

func failed(name, fix, format string, args ...any) api.CheckResult {
	return api.CheckResult{Name: name, Message: fmt.Sprintf(format, args...), Fix: fix}
}

func skipped(name, why string) api.CheckResult {
	return api.CheckResult{Name: name, Skipped: true, Message: why}
}

// Preflight 是接入前检查，见设计 13。任何一项不通过都应停止加入。
func (a *Agent) Preflight(ctx context.Context) []api.CheckResult {
	var out []api.CheckResult
	add := func(c ...api.CheckResult) { out = append(out, c...) }

	info, err := a.dk.info(ctx)
	if err != nil {
		return []api.CheckResult{failed("Docker", "确认 Docker 正在运行，并且启动命令带有 -v /var/run/docker.sock:/var/run/docker.sock", "%v", err)}
	}
	if info.OSType != "linux" || catalog.VersionLess(numbers(info.KernelVersion), minKernel) {
		add(failed("操作系统与内核", "使用内核 "+minKernel+" 以上的 Linux 发行版", "%s，内核 %s", info.OperatingSystem, info.KernelVersion))
	} else {
		add(passed("操作系统与内核", "%s，内核 %s", info.OperatingSystem, info.KernelVersion))
	}
	if v := numbers(info.ServerVersion); v != "" && catalog.VersionLess(v, minDocker) {
		add(failed("Docker", "升级到 Docker "+minDocker+" 或更新的版本", "当前版本是 %s", info.ServerVersion))
	} else {
		add(passed("Docker", "版本 %s；引擎容器的日志由平台单独设置轮转上限", info.ServerVersion))
	}

	inv, err := a.plug.Inventory(ctx)
	switch {
	case err != nil:
		add(failed("加速卡", "确认驱动已安装，并且启动命令带有 --gpus all", "%v", err))
	case len(inv.Devices) == 0:
		add(failed("加速卡", "确认驱动已安装，并且启动命令带有 --gpus all", "没有检测到加速卡"))
	default:
		add(inv.Checks...)
		add(passed("加速卡", "检测到 %d 张 %s", len(inv.Devices), inv.Devices[0].Model))
		if i := slices.IndexFunc(inv.Devices, func(d plugin.Device) bool { return !d.MIGEnabled }); i >= 0 {
			add(a.checkInjection(ctx, inv.Devices[i].UUID))
		}
	}

	if a.opt.Server != "" {
		var lat, skew time.Duration
		tc, err := a.serverTLS()
		if err == nil {
			for _, server := range splitServers(a.opt.Server) { // 有一个实例能连上就能加入
				if lat, skew, err = probeServer(ctx, server, tc); err == nil {
					break
				}
			}
		}
		if err != nil {
			add(failed("连接控制面", "检查 --server 地址，以及到控制面端口的防火墙和安全组", "%v", err))
		} else {
			add(passed("连接控制面", "延迟 %d 毫秒", lat.Milliseconds()), clockCheck(skew))
		}
	} else {
		add(skipped("连接控制面", "没有指定 --server"))
	}

	total, free, err := diskUsage(a.d.models())
	need := int64(a.opt.MinDiskGB) << 30
	switch {
	case a.self != "" && !a.dataMounted:
		add(failed("磁盘", fmt.Sprintf("启动命令要带有 -v %[1]s:%[1]s，主机和容器里的路径必须相同", a.opt.DataDir), "数据目录 %s 没有从主机挂载，引擎读不到模型，升级后也会丢失节点身份", a.opt.DataDir))
	case err != nil:
		add(failed("磁盘", "确认启动命令带有 -v /var/lib/yaihub:/var/lib/yaihub", "%v", err))
	case free < need:
		add(failed("磁盘", "清理或扩容模型缓存所在的磁盘，或把数据目录挂到更大的卷上", "总容量 %s，可用 %s，至少需要 %s", bytesText(total), bytesText(free), bytesText(need)))
	default:
		add(passed("磁盘", "总容量 %s，可用 %s", bytesText(total), bytesText(free)))
	}
	add(a.portCheck())
	if a.opt.NoFirewall {
		add(skipped("主机防火墙", "已用测试参数关闭"))
	} else if err := a.fw.probe(); err != nil { // 只试探，不写规则：检查可能不通过，节点也还没加入
		add(failed("主机防火墙", "启动命令要带有 --cap-add NET_ADMIN 和 --network host，内核要支持 nftables", "%v", err))
	} else {
		add(passed("主机防火墙", "可以限制引擎端口的访问来源"))
	}
	add(a.memlockCheck(ctx))
	return out
}

func (a *Agent) serverTLS() (*tls.Config, error) {
	a.mu.Lock()
	id := a.id
	a.mu.Unlock()
	if id != nil {
		return id.tls()
	}
	if a.opt.CASHA256 == "" {
		return nil, errors.New("没有指定 --ca-sha256")
	}
	return pki.PinnedConfig(a.opt.CASHA256), nil
}

var numberRe = regexp.MustCompile(`^\d+(\.\d+)*`)

func numbers(v string) string { return numberRe.FindString(v) }

func clockCheck(skew time.Duration) api.CheckResult {
	c := passed("时间同步", "与控制面相差 %.1f 秒", skew.Abs().Seconds())
	c.Value, c.Unit = float64(skew.Milliseconds()), "ms"
	// 控制面返回的时间只精确到秒，留出半秒误差。
	if skew.Abs() > skewWarn+500*time.Millisecond {
		c.Ok, c.Fix = false, "启用 chrony 或 systemd-timesyncd，并确认能访问时间服务器"
	}
	return c
}

// checkInjection 用与引擎相同的方式把一张卡交给一个一次性容器，确认容器运行时能用。
func (a *Agent) checkInjection(ctx context.Context, uuid string) api.CheckResult {
	const name, fix = "加速卡注入容器", "安装厂商的容器工具包（NVIDIA 是 nvidia-container-toolkit），执行 nvidia-ctk runtime configure --runtime=docker 后重启 Docker"
	if a.image == "" {
		return skipped(name, "节点代理没有以容器方式运行，无法测试")
	}
	al, err := a.plug.Allocate(ctx, []string{uuid}, nil)
	if err != nil {
		return failed(name, fix, "%v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	h := &container.HostConfig{NetworkMode: "none"}
	a.injectDevices(ctx, h, al)
	_, code, err := a.dk.runOnce(ctx, client.ContainerCreateOptions{Config: &container.Config{Image: a.image, Entrypoint: []string{"yaihub-node"}, Cmd: []string{"version"}}, HostConfig: h}, nil)
	if err == nil && code != 0 {
		err = fmt.Errorf("测试容器的退出码是 %d", code)
	}
	if err != nil {
		return failed(name, fix, "%v", err)
	}
	return passed(name, "容器可以使用加速卡")
}

func (a *Agent) injectDevices(ctx context.Context, h *container.HostConfig, al *plugin.Allocation) {
	cdi := len(al.CDI) > 0
	if info, err := a.dk.info(ctx); err == nil && al.Request != nil {
		cdi = cdi && slices.ContainsFunc(info.DiscoveredDevices, func(d deviceInfo) bool { return d.ID == al.CDI[0] })
	}
	launch.Inject(h, al, cdi)
}

// portCheck 检查端口区间：不能和系统临时端口重叠，里面也不能有平台以外的程序，否则防火墙会拦住它们。
func (a *Agent) portCheck() api.CheckResult {
	const name = "端口"
	r, err1 := parsePorts(a.opt.ReplicaPorts, defaultReplicaPorts)
	d, err2 := parsePorts(a.opt.DistPorts, defaultDistPorts)
	if err := errors.Join(err1, err2); err != nil {
		return failed(name, "改正 --replica-ports 和 --dist-ports", "%v", err)
	}
	if r.overlaps(d) {
		return failed(name, "让 --replica-ports 和 --dist-ports 不重叠", "推理端口 %s 和分布式端口 %s 重叠", r, d)
	}
	var eph portRange
	if f := strings.Fields(readTrim("/proc/sys/net/ipv4/ip_local_port_range")); len(f) == 2 {
		eph.from, _ = strconv.Atoi(f[0])
		eph.to, _ = strconv.Atoi(f[1])
	}
	reserved := readTrim("/proc/sys/net/ipv4/ip_local_reserved_ports")
	text := portsText(r, d)
	if (r.overlaps(eph) && !portsReserved(reserved, r)) || (d.overlaps(eph) && !portsReserved(reserved, d)) {
		return failed(name, "执行 sysctl -w net.ipv4.ip_local_reserved_ports="+text+" 并写入 /etc/sysctl.d/", "系统临时端口 %s 与引擎端口 %s 重叠", eph, text)
	}
	if busy := a.foreignPorts(r, d); len(busy) > 0 {
		fix := "换一段没有程序在用的端口：在加入命令末尾加上 --replica-ports 和 --dist-ports"
		if x, y := suggestPorts(listening(), eph); x != "" {
			fix = fmt.Sprintf("换一段端口：在加入命令末尾加上 --replica-ports %s --dist-ports %s", x, y)
		}
		return failed(name, fix, "%s 里有平台以外的程序在用 %s；平台会限制外部访问这段端口，可能影响它们", text, listPorts(busy))
	}
	return passed(name, "%s 没有其他程序在用", text)
}

// loopback 判断 /proc/net/tcp 里的地址是不是回环地址。地址按 4 字节一组、每组小端写成十六进制。
func loopback(hex string) bool {
	switch len(hex) {
	case 8:
		return strings.HasSuffix(hex, "7F")
	case 32:
		return hex == "00000000000000000000000001000000" || (strings.HasPrefix(hex, "0000000000000000FFFF0000") && strings.HasSuffix(hex, "7F"))
	}
	return false
}

// portsReserved 判断区间是否整段写在 ip_local_reserved_ports 里。
func portsReserved(list string, r portRange) bool {
	from := r.from
	for _, s := range strings.Split(list, ",") { // 内核按从小到大输出
		a, b, ok := strings.Cut(strings.TrimSpace(s), "-")
		if !ok {
			b = a
		}
		lo, err1 := strconv.Atoi(a)
		hi, err2 := strconv.Atoi(b)
		if err1 == nil && err2 == nil && lo <= from && hi >= from {
			from = hi + 1
		}
	}
	return from > r.to
}

// listening 返回正在监听的 TCP 端口；值表示其他主机能不能访问到，只监听本机回环地址的不能。
func listening() map[int]bool {
	out := map[int]bool{}
	for _, n := range []string{"tcp", "tcp6"} {
		for _, l := range strings.Split(readTrim("/proc/net/"+n), "\n") {
			f := strings.Fields(l)
			if len(f) < 4 || f[3] != "0A" {
				continue
			}
			if i := strings.LastIndexByte(f[1], ':'); i >= 0 {
				if p, err := strconv.ParseInt(f[1][i+1:], 16, 32); err == nil {
					out[int(p)] = out[int(p)] || !loopback(f[1][:i])
				}
			}
		}
	}
	return out
}

// memlockCheck 用与引擎相同的设置启动一次性容器，确认里面的 memlock 真的不受限。
func (a *Agent) memlockCheck(ctx context.Context) api.CheckResult {
	const name = "内核参数"
	if a.image == "" {
		return skipped(name, "节点代理没有以容器方式运行，无法测试")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, code, err := a.dk.runOnce(ctx, client.ContainerCreateOptions{Config: &container.Config{Image: a.image, Entrypoint: []string{"yaihub-node"}, Cmd: []string{"host-helper", "memlock"}},
		HostConfig: &container.HostConfig{NetworkMode: "none", Resources: container.Resources{Ulimits: []*container.Ulimit{{Name: "memlock", Soft: -1, Hard: -1}}}}}, nil)
	if err == nil && code != 0 {
		err = errors.New(strings.Join(lastN(out, 1), ""))
	}
	if err != nil {
		return failed(name, "检查 Docker 服务自身的 memlock 限制（systemd 里是 LimitMEMLOCK=infinity）", "容器的 memlock 不能设为不受限：%v", err)
	}
	return passed(name, "容器的 memlock 可以不受限")
}

// connectivity 逐项测试网络。网关的反向测试由控制面安排，这里只负责监听。
func (a *Agent) connectivity(ctx context.Context, partial func(string, any)) ([]api.CheckResult, error) {
	bind, public := a.addresses()
	a.mu.Lock()
	s := a.settings
	a.mu.Unlock()
	r, _, err := a.portRanges(&s)
	if err != nil {
		return nil, err
	}
	a.portMu.Lock()
	port, err := pickPort(r, a.st.ports(memberKey{}), nil, portFree)
	var ln net.Listener
	if err == nil {
		ln, err = (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(bind, strconv.Itoa(port)))
	}
	a.portMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("无法监听测试端口：%w", err)
	}
	defer func() { _ = ln.Close() }()
	seen := make(chan struct{}, 64)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			_, _ = c.Write([]byte("yaihub\n"))
			_ = c.Close()
			poke(seen)
		}
	}()
	partial("", wire.ProbeListen{ProbeAddress: net.JoinHostPort(public, strconv.Itoa(port))})
	quiet := time.NewTimer(probeMinWait)
	defer quiet.Stop()

	var mu sync.Mutex
	var wg sync.WaitGroup
	var out []api.CheckResult
	run := func(f func() []api.CheckResult) {
		wg.Go(func() {
			x := f()
			mu.Lock()
			out = append(out, x...)
			mu.Unlock()
		})
	}
	for i, server := range a.servers() {
		run(func() []api.CheckResult {
			id := a.identity()
			tc, err := id.tls()
			var lat, skew time.Duration
			if err == nil {
				lat, skew, err = probeServer(ctx, server, tc)
			}
			if err != nil {
				c := failed("控制面", "检查到控制面端口的网络", "%v", err)
				c.Target = server
				return []api.CheckResult{c}
			}
			c := passed("控制面", "连接和证书正常")
			c.Target, c.Value, c.Unit = server, float64(lat.Microseconds())/1000, "ms"
			if i > 0 {
				return []api.CheckResult{c}
			}
			return []api.CheckResult{c, clockCheck(skew)}
		})
	}
	if s.Offline {
		out = append(out, skipped("镜像仓库", "节点设置了离线运行"), skipped("模型源", "节点设置了离线运行"))
	} else {
		for _, h := range a.registries(&s) {
			run(func() []api.CheckResult { return []api.CheckResult{a.checkRegistry(ctx, h, &s)} })
		}
		for _, x := range []struct{ name, url, set string }{{"Hugging Face", "https://huggingface.co", s.Huggingface.Endpoint}, {"ModelScope", "https://www.modelscope.cn", s.Modelscope.Endpoint}} {
			run(func() []api.CheckResult {
				return []api.CheckResult{a.checkSource(ctx, x.name, firstOf(x.set, x.url), &s)}
			})
		}
	}
	out = append(out, skipped("同资源池的其他节点", "由多机通信测试检查"))
	wg.Wait()
	for wait := true; wait; {
		select {
		case <-ctx.Done():
			wait = false
		case <-seen:
			quiet.Reset(probeAfter)
		case <-quiet.C:
			wait = false
		}
	}
	slices.SortStableFunc(out, func(x, y api.CheckResult) int { return strings.Compare(x.Name, y.Name) })
	return out, nil
}

func firstOf(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// registries 是部署用到的镜像仓库。
func (a *Agent) registries(s *api.EnvSettings) []string {
	set := map[string]bool{}
	for ref := range a.keepImages() {
		set[launch.RegistryHost(ref)] = true
	}
	for _, v := range a.secrets() {
		if v.Type == string(api.SecretRegistry) {
			set[launch.CleanRegistry(v.Registry)] = true
		}
	}
	if len(set) == 0 {
		if ref, err := launch.RewriteImage("docker.io/library/x", s.ImageRewrites); err == nil {
			set[launch.RegistryHost(ref)] = true
		}
	}
	return catalog.SortedKeys(set)
}

func (a *Agent) httpClient(s *api.EnvSettings) *http.Client {
	cfg := proxyConfig{httpProxy: s.HttpProxy, httpsProxy: s.HttpsProxy, noProxy: s.NoProxy}
	return &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: a.clientTLS(), Proxy: func(r *http.Request) (*url.URL, error) {
		return cfg.upstream(r.URL.Hostname(), r.URL.Scheme == "https")
	}}}
}

func (a *Agent) clientTLS() *tls.Config {
	c := &tls.Config{MinVersion: tls.VersionTLS12}
	if f := a.ca(); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			c.RootCAs = certPool(b)
		}
	}
	return c
}

func (a *Agent) checkRegistry(ctx context.Context, host string, s *api.EnvSettings) api.CheckResult {
	const name, fix = "镜像仓库", "检查网络、代理、内部 CA 和镜像改写规则"
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	addr := host
	if host == "docker.io" {
		addr = "registry-1.docker.io"
	}
	c := failed(name, fix, "")
	c.Target = host
	start := time.Now()
	hc := a.httpClient(s)
	if err := pingRegistry(ctx, hc, "https://"+addr); err != nil {
		c.Message = err.Error()
		if host != "docker.io" {
			return c
		}
		// Docker 自己配置的镜像站只对 docker.io 生效；拉取时先走镜像站，所以直连不通也没关系。
		info, ierr := a.dk.info(ctx)
		if ierr != nil || info.RegistryConfig == nil {
			return c
		}
		if m := firstMirror(ctx, hc, info.RegistryConfig.Mirrors); m != "" {
			c.Ok, c.Message, c.Fix = true, "直连不通，但 Docker 配置的镜像站 "+m+" 可以访问", ""
		} else if n := len(info.RegistryConfig.Mirrors); n > 0 {
			c.Message += fmt.Sprintf("；Docker 配置的 %d 个镜像站也都不通", n)
		}
		return c
	}
	c.Value, c.Unit = float64(time.Since(start).Milliseconds()), "ms"
	if v := launch.RegistryAuth(host+"/x/y", s.RegistrySecrets, a.secrets()); v != nil {
		if _, err := a.dk.c.RegistryLogin(ctx, client.RegistryLoginOptions{Username: v.Username, Password: v.Value, ServerAddress: host}); err != nil {
			c.Message, c.Fix = a.redact("可以访问，但凭据无效："+err.Error()), "更新这个镜像仓库的凭据"
			return c
		}
		c.Ok, c.Message, c.Fix = true, "可以访问，凭据有效", ""
		return c
	}
	c.Ok, c.Message, c.Fix = true, "可以访问（没有配置凭据）", ""
	return c
}

// pingRegistry 确认 base 上是一个能访问的镜像仓库；要求登录也算能访问。
func pingRegistry(ctx context.Context, hc *http.Client, base string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(base, "/")+"/v2/", nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusUnauthorized {
		return errors.New("返回 " + resp.Status)
	}
	return nil
}

// firstMirror 返回第一个能访问的镜像站；地址里可能带凭据，只返回主机名。
func firstMirror(ctx context.Context, hc *http.Client, mirrors []string) string {
	for _, m := range mirrors {
		if u, err := url.Parse(m); err == nil && pingRegistry(ctx, hc, m) == nil {
			return u.Host
		}
	}
	return ""
}

func (a *Agent) checkSource(ctx context.Context, name, endpoint string, s *api.EnvSettings) api.CheckResult {
	c := failed("模型源 "+name, "检查网络和代理，或配置镜像站地址；不使用这个模型源时可以忽略", "")
	c.Target = endpoint
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint, nil)
	if err == nil {
		var resp *http.Response
		if resp, err = a.httpClient(s).Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode >= 500 {
				err = errors.New("返回 " + resp.Status)
			}
		}
	}
	if err != nil {
		c.Message = err.Error()
		return c
	}
	c.Ok, c.Message, c.Fix, c.Value, c.Unit = true, "可以访问", "", float64(time.Since(start).Milliseconds()), "ms"
	return c
}

// acceptance 是节点验收，结果由控制面保存为基线。
func (a *Agent) acceptance(ctx context.Context, progress func(string)) ([]api.CheckResult, error) {
	a.mu.Lock()
	n := len(a.members)
	a.mu.Unlock()
	if n > 0 {
		return nil, errors.New("节点上还有副本，验收会占用加速卡；请先排空")
	}
	progress("检查加速卡")
	a.scanDevices(ctx)
	_, devs := a.inv.snapshot()
	var bad []string
	for _, d := range devs {
		if d.Health != api.DeviceHealthy {
			bad = append(bad, fmt.Sprintf("第 %d 张：%s", d.Index, d.HealthReason))
		}
	}
	gpu := passed("加速卡健康", "%d 张卡全部正常", len(devs))
	gpu.Value, gpu.Unit = float64(len(devs)-len(bad)), "张"
	if len(bad) > 0 || len(devs) == 0 {
		gpu.Ok, gpu.Message, gpu.Fix = false, firstOf(strings.Join(bad, "；"), "没有检测到加速卡"), "处理有问题的卡后重新验收"
	}
	out := []api.CheckResult{gpu}
	a.inv.mu.Lock()
	out = append(out, a.inv.checks...)
	comm := a.inv.comm
	a.inv.mu.Unlock()
	progress("测试多卡通信")
	out = append(out, a.commTest(ctx, comm, devs))
	progress("测试磁盘读取速度")
	out = append(out, a.diskTest(ctx))
	progress("测试网络")
	return append(out, a.networkTest(ctx)), nil
}

func (a *Agent) commTest(ctx context.Context, t *plugin.CommTest, devs []api.Device) api.CheckResult {
	const name = "单机多卡通信"
	if t == nil || len(t.Command) == 0 {
		return skipped(name, "只有一张卡，或设备插件没有提供通信测试")
	}
	a.mu.Lock()
	s := a.settings
	a.mu.Unlock()
	image := firstOf(s.CommTestImage, a.opt.CommTestImage, t.Image)
	if image == "" {
		return skipped(name, "没有配置通信测试镜像；请在设置的 commTestImage 里指定，要求见节点文档")
	}
	const fix = "检查加速卡之间的互联和驱动，再重新验收"
	ref, err := a.ensureImage(ctx, image, &s, func(pullState) {})
	if err != nil {
		return failed(name, "检查通信测试镜像的地址和凭据", "拉取 %s 失败：%v", image, err)
	}
	var ids []string
	for _, d := range devs {
		if !d.Missing && !d.MigEnabled && d.MigParent == "" {
			ids = append(ids, d.Uuid)
		}
	}
	al, err := a.plug.Allocate(ctx, ids, nil)
	if err != nil {
		return failed(name, fix, "%v", err)
	}
	c, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	h := &container.HostConfig{NetworkMode: "none", ShmSize: 8 << 30, Resources: container.Resources{Ulimits: []*container.Ulimit{{Name: "memlock", Soft: -1, Hard: -1}}}}
	a.injectDevices(c, h, al)
	cfg := &container.Config{Image: ref, Entrypoint: t.Command[:1], Cmd: t.Command[1:]}
	for k, v := range al.Env {
		cfg.Env = append(cfg.Env, k+"="+v)
	}
	lines, code, err := a.dk.runOnce(c, client.ContainerCreateOptions{Config: cfg, HostConfig: h}, nil)
	if err != nil || code != 0 {
		return failed(name, fix, "测试没有完成（退出码 %d，%v）：%s", code, err, strings.Join(lastN(lines, 3), " "))
	}
	v, err := bandwidth(t, lines)
	if err != nil {
		return failed(name, fix, "%v", err)
	}
	r := passed(name, "带宽 %g %s", v, t.Unit)
	r.Value, r.Unit = v, t.Unit
	return r
}

// diskTest 测顺序读速度，结果同时记入盘点数据。
func (a *Agent) diskTest(ctx context.Context) api.CheckResult {
	const name, fix = "磁盘顺序读", "模型缓存建议放在本地 NVMe 盘上"
	_, free, err := diskUsage(a.d.models())
	if err != nil {
		return failed(name, fix, "%v", err)
	}
	size := min(int64(diskTestSize), free/10)
	p := filepath.Join(a.d.models(), helperHome, "disk-test")
	defer func() { _ = os.Remove(p) }()
	speed, err := readSpeed(ctx, p, size)
	if err != nil {
		return failed(name, fix, "%v", err)
	}
	_ = writeJSON(a.d.state("disk.json"), map[string]float64{"readMBps": speed}, 0o600)
	a.inv.mu.Lock()
	a.inv.inv.Disk.ReadMBps = speed
	a.inv.mu.Unlock()
	r := passed(name, "%.0f MB/s", speed)
	r.Value, r.Unit = speed, "MB/s"
	return r
}

func readSpeed(ctx context.Context, p string, size int64) (float64, error) {
	f, err := os.Create(p)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 4<<20)
	for i := range buf {
		buf[i] = byte(i * 7)
	}
	for n := int64(0); n < size && err == nil; n += int64(len(buf)) {
		if err = ctx.Err(); err == nil {
			_, err = f.Write(buf)
		}
	}
	if err = errors.Join(err, f.Sync()); err != nil {
		return 0, err
	}
	dropCache(f)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	start := time.Now()
	n, err := io.CopyBuffer(struct{ io.Writer }{io.Discard}, &ctxReader{ctx, f}, buf)
	if err != nil {
		return 0, err
	}
	return float64(n) / 1e6 / time.Since(start).Seconds(), nil
}

// networkTest 从模型源下载一小段公开文件，估计下载速度。
func (a *Agent) networkTest(ctx context.Context) api.CheckResult {
	const name = "网络下载速度"
	a.mu.Lock()
	s := a.settings
	a.mu.Unlock()
	if s.Offline {
		return skipped(name, "节点设置了离线运行")
	}
	base := strings.TrimSuffix(firstOf(s.Huggingface.Endpoint, "https://huggingface.co"), "/")
	c := failed(name, "检查网络和代理；只用本地模型时可以忽略", "")
	c.Target = base
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/openai-community/gpt2/resolve/main/model.safetensors", nil)
	if err != nil {
		c.Message = err.Error()
		return c
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", netTestBytes-1))
	resp, err := a.httpClient(&s).Do(req)
	if err != nil {
		c.Message = err.Error()
		return c
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		c.Message = "返回 " + resp.Status
		return c
	}
	start := time.Now()
	stop := time.AfterFunc(netTestTime, cancel)
	defer stop.Stop()
	n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, netTestBytes))
	speed := float64(n) / 1e6 / max(time.Since(start).Seconds(), 0.001)
	if n == 0 {
		c.Message = "没有收到数据"
		return c
	}
	c.Ok, c.Fix, c.Message, c.Value, c.Unit = true, "", fmt.Sprintf("%.1f MB/s", speed), speed, "MB/s"
	return c
}

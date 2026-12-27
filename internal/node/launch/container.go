// SPDX-License-Identifier: Apache-2.0

// Package launch 把清单里的一个成员变成 Docker 的创建参数和等价命令。
// 全部是纯函数，不访问 Docker；节点代理启动容器、控制面预览命令用的是同一段代码。
package launch

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/catalog"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/plugin"
	"github.com/yaibest/yaihub/internal/wire"
)

const (
	// ModelMount 是模型在容器里的路径。
	ModelMount = "/model"
	// CAMount 是企业 CA 证书包在容器里的路径。
	CAMount = "/etc/yaihub/ca-bundle.crt"
	// LabelMemoryBudget 标在共享一张卡的容器上，值是显存预算。
	LabelMemoryBudget = "yaihub.memory-budget"

	stopSeconds = 30
	logMaxSize  = "100m"
	logMaxFile  = "5"
)

// Input 是生成容器所需的全部信息。
type Input struct {
	Member   *pb.DesiredMember
	Spec     *api.DeploymentSpec
	Engine   *api.EngineVersionSpec
	Settings *api.EnvSettings
	Secrets  map[string]*pb.SecretValue

	Image       string            // 实际使用的镜像：已改写，或是派生镜像
	Base        string            // 派生镜像的基础镜像，只用于说明
	ModelPath   string            // 主机上的模型目录
	Adapters    map[string]string // LoRA 适配器名 → 主机上的目录
	CacheMounts []CacheMount      // 编译缓存，可写
	Address     string            // 数据面地址
	Port        int
	DistPort    int
	EngineKey   string

	Allocation *plugin.Allocation
	UseCDI     bool   // Docker 能识别 Allocation 里的 CDI 名字
	Cpuset     string // 与加速卡同一 NUMA 节点的 CPU
	CpusetMems string // 同一 NUMA 节点的内存
	// MemoryFraction 是显存预算占整张卡的比例；0 表示独占。
	MemoryFraction float64
	// MemoryFractionFree 是显存预算占启动前空闲显存的比例，SGLang 这样算。
	MemoryFractionFree float64
	CAFile             string // 主机上的证书包，空表示没有配置
	Memory             int64  // 部署没有指定内存上限时的默认值，0 表示不限
	Epoch              uint64
}

// CacheMount 是一个可写的编译缓存目录。
type CacheMount struct{ Host, Container string }

// CacheKey 决定哪些成员能共用编译缓存：同一个项目、同一个镜像、同样的加速卡和驱动。
// 缓存里是引擎会直接加载的程序，所以不跨项目。旧控制面不下发项目，这时按部署分开。
func CacheKey(m *pb.DesiredMember, image, devices string) string {
	scope := "project\n" + m.Project
	if m.Project == "" {
		scope = "deployment\n" + m.Deployment
	}
	return wire.HashKey(scope + "\n" + image + "\n" + devices)[:16]
}

// Container 是容器的创建参数，以及哪些值不能显示。
type Container struct {
	Options client.ContainerCreateOptions
	Base    string
	secrets []secret
}

type secret struct{ value, label string }

// Name 是引擎容器的名字。
func Name(m *pb.DesiredMember) string {
	return fmt.Sprintf("yaihub-%s-r%d-m%d-%s", m.Deployment, m.ReplicaIndex, m.Rank, m.ReplicaId)
}

// Build 生成容器的创建参数。
func Build(in Input) (*Container, error) {
	m := in.Member
	layout, err := catalog.ResolveLayout(in.Spec.Resources)
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	c := &Container{Base: in.Base, secrets: []secret{{in.EngineKey, "$ENGINE_KEY"}}}
	maps.Copy(env, in.Settings.Env)
	maps.Copy(env, in.Spec.Env)
	for _, k := range catalog.SortedKeys(in.Spec.EnvSecrets) {
		name := in.Spec.EnvSecrets[k]
		s := in.Secrets[name]
		if s == nil {
			return nil, fmt.Errorf("环境变量 %s 引用的凭据 %s 不存在", k, name)
		}
		env[k] = s.Value
		c.secrets = append(c.secrets, secret{s.Value, "$" + k})
	}
	master := m.MasterAddress
	if master == "" {
		master = in.Address
	}
	v := catalog.Vars{
		ModelPath: ModelMount, ServedName: m.Deployment, BindAddr: in.Address, APIKey: in.EngineKey, MasterAddr: master,
		Port: in.Port, DistPort: in.DistPort, DeviceCount: len(m.Devices), NNodes: max(int(m.Size), 1), NodeRank: int(m.Rank),
		Layout: layout, Env: env, MemoryFraction: in.MemoryFraction, MemoryFractionFree: in.MemoryFractionFree,
	}
	args, err := catalog.BuildArgs(in.Engine, in.Spec, v)
	if err != nil {
		return nil, err
	}
	// 引擎版本的环境变量优先级最低，部署里的同名变量可以覆盖它。
	all := map[string]string{}
	if q := in.Engine.Requires; q != nil && q.Cuda != "" && in.Allocation != nil {
		// CUDA 版本由平台按 requires.cuda 检查。镜像自带的检查按镜像里的版本算，会误拦能运行的旧驱动。
		all["NVIDIA_DISABLE_REQUIRE"] = "1"
	}
	for k, val := range in.Engine.Env {
		if all[k], err = v.Expand(val); err != nil {
			return nil, err
		}
	}
	if in.Allocation != nil {
		maps.Copy(all, in.Allocation.DefaultEnv)
	}
	if in.Settings.Offline || in.Spec.Offline {
		for _, k := range []string{"HF_HUB_OFFLINE", "TRANSFORMERS_OFFLINE", "HF_DATASETS_OFFLINE"} {
			all[k] = "1"
		}
	}
	if in.CAFile != "" {
		for _, k := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE"} {
			all[k] = CAMount
		}
	}
	maps.Copy(all, env)
	if in.Allocation != nil {
		maps.Copy(all, in.Allocation.Env)
	}
	cfg := &container.Config{Image: in.Image, Labels: labels(in)}
	for _, k := range catalog.SortedKeys(all) {
		cfg.Env = append(cfg.Env, k+"="+all[k])
	}
	if cmd := in.Engine.Command; len(cmd) > 0 {
		// docker run 的 --entrypoint 只接受一个词，其余放在镜像名后面；两边写法一致才能逐项对照。
		cfg.Entrypoint, args = cmd[:1], append(slices.Clone(cmd[1:]), args...)
	}
	cfg.Cmd = args
	stop := stopSeconds
	cfg.StopTimeout = &stop

	h := &container.HostConfig{
		NetworkMode:   "host",
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled}, // 重启统一由节点代理决定
		LogConfig:     container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": logMaxSize, "max-file": logMaxFile}},
		SecurityOpt:   []string{"no-new-privileges"},
	}
	h.Ulimits = []*container.Ulimit{{Name: "memlock", Soft: -1, Hard: -1}}
	if h.ShmSize, err = size(in.Spec.Resources.ShmSize, in.Engine.ShmSize); err != nil {
		return nil, err
	}
	if h.Memory, err = size(in.Spec.Resources.Memory, ""); err != nil {
		return nil, err
	}
	if h.Memory == 0 {
		h.Memory = in.Memory
	}
	h.MemorySwap = h.Memory // 不使用交换分区
	h.NanoCPUs = int64(in.Spec.Resources.Cpus * 1e9)
	h.CpusetCpus, h.CpusetMems = in.Cpuset, in.CpusetMems
	bind := func(src, dst string) {
		h.Mounts = append(h.Mounts, mount.Mount{Type: mount.TypeBind, Source: src, Target: dst, ReadOnly: true})
	}
	if in.ModelPath != "" {
		bind(in.ModelPath, ModelMount)
	}
	for _, x := range in.Spec.Adapters {
		dir := in.Adapters[x.Name]
		if dir == "" {
			return nil, fmt.Errorf("LoRA 适配器 %s 还没有准备好", x.Name)
		}
		bind(dir, catalog.AdapterMount(x.Name))
	}
	for _, x := range in.CacheMounts {
		h.Mounts = append(h.Mounts, mount.Mount{Type: mount.TypeBind, Source: x.Host, Target: x.Container})
	}
	if in.CAFile != "" {
		bind(in.CAFile, CAMount)
	}
	if in.Allocation != nil {
		Inject(h, in.Allocation, in.UseCDI)
	}
	c.Options = client.ContainerCreateOptions{Config: cfg, HostConfig: h, Name: Name(m)}
	return c, nil
}

// Inject 按设备插件给出的方式把卡交给容器。useCDI 表示 Docker 能识别其中的 CDI 名字；
// 不能识别时退回 Docker 的设备驱动请求，相当于 --gpus。
func Inject(h *container.HostConfig, a *plugin.Allocation, useCDI bool) {
	switch {
	case len(a.CDI) > 0 && (useCDI || a.Request == nil):
		h.DeviceRequests = []container.DeviceRequest{{Driver: "cdi", DeviceIDs: a.CDI}}
	case a.Request != nil:
		h.DeviceRequests = []container.DeviceRequest{{Driver: a.Request.Driver, DeviceIDs: a.Request.DeviceIDs, Capabilities: [][]string{append([]string{"gpu"}, a.Request.Capabilities...)}}}
	}
	for _, d := range a.Devices {
		to := d.Container
		if to == "" {
			to = d.Host
		}
		h.Devices = append(h.Devices, container.DeviceMapping{PathOnHost: d.Host, PathInContainer: to, CgroupPermissions: "rwm"})
	}
	for _, x := range a.Mounts {
		h.Mounts = append(h.Mounts, mount.Mount{Type: mount.TypeBind, Source: x.Host, Target: x.Container, ReadOnly: true})
	}
}

func size(vals ...string) (int64, error) {
	for _, s := range vals {
		if s != "" {
			return catalog.ParseSize(s)
		}
	}
	return 0, nil
}

func labels(in Input) map[string]string {
	m := in.Member
	out := map[string]string{
		wire.LabelOwned: "true", wire.LabelKind: "member", wire.LabelDeployment: m.Deployment,
		wire.LabelRevision: strconv.Itoa(int(m.Revision)), wire.LabelReplica: m.ReplicaId, wire.LabelIndex: strconv.Itoa(int(m.ReplicaIndex)),
		wire.LabelRank: strconv.Itoa(int(m.Rank)), wire.LabelGeneration: strconv.Itoa(int(m.Generation)),
		wire.LabelEpoch: strconv.FormatUint(in.Epoch, 10), wire.LabelDevices: strings.Join(m.Devices, ","),
	}
	if b := in.Spec.Resources.MemoryBudget; b != "" {
		out[LabelMemoryBudget] = b
	}
	return out
}

// MemoryFraction 把显存预算减去额外显存，换算成占 device 的比例，向下取两位小数，最少 0.01。device 是整张卡的显存，或启动前空闲的显存。
func MemoryFraction(ev *api.EngineVersionSpec, r api.Resources, device int64) (float64, error) {
	b, err := catalog.ParseSize(r.MemoryBudget)
	if err != nil {
		return 0, fmt.Errorf("显存预算 %q 不合法：%w", r.MemoryBudget, err)
	}
	if device <= 0 {
		return 0, fmt.Errorf("不知道加速卡的显存大小，无法换算显存预算")
	}
	if b > device {
		return 0, fmt.Errorf("显存预算 %s 超过了加速卡的显存（%.0f GiB）", r.MemoryBudget, float64(device)/(1<<30))
	}
	use, err := catalog.EngineMemory(ev, r)
	if err != nil {
		return 0, err
	}
	return float64(max(use*100/device, 1)) / 100, nil
}

// Redact 把文字里的引擎密钥和凭据换成名字，用于日志、诊断和等价命令。
func (c *Container) Redact(s string) string {
	for _, x := range c.secrets {
		if len(x.value) >= 4 {
			s = strings.ReplaceAll(s, x.value, x.label)
		}
	}
	return s
}

// Command 把创建参数写成等价的 docker run 命令。它从实际提交给 Docker 的参数生成，不另外拼装。
func (c *Container) Command() string {
	o, h := c.Options.Config, c.Options.HostConfig
	flags := []string{"--name " + quote(c.Options.Name), "--network " + quote(string(h.NetworkMode)), "--restart " + string(h.RestartPolicy.Name)}
	add := func(name, v string) { flags = append(flags, name+" "+quote(c.Redact(v))) }
	for _, k := range catalog.SortedKeys(o.Labels) {
		add("--label", k+"="+o.Labels[k])
	}
	add("--log-driver", h.LogConfig.Type)
	for _, k := range catalog.SortedKeys(h.LogConfig.Config) {
		add("--log-opt", k+"="+h.LogConfig.Config[k])
	}
	for _, s := range h.SecurityOpt {
		add("--security-opt", s)
	}
	for _, u := range h.Ulimits {
		add("--ulimit", fmt.Sprintf("%s=%d:%d", u.Name, u.Soft, u.Hard))
	}
	if h.ShmSize > 0 {
		add("--shm-size", strconv.FormatInt(h.ShmSize, 10))
	}
	if h.NanoCPUs > 0 {
		add("--cpus", strconv.FormatFloat(float64(h.NanoCPUs)/1e9, 'f', -1, 64))
	}
	if h.CpusetCpus != "" {
		add("--cpuset-cpus", h.CpusetCpus)
	}
	if h.CpusetMems != "" {
		add("--cpuset-mems", h.CpusetMems)
	}
	if h.Memory > 0 {
		add("--memory", strconv.FormatInt(h.Memory, 10))
		add("--memory-swap", strconv.FormatInt(h.MemorySwap, 10))
	}
	if o.StopTimeout != nil {
		add("--stop-timeout", strconv.Itoa(*o.StopTimeout))
	}
	for _, r := range h.DeviceRequests {
		if r.Driver == "cdi" {
			for _, d := range r.DeviceIDs {
				add("--device", d)
			}
			continue
		}
		add("--gpus", fmt.Sprintf(`"device=%s",driver=%s,"capabilities=%s"`, strings.Join(r.DeviceIDs, ","), r.Driver, strings.Join(r.Capabilities[0], ",")))
	}
	for _, d := range h.Devices {
		add("--device", d.PathOnHost+":"+d.PathInContainer+":"+d.CgroupPermissions)
	}
	for _, m := range h.Mounts {
		s := fmt.Sprintf("type=%s,source=%s,target=%s", m.Type, m.Source, m.Target)
		if m.ReadOnly {
			s += ",readonly"
		}
		add("--mount", s)
	}
	for _, e := range o.Env {
		k, v, _ := strings.Cut(e, "=")
		for _, x := range c.secrets {
			if v == x.value { // 很短的值不做全文替换，但环境变量整体等于凭据时一定要隐藏
				v = x.label
			}
		}
		add("--env", k+"="+v)
	}
	if len(o.Entrypoint) > 0 {
		add("--entrypoint", o.Entrypoint[0])
	}
	var b strings.Builder
	if c.Base != "" {
		fmt.Fprintf(&b, "# %s 由 %s 加上额外依赖构建而成\n", o.Image, c.Base)
	}
	b.WriteString("docker run -d")
	for _, f := range flags {
		b.WriteString(" \\\n  " + f)
	}
	b.WriteString(" \\\n  " + quote(o.Image))
	for _, a := range o.Cmd {
		b.WriteString(" \\\n  " + quote(c.Redact(a)))
	}
	return b.String()
}

// quote 按 shell 规则加引号。隐藏后的 $NAME 保持原样，用户自己填上值就能运行。
func quote(s string) string {
	if s == "" {
		return "''"
	}
	safe := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:=,@%+$", r)
	}
	if strings.IndexFunc(s, func(r rune) bool { return !safe(r) }) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Preview 生成部署预览用的等价命令和派生镜像的构建文件。
// member 与下发给节点代理的相同；settings 是该节点对这个部署生效的配置。
// 端口、引擎密钥和加速卡的注入方式要到启动时才确定，这里用示例值：端口取区间的第一个，加速卡直接写 UUID，编译缓存的目录名也是示例。
// 共享一张卡时要给出这张卡的显存 deviceMemory，才能换算出显存参数。
func Preview(member *pb.DesiredMember, spec *api.DeploymentSpec, engine *api.EngineVersionSpec, settings *api.EnvSettings, address string, deviceMemory ...int64) (command, dockerfile string, err error) {
	image, err := RewriteImage(member.Image, settings.ImageRewrites)
	if err != nil {
		return "", "", err
	}
	in := Input{Member: member, Spec: spec, Engine: engine, Settings: settings, Image: image, Address: address, EngineKey: "preview-engine-key", UseCDI: true, Secrets: map[string]*pb.SecretValue{}}
	if in.Address == "" {
		in.Address = "0.0.0.0"
	}
	if in.Port, _, err = wire.ParsePorts(settings.ReplicaPorts, wire.DefaultReplicaPorts); err != nil {
		return "", "", err
	}
	if in.DistPort, _, err = wire.ParsePorts(settings.DistPorts, wire.DefaultDistPorts); err != nil {
		return "", "", err
	}
	if member.DistPort > 0 {
		in.DistPort = int(member.DistPort)
	}
	if spec.Resources.MemoryBudget != "" && len(deviceMemory) > 0 {
		if in.MemoryFraction, err = MemoryFraction(engine, spec.Resources, slices.Min(deviceMemory)); err != nil {
			return "", "", err
		}
		in.MemoryFractionFree = in.MemoryFraction // 空闲显存要到启动时才知道
	}
	if HasExtras(spec.Extras) {
		d, err := DeriveImage(image, "", spec.Extras, settings.PipIndex)
		if err != nil {
			return "", "", err
		}
		in.Image, in.Base, dockerfile = d.Ref, image, d.Dockerfile
	}
	for i, k := range catalog.SortedKeys(spec.EnvSecrets) {
		in.Secrets[spec.EnvSecrets[k]] = &pb.SecretValue{Value: fmt.Sprintf("preview-secret-%d", i)}
	}
	dir := func(r api.ModelRef) string {
		if r.Source == api.SourceLocal {
			return r.Id
		}
		return path.Join("/var/lib/yaihub/models", wire.ModelDir(r))
	}
	in.ModelPath, in.Adapters = dir(spec.Model), map[string]string{}
	for _, a := range spec.Adapters {
		in.Adapters[a.Name] = dir(a.Model)
	}
	if id := wire.ModelID(spec.Model); id != "" {
		for i, to := range engine.CacheDirs {
			in.CacheMounts = append(in.CacheMounts, CacheMount{path.Join("/var/lib/yaihub/engine-cache", id, CacheKey(member, in.Image, ""), strconv.Itoa(i)), to})
		}
	}
	if len(member.Devices) > 0 {
		in.Allocation = &plugin.Allocation{CDI: member.Devices}
	}
	c, err := Build(in)
	if err != nil {
		return "", dockerfile, err
	}
	return c.Command(), dockerfile, nil
}

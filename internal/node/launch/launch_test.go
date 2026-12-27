// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/plugin"
)

func input() Input {
	return Input{
		Member: &pb.DesiredMember{Deployment: "demo", Revision: 3, ReplicaId: "abc123", ReplicaIndex: 2, Size: 1, Generation: 1, Devices: []string{"GPU-a", "GPU-b"}},
		Spec: &api.DeploymentSpec{
			Model: api.ModelRef{Source: api.SourceHuggingFace, Id: "o/m", Revision: "r"}, Args: []string{"--note=it's $HOME; rm -rf /", "--n=1"},
			Env: map[string]string{"A": "x y"}, EnvSecrets: map[string]string{"TOKEN": "hf", "PIN": "pin"}, Resources: api.Resources{Devices: 2, Cpus: 7.5, Memory: "64Gi"},
		},
		Engine: &api.EngineVersionSpec{
			Engine: "e", Name: "v1", Image: "e:v1", Command: []string{"python3", "-m", "server"},
			Args: []string{"{{model_path}}", "--key={{api_key}}", "--port={{port}}", "--host={{bind_addr}}", "--token={{env.TOKEN}}"}, LayoutArgs: map[string]string{"tp": "--tp={{tp}}"},
			Env: map[string]string{"DIST": "{{dist_port}}", "A": "被部署覆盖"}, ShmSize: "16Gi",
		},
		Settings: &api.EnvSettings{Offline: true},
		Secrets:  map[string]*pb.SecretValue{"hf": {Value: "hf_topsecret"}, "pin": {Value: "123"}},
		Image:    "e@sha256:" + strings.Repeat("0", 64), ModelPath: "/var/lib/yaihub/models/x", Address: "10.0.0.5", Port: 20003, DistPort: 25016, EngineKey: "ek-0123456789",
		Allocation:  &plugin.Allocation{CDI: []string{"v.com/gpu=GPU-a", "v.com/gpu=GPU-b"}, Env: map[string]string{"V": "1"}, Devices: []plugin.DeviceFile{{Host: "/dev/x"}}, Mounts: []plugin.Mount{{Host: "/usr/lib/v.so", Container: "/usr/lib/v.so"}}},
		CacheMounts: []CacheMount{{"/var/lib/yaihub/engine-cache/x/y/0", "/root/.cache/e"}},
		UseCDI:      true, Cpuset: "0-15", CAFile: "/var/lib/yaihub/state/ca.crt", Epoch: 9,
	}
}

// parse 用真正的 shell 拆词，再把 docker run 的选项还原成创建参数。
func parse(t *testing.T, cmd string) (*container.Config, *container.HostConfig, string) {
	t.Helper()
	sh := exec.Command("sh", "-c", "docker() { for a in \"$@\"; do printf '%s\\0' \"$a\"; done; }\n"+cmd)
	sh.Env = []string{"ENGINE_KEY=ek-0123456789", "TOKEN=hf_topsecret", "PIN=123"} // 用户自己填上值
	out, err := sh.Output()
	if err != nil {
		t.Fatal(err)
	}
	w := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	c, h, name := &container.Config{Labels: map[string]string{}}, &container.HostConfig{LogConfig: container.LogConfig{Config: map[string]string{}}}, ""
	num := func(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }
	i := 2
	for ; i < len(w) && strings.HasPrefix(w[i], "--"); i += 2 {
		v := w[i+1]
		k, val, _ := strings.Cut(v, "=")
		switch w[i] {
		case "--name":
			name = v
		case "--network":
			h.NetworkMode = container.NetworkMode(v)
		case "--restart":
			h.RestartPolicy.Name = container.RestartPolicyMode(v)
		case "--label":
			c.Labels[k] = val
		case "--log-driver":
			h.LogConfig.Type = v
		case "--log-opt":
			h.LogConfig.Config[k] = val
		case "--security-opt":
			h.SecurityOpt = append(h.SecurityOpt, v)
		case "--ulimit":
			a, b, _ := strings.Cut(val, ":")
			h.Ulimits = append(h.Ulimits, &container.Ulimit{Name: k, Soft: num(a), Hard: num(b)})
		case "--shm-size":
			h.ShmSize = num(v)
		case "--cpus":
			f, _ := strconv.ParseFloat(v, 64)
			h.NanoCPUs = int64(f * 1e9)
		case "--cpuset-cpus":
			h.CpusetCpus = v
		case "--memory":
			h.Memory = num(v)
		case "--memory-swap":
			h.MemorySwap = num(v)
		case "--stop-timeout":
			n := int(num(v))
			c.StopTimeout = &n
		case "--device":
			if p := strings.Split(v, ":"); len(p) == 3 {
				h.Devices = append(h.Devices, container.DeviceMapping{PathOnHost: p[0], PathInContainer: p[1], CgroupPermissions: p[2]})
			} else if len(h.DeviceRequests) == 0 {
				h.DeviceRequests = []container.DeviceRequest{{Driver: "cdi", DeviceIDs: []string{v}}}
			} else {
				h.DeviceRequests[0].DeviceIDs = append(h.DeviceRequests[0].DeviceIDs, v)
			}
		case "--mount":
			m := mount.Mount{ReadOnly: strings.HasSuffix(v, ",readonly")}
			for _, p := range strings.Split(v, ",") {
				k, val, _ := strings.Cut(p, "=")
				switch k {
				case "type":
					m.Type = mount.Type(val)
				case "source":
					m.Source = val
				case "target":
					m.Target = val
				}
			}
			h.Mounts = append(h.Mounts, m)
		case "--env":
			c.Env = append(c.Env, v)
		case "--entrypoint":
			c.Entrypoint = []string{v}
		default:
			t.Fatalf("没有处理的选项 %s", w[i])
		}
	}
	c.Image, c.Cmd = w[i], w[i+1:]
	return c, h, name
}

func TestCommandMatchesContainer(t *testing.T) {
	c, err := Build(input())
	if err != nil {
		t.Fatal(err)
	}
	cmd := c.Command()
	for _, s := range []string{"ek-0123456789", "hf_topsecret", "PIN=123"} {
		if strings.Contains(cmd, s) {
			t.Errorf("等价命令里出现了凭据 %q", s)
		}
	}
	cfg, host, name := parse(t, cmd)
	// 含单引号的参数里 $ 不展开，其余引用展开后应与实际参数完全一致。
	if name != c.Options.Name || !reflect.DeepEqual(cfg, c.Options.Config) {
		t.Errorf("容器配置不一致：\n%+v\n%+v", cfg, c.Options.Config)
	}
	if !reflect.DeepEqual(host, c.Options.HostConfig) {
		t.Errorf("主机配置不一致：\n%+v\n%+v", host, c.Options.HostConfig)
	}
	h := c.Options.HostConfig
	if h.Privileged || h.RestartPolicy.Name != "no" || !h.Mounts[0].ReadOnly || h.Mounts[0].Target != "/model" {
		t.Errorf("%+v", h)
	}
	for _, e := range []string{"A=x y", "DIST=25016", "HF_HUB_OFFLINE=1", "TOKEN=hf_topsecret", "V=1"} {
		if !slices.Contains(c.Options.Config.Env, e) {
			t.Errorf("缺少环境变量 %s", e)
		}
	}
}

func TestDriverRequestFallback(t *testing.T) {
	in := input()
	in.UseCDI = false
	in.Allocation.Request = &plugin.DriverRequest{Driver: "nvidia", DeviceIDs: []string{"GPU-a", "GPU-b"}, Capabilities: []string{"compute", "utility"}}
	c, err := Build(in)
	if err != nil {
		t.Fatal(err)
	}
	if r := c.Options.HostConfig.DeviceRequests[0]; r.Driver != "nvidia" || !slices.Equal(r.Capabilities[0], []string{"gpu", "compute", "utility"}) {
		t.Errorf("%+v", r)
	}
	if !strings.Contains(c.Command(), `--gpus '"device=GPU-a,GPU-b",driver=nvidia,"capabilities=gpu,compute,utility"'`) {
		t.Error(c.Command())
	}
}

func TestPreview(t *testing.T) {
	in := input()
	in.Member.Image = "docker.io/e/x:v1"
	in.Spec.Extras = api.Extras{Pip: []string{"einops==0.8.1"}}
	in.Settings.ImageRewrites = []api.ImageRewrite{{From: "docker.io/e", To: "harbor.corp/e"}}
	in.Engine.CacheDirs = []string{"/root/.cache/e"}
	cmd, df, err := Preview(in.Member, in.Spec, in.Engine, in.Settings, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"yaihub/derived:", "harbor.corp/e/x:v1", "--key=$ENGINE_KEY", "TOKEN=$TOKEN", "/var/lib/yaihub/models/huggingface/o/m/r", "source=/var/lib/yaihub/engine-cache/", "/0,target=/root/.cache/e"} {
		if !strings.Contains(cmd, s) {
			t.Errorf("缺少 %q：\n%s", s, cmd)
		}
	}
	if !strings.Contains(df, "FROM harbor.corp/e/x:v1") || strings.Contains(cmd, "preview-") {
		t.Error(df, cmd)
	}
	// 2-H2：端口取自这台节点的区间，和真正启动时一致。
	in.Settings.ReplicaPorts, in.Settings.DistPorts = "23000-24999", "27000-28999"
	if cmd, _, err = Preview(in.Member, in.Spec, in.Engine, in.Settings, ""); err != nil || !strings.Contains(cmd, "23000") || strings.Contains(cmd, "20000") {
		t.Errorf("没有用节点的端口区间：%v\n%s", err, cmd)
	}
}

func TestRewriteImage(t *testing.T) {
	rules := []api.ImageRewrite{{From: "docker.io/*", To: "harbor.corp/hub"}, {From: "docker.io/vllm", To: "harbor.corp/vllm"}, {From: "nvcr.io", To: "harbor.corp:8443/nv"}}
	dg := "@sha256:" + strings.Repeat("a", 64)
	for in, want := range map[string]string{
		"vllm/vllm-openai:v1":      "harbor.corp/vllm/vllm-openai:v1",
		"vllm/vllm-openai" + dg:    "harbor.corp/vllm/vllm-openai" + dg,
		"vllm2/x:v1":               "harbor.corp/hub/vllm2/x:v1",
		"ubuntu":                   "harbor.corp/hub/library/ubuntu:latest",
		"nvcr.io/nvidia/x:1":       "harbor.corp:8443/nv/nvidia/x:1",
		"ghcr.io/a/b:1":            "ghcr.io/a/b:1",
		"nvcr.io.evil.com/a/b:1":   "nvcr.io.evil.com/a/b:1",
		"localhost:5000/vllm/x:v1": "localhost:5000/vllm/x:v1",
	} {
		if got, err := RewriteImage(in, rules); err != nil || got != want {
			t.Errorf("%s → %s（%v），应为 %s", in, got, err, want)
		}
	}
	if _, err := RewriteImage("BAD IMAGE", rules); err == nil {
		t.Error("不合法的地址应报错")
	}
}

func TestRegistryAuth(t *testing.T) {
	s := map[string]*pb.SecretValue{"a": {Type: "registry", Registry: "https://harbor.corp/v2/"}, "b": {Type: "registry", Registry: "harbor.corp"}, "hub": {Type: "registry", Registry: "https://index.docker.io/v1/"}, "t": {Type: "token", Registry: "ghcr.io"}}
	if RegistryAuth("harbor.corp/x/y:1", nil, s) != s["a"] || RegistryAuth("harbor.corp/x/y:1", []string{"b"}, s) != s["b"] || RegistryAuth("vllm/x", nil, s) != s["hub"] || RegistryAuth("ghcr.io/a/b", nil, s) != nil {
		t.Error("凭据匹配错误")
	}
}

func TestDeriveImage(t *testing.T) {
	x := api.Extras{Pip: []string{"transformers==4.57.1", "a[b,c]==1.0+cu1"}, Apt: []string{"ffmpeg", "sox=14.4.2+git20190427-4build4"}}
	a, err := DeriveImage("img@sha256:0", "app", x, "https://mirror/simple")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := DeriveImage("img@sha256:0", "app", x, "https://mirror/simple")
	c, _ := DeriveImage("img@sha256:1", "app", x, "https://mirror/simple")
	if a.Ref != b.Ref || a.Ref == c.Ref || !strings.HasSuffix(a.Dockerfile, "USER app\n") || !strings.Contains(a.Dockerfile, "--index-url https://mirror/simple") {
		t.Errorf("%+v", a)
	}
	for _, bad := range []api.Extras{
		{Pip: []string{"transformers"}}, {Pip: []string{"a>=1"}}, {Pip: []string{"a==1; rm -rf /"}}, {Pip: []string{"a==1 --index-url=http://x"}}, {Pip: []string{"-r==1"}},
		{Apt: []string{"x && y"}}, {Apt: []string{"-o"}}, {Pip: []string{"a==1"}, PipIndex: "http://x/$(id)"}, {Pip: []string{"a==1"}, PipIndex: "https://u:p@x/"},
	} {
		if _, err := DeriveImage("img", "", bad, ""); err == nil {
			t.Errorf("应拒绝 %+v", bad)
		}
	}
}

func TestMultiNodeAndBudget(t *testing.T) {
	in := input()
	in.Spec = &api.DeploymentSpec{Model: in.Spec.Model, Env: map[string]string{"NCCL_DEBUG": "INFO"}, Resources: api.Resources{Devices: 2, MemoryBudget: "20Gi"}}
	in.Engine = &api.EngineVersionSpec{Engine: "e", Name: "v1", Args: []string{"serve"}, Env: map[string]string{"NCCL_IB_DISABLE": "被节点配置覆盖"},
		MultiNode:        &api.EngineMultiNode{All: []string{"--nnodes={{nnodes}}", "--rank={{node_rank}}", "--master={{master_addr}}:{{dist_port}}"}, NonLeader: []string{"--headless"}},
		MemoryBudgetArgs: []string{"--fraction={{memory_fraction}}"}}
	in.Settings = &api.EnvSettings{Env: map[string]string{"GLOO_SOCKET_IFNAME": "管理员指定"}}
	in.Member.Size, in.Member.Rank, in.Member.MasterAddress = 2, 1, "10.0.0.9"
	in.CpusetMems, in.MemoryFraction = "1", 0.25
	in.Allocation.DefaultEnv = plugin.NCCLEnv(&plugin.Comm{Interface: "eth1"})
	in.Allocation.DefaultEnv["NCCL_DEBUG"] = "WARN"
	c, err := Build(in)
	if err != nil {
		t.Fatal(err)
	}
	cmd := c.Command()
	for _, s := range []string{"--nnodes=2", "--rank=1", "--master=10.0.0.9:25016", "--headless", "--fraction=0.25", "--cpuset-mems 1", "NCCL_SOCKET_IFNAME==eth1", "NCCL_IB_DISABLE=1", "GLOO_SOCKET_IFNAME=管理员指定", "NCCL_DEBUG=INFO", LabelMemoryBudget + "=20Gi"} {
		if !strings.Contains(strings.ReplaceAll(cmd, "'", ""), s) {
			t.Errorf("缺少 %q：\n%s", s, cmd)
		}
	}

	in.Spec.Resources.Devices = 1
	in.Member.Size, in.Member.Rank, in.Member.DistPort = 1, 0, 25160
	in.Engine.Args = []string{"--dist={{dist_port}}"}
	cmd, _, err = Preview(&pb.DesiredMember{Deployment: "d", Size: 1, Image: "e:v1", DistPort: 25160, Devices: []string{"GPU-a"}}, in.Spec, in.Engine, in.Settings, "", 80<<30)
	if err != nil || !strings.Contains(cmd, "--fraction=0.25") || !strings.Contains(cmd, "--dist=25160") {
		t.Errorf("%v\n%s", err, cmd)
	}
}

func TestMemoryFraction(t *testing.T) {
	for _, c := range []struct {
		budget string
		device int64
		want   float64
	}{{"8Gi", 80 << 30, 0.1}, {"10Gi", 81559 << 20, 0.12}, {"256Mi", 80 << 30, 0.01}, {"24Gi", 24 << 30, 1}, {"29Gi", 100 << 30, 0.29}} {
		if got, err := MemoryFraction(&api.EngineVersionSpec{}, api.Resources{MemoryBudget: c.budget}, c.device); err != nil || got != c.want {
			t.Errorf("%s / %d = %v（%v），应为 %v", c.budget, c.device, got, err, c.want)
		}
	}
	for _, d := range []int64{0, 4 << 30} {
		if _, err := MemoryFraction(&api.EngineVersionSpec{}, api.Resources{MemoryBudget: "8Gi"}, d); err == nil {
			t.Errorf("显存 %d 应当报错", d)
		}
	}
}

// 额外显存先从预算里减掉；部署写了就用部署的，包括 0。
func TestMemoryOverhead(t *testing.T) {
	ev := func(over string) *api.EngineVersionSpec {
		return &api.EngineVersionSpec{MemoryBudgetArgs: []string{"--m={{memory_fraction}}"}, MemoryOverhead: over}
	}
	for _, c := range []struct {
		ev           *api.EngineVersionSpec
		budget, over string
		want         float64 // 0 表示应当报错
	}{
		{ev("2Gi"), "6Gi", "", 0.4}, {ev("2Gi"), "6Gi", "1Gi", 0.5}, {ev("2Gi"), "6Gi", "0", 0.6}, {ev(""), "6Gi", "", 0.6}, {ev(""), "6Gi", "3Gi", 0.3},
		{ev("2Gi"), "2Gi", "", 0}, {ev("2Gi"), "2200Mi", "", 0}, {ev("2Gi"), "6Gi", "abc", 0}, {ev(""), "128Mi", "", 0},
		{&api.EngineVersionSpec{MemoryOverhead: "2Gi"}, "2Gi", "", 0.2}, // 引擎没有显存参数，不换算
	} {
		got, err := MemoryFraction(c.ev, api.Resources{MemoryBudget: c.budget, MemoryOverhead: c.over}, 10<<30)
		if got != c.want || (err == nil) != (c.want > 0) {
			t.Errorf("预算 %s、额外显存 %q、引擎默认 %q：%v（%v），应为 %v", c.budget, c.over, c.ev.MemoryOverhead, got, err, c.want)
		}
	}
}

// 平台检查过 CUDA 版本，就关掉镜像自带的检查；没有检查过就不关。
func TestDisableRequire(t *testing.T) {
	const name = "NVIDIA_DISABLE_REQUIRE="
	for _, c := range []struct {
		cuda, own, want string
		cards           bool
	}{{"13.0", "", "1", true}, {"", "", "", true}, {"13.0", "", "", false}, {"13.0", "0", "0", true}} {
		in := input()
		in.Engine.Requires = &api.EngineRequires{Cuda: c.cuda}
		if !c.cards {
			in.Allocation = nil
		}
		if c.own != "" {
			in.Spec.Env = map[string]string{"NVIDIA_DISABLE_REQUIRE": c.own}
		}
		b, err := Build(in)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, e := range b.Options.Config.Env {
			if v, ok := strings.CutPrefix(e, name); ok {
				got = v
			}
		}
		if got != c.want {
			t.Errorf("%+v：得到 %q", c, got)
		}
	}
}

func TestPlanCommTest(t *testing.T) {
	got, err := PlanCommTest([]CommTestNode{{"10.0.0.1", []string{"a", "b"}}, {"10.0.0.2", []string{"c"}}}, 29984)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].Rank != 1 || !slices.Equal(got[0].Devices, []string{"a"}) || got[0].Key != got[1].Key || !strings.HasPrefix(got[0].Public, "ssh-ed25519 ") || !strings.Contains(got[0].Key, "OPENSSH PRIVATE KEY") {
		t.Errorf("%+v", got)
	}
	for _, bad := range [][]CommTestNode{{{"10.0.0.1", []string{"a"}}}, {{"10.0.0.1", []string{"a"}}, {"10.0.0.1", []string{"b"}}}, {{"10.0.0.1", nil}, {"10.0.0.2", []string{"b"}}}} {
		if _, err := PlanCommTest(bad, 29984); err == nil {
			t.Errorf("应拒绝 %+v", bad)
		}
	}
}

func TestAdapters(t *testing.T) {
	in := input()
	in.Engine.Adapters = &api.EngineAdapters{Args: []string{"--lora"}, Each: []string{"{{adapter_name}}={{adapter_path}}"}, Model: "{{adapter_name}}"}
	cached := api.ModelRef{Source: api.SourceHuggingFace, Id: "o/lora", Revision: "r1"}
	in.Spec.Adapters = []api.Adapter{{Name: "zh", Model: cached}, {Name: "own", Model: api.ModelRef{Source: api.SourceLocal, Id: "/data/own"}}}
	in.Adapters = map[string]string{"zh": "/cache/zh"}
	if _, err := Build(in); err == nil || !strings.Contains(err.Error(), "own") {
		t.Errorf("缺一个适配器时不能启动：%v", err)
	}
	in.Adapters["own"] = "/data/own"
	c, err := Build(in)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range c.Options.HostConfig.Mounts {
		if m.ReadOnly {
			got[m.Target] = m.Source
		}
	}
	if got["/adapters/zh"] != "/cache/zh" || got["/adapters/own"] != "/data/own" || !slices.Contains(c.Options.Config.Cmd, "zh=/adapters/zh") {
		t.Errorf("%v %v", got, c.Options.Config.Cmd)
	}
	in.Member.Image = "e:v1"
	cmd, _, err := Preview(in.Member, in.Spec, in.Engine, in.Settings, "")
	if err != nil || !strings.Contains(cmd, "source=/data/own,target=/adapters/own,readonly") || !strings.Contains(cmd, "/lora/r1,target=/adapters/zh,readonly") {
		t.Errorf("%v\n%s", err, cmd)
	}
}

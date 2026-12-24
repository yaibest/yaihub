// SPDX-License-Identifier: Apache-2.0

//go:build integration

package node

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/plugin"
	"github.com/yaibest/yaihub/internal/wire"
)

const testImage = "alpine:3.24"

func (n *dindNode) ip() string {
	return dockerRun(n.t, "inspect", "-f", "{{.NetworkSettings.Networks.bridge.IPAddress}}", n.name)
}

// fakeSys 放一份假的 /sys：两个 NUMA 节点，eth0 带一块 RDMA 网卡。设备文件用 /dev/null 代替。
func (n *dindNode) fakeSys() {
	n.t.Helper()
	n.sh(`S=/var/lib/yaihub/sys
for i in 0 1; do mkdir -p $S/devices/system/node/node$i; echo "Node $i MemTotal: 1024 kB" > $S/devices/system/node/node$i/meminfo; done
echo 0-1 > $S/devices/system/node/node0/cpulist; echo 2-3 > $S/devices/system/node/node1/cpulist
mkdir -p $S/class/net/eth0/device/infiniband/mlx5_0 $S/class/infiniband/mlx5_0/ports/1 $S/class/infiniband_verbs/uverbs0 $S/class/misc/rdma_cm
echo Ethernet > $S/class/infiniband/mlx5_0/ports/1/link_layer; echo mlx5_0 > $S/class/infiniband_verbs/uverbs0/ibdev
mkdir -p /dev/infiniband; mknod /dev/infiniband/uverbs0 c 1 3; mknod /dev/infiniband/rdma_cm c 1 3`)
	n.env = append(n.env, "HOST_SYS=/var/lib/yaihub/sys")
}

// noRDMA 放一份没有 RDMA 网卡的假 /sys：有些云主机（例如 GitHub 的运行机）真的带着一块。
func (n *dindNode) noRDMA() {
	n.t.Helper()
	n.fakeSys()
	n.sh("cd /var/lib/yaihub/sys/class && rm -r infiniband infiniband_verbs misc net/eth0/device/infiniband && rm -r /dev/infiniband")
}

// group 是分布在几个节点上的一个副本。
type group struct {
	nodes []*dindNode
	ms    []*pb.DesiredMember
}

func newGroup(t *testing.T, count int, prepare func(*dindNode)) *group {
	t.Helper()
	g := &group{nodes: make([]*dindNode, count)}
	buildAgentImage(t)
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() {
			n := startNode(t)
			prepare(n)
			n.model()
			n.start()
			g.nodes[i] = n
		})
	}
	wg.Wait()
	if t.Failed() || slices.Contains(g.nodes, nil) {
		t.FailNow()
	}
	var ips []string
	for _, n := range g.nodes {
		ips = append(ips, n.ip())
	}
	for i, n := range g.nodes {
		m := n.desired("big", 0, nil)
		m.Rank, m.Size, m.Start, m.MasterAddress, m.DistPort = int32(i), int32(count), false, ips[0], 25600
		m.Peers = slices.Delete(slices.Clone(ips), i, i+1)
		g.ms = append(g.ms, m)
	}
	return g
}

// apply 把当前的要求发给每个节点。
func (g *group) apply(edit func(*pb.DesiredMember), at ...int) {
	for i, n := range g.nodes {
		if len(at) == 0 || slices.Contains(at, i) {
			edit(g.ms[i])
			n.cp.apply(members(g.ms[i]))
		}
	}
}

// next 开始新的一代，和控制面一样先收回启动命令。
func (g *group) next(port int32) {
	g.apply(func(m *pb.DesiredMember) { m.Generation++; m.Start = false; m.DistPort = port })
}

func (g *group) wait(i int, state string, d time.Duration) *pb.MemberStatus {
	g.nodes[i].t.Helper()
	var s *pb.MemberStatus
	eventually(g.nodes[i].t, d, fmt.Sprintf("成员 %d 进入 %s", i, state), func() bool {
		s = g.nodes[i].cp.member("big")
		return s != nil && s.State == state && s.Generation == g.ms[i].Generation
	})
	return s
}

// launch 按控制面的顺序启动：全部准备好 → 0 号 → 其余。
func (g *group) launch() {
	for i := range g.nodes {
		if s := g.wait(i, wire.MemberPrepared, 60*time.Second); s.ContainerId != "" {
			g.nodes[i].t.Fatalf("准备阶段不应有容器：%v", s)
		}
	}
	start := func(m *pb.DesiredMember) { m.Start = true }
	g.apply(start, 0)
	eventually(g.nodes[0].t, 30*time.Second, "0 号创建容器", func() bool {
		s := g.nodes[0].cp.member("big")
		return s.ContainerId != "" && s.State != wire.MemberPrepared
	})
	for i := 1; i < len(g.nodes); i++ {
		g.apply(start, i)
	}
	for i := range g.nodes {
		g.wait(i, wire.MemberRunning, 40*time.Second)
	}
}

// 跨节点副本：两步启动、参数和通信配置、端口防护、整组重启、端口被占、重试无用的失败。
func TestIntegrationMultiNode(t *testing.T) {
	t.Parallel()
	g := newGroup(t, 2, (*dindNode).fakeSys)
	a, b := g.nodes[0], g.nodes[1]
	gw := "yaihub-n-" + randHex(4) + "-gw"
	dockerRun(t, "run", "-d", "--name", gw, "--entrypoint", "sleep", dindImage, "600")
	t.Cleanup(func() { _, _ = dockerTry(nil, "rm", "-f", gw) })
	gwIP := dockerRun(t, "inspect", "-f", "{{.NetworkSettings.Networks.bridge.IPAddress}}", gw)
	a.cp.apply(func(m *pb.Manifest) { m.AllowedSources = []string{gwIP} })
	g.apply(func(*pb.DesiredMember) {})
	g.wait(0, wire.MemberPrepared, 40*time.Second)
	g.wait(1, wire.MemberPrepared, 40*time.Second)
	time.Sleep(time.Second)
	if len(a.containers("big"))+len(b.containers("big")) != 0 {
		t.Fatal("下令之前不应启动")
	}
	g.launch()

	head, rest := a.cp.member("big"), b.cp.member("big")
	for _, s := range []string{"--nnodes=2", "--node-rank=0", "--master-addr=" + a.ip(), "--master-port=25600", "NCCL_SOCKET_IFNAME==eth0", "GLOO_SOCKET_IFNAME=eth0", "NCCL_IB_DISABLE=0", "/dev/infiniband/uverbs0:", "/dev/infiniband/rdma_cm:", "--cpuset-cpus 0-1", "--cpuset-mems 0"} {
		if !strings.Contains(head.Command, s) {
			t.Errorf("0 号缺少 %q：\n%s", s, head.Command)
		}
	}
	if !strings.Contains(rest.Command, "--node-rank=1") || !strings.Contains(rest.Command, "--headless") || strings.Contains(head.Command, "--headless") {
		t.Errorf("1 号的参数不对：\n%s", rest.Command)
	}
	if got := b.inspect(b.only("big"), "{{.HostConfig.CpusetMems}} {{.HostConfig.CpusetCpus}} {{len .HostConfig.Devices}}"); got != "0 0-1 2" {
		t.Errorf("实际的容器参数：%s", got)
	}
	var inv api.Inventory
	if err := json.Unmarshal(a.cp.inv.InventoryJson, &inv); err != nil || len(inv.Nics) != 1 || inv.Nics[0].RdmaDevice != "mlx5_0" || inv.Nics[0].Type != api.Roce {
		t.Errorf("网卡盘点：%+v %v", inv.Nics, err)
	}

	// 分布式端口只对其他成员开放，网关只能访问推理端口。
	a.sh("(while true; do nc -l -p 25601 </dev/null; done) >/dev/null 2>&1 &")
	reach := func(from string, port int32) bool {
		_, err := dockerTry(nil, "exec", from, "nc", "-z", "-w", "2", a.ip(), strconv.Itoa(int(port)))
		return err == nil
	}
	eventually(t, 10*time.Second, "成员之间互通", func() bool { return reach(b.name, 25601) })
	if reach(gw, 25601) {
		t.Error("网关不应能访问分布式端口")
	}
	if !reach(gw, head.Port) {
		t.Error("网关应能访问推理端口")
	}
	if reach(b.name, head.Port) {
		t.Error("其他成员不应能访问推理端口")
	}

	// 一个成员崩溃：立即报失败，不自己重启；另一个不受影响。
	alive := a.only("big")
	b.sh("docker kill " + b.only("big"))
	if s := g.wait(1, wire.MemberFailed, 15*time.Second); s.NoRetry || len(s.DiagnosisJson) == 0 {
		t.Errorf("%v", s)
	}
	time.Sleep(5 * time.Second)
	if len(b.containers("big")) != 0 || a.only("big") != alive || a.cp.member("big").State != wire.MemberRunning {
		t.Fatal("成员失败后应当等控制面，不能自己重启")
	}

	// 整组重来，但端口段被别的程序占着：报告可以重试的失败。
	g.next(25600)
	s := g.wait(0, wire.MemberFailed, 40*time.Second)
	if !strings.Contains(string(s.DiagnosisJson), "dist_port_in_use") || s.NoRetry || s.ContainerId != "" {
		t.Errorf("%v", s)
	}
	g.next(25616)
	g.launch()
	if a.only("big") == alive || !strings.Contains(a.cp.member("big").Command, "--master-port=25616") {
		t.Error("整组重启后应当是新容器、新端口")
	}

	// 重试也没用的失败要标出来。
	bad := b.desired("big", 0, map[string]string{"FAKE_FAIL": "bad_argument"})
	g.ms[1].SpecJson = bad.SpecJson
	g.next(25632)
	g.wait(0, wire.MemberPrepared, 40*time.Second)
	g.wait(1, wire.MemberPrepared, 40*time.Second)
	g.apply(func(m *pb.DesiredMember) { m.Start = true })
	if s := g.wait(1, wire.MemberFailed, 30*time.Second); !s.NoRetry {
		t.Errorf("参数错误应当标为重试无用：%v", s)
	}
	b.killAgent()
	b.cp.mu.Lock()
	b.cp.status = nil
	b.cp.mu.Unlock()
	if s := g.wait(1, wire.MemberFailed, 30*time.Second); !s.NoRetry {
		t.Errorf("节点代理重启后丢了结论：%v", s)
	}
}

// 跨节点副本遇到节点代理重启和控制面断开：运行中的不动，退出的只报告、不单独重启。
func TestIntegrationGroupOffline(t *testing.T) {
	t.Parallel()
	g := newGroup(t, 2, (*dindNode).noRDMA)
	a, b := g.nodes[0], g.nodes[1]
	g.apply(func(*pb.DesiredMember) {})
	g.launch()
	if c := a.cp.member("big").Command; !strings.Contains(c, "NCCL_IB_DISABLE=1") {
		t.Errorf("没有 RDMA 网卡时应当关闭 IB：%s", c)
	}
	first, second := a.only("big"), b.only("big")
	a.killAgent()
	a.cp.mu.Lock()
	a.cp.status = nil
	a.cp.mu.Unlock()
	if s := g.wait(0, wire.MemberRunning, 30*time.Second); s.ContainerId != first {
		t.Fatalf("没有接管：%v", s)
	}
	onA, onB := a.cp.offline(), b.cp.offline()
	b.sh("docker kill " + second)
	time.Sleep(4 * time.Second)
	b.sh("kill -9 $(docker inspect -f '{{.State.Pid}}' agent)")
	time.Sleep(startGrace + 6*time.Second) // 超过这段时间，单节点副本会按本地清单恢复
	if a.only("big") != first || len(b.containers("big")) != 0 {
		t.Fatal("控制面断开时，运行中的成员不能停，退出的成员不能单独重启")
	}
	b.cp.mu.Lock()
	b.cp.status = nil
	b.cp.mu.Unlock()
	onA()
	onB()
	if s := g.wait(1, wire.MemberFailed, 60*time.Second); len(s.DiagnosisJson) == 0 || s.NoRetry {
		t.Errorf("%v", s)
	}
	if s := g.wait(0, wire.MemberRunning, 40*time.Second); s.ContainerId != first {
		t.Errorf("%v", s)
	}

	// 主机重启：两个容器都没了，同样报告失败。
	g.next(25616)
	g.launch()
	a.sh("docker stop -t 1 agent; docker kill " + a.only("big") + "; docker start agent")
	if s := g.wait(0, wire.MemberFailed, 60*time.Second); !strings.Contains(string(s.DiagnosisJson), "member_lost") {
		t.Errorf("%v", s)
	}
}

func budgeted(m *pb.DesiredMember, budget, delay string) *pb.DesiredMember {
	var s api.DeploymentSpec
	_ = json.Unmarshal(m.SpecJson, &s)
	s.Resources.MemoryBudget = budget
	s.Env = map[string]string{"FAKE_START_DELAY": delay}
	m.SpecJson = toJSON(s)
	var e api.EngineVersionSpec
	_ = json.Unmarshal(m.EngineJson, &e)
	e.Env = maps.Clone(e.Env)
	if e.Env == nil {
		e.Env = map[string]string{}
	}
	e.Env["MEMORY_FREE"] = "{{memory_fraction_free}}"
	if budget == "" {
		delete(e.Env, "MEMORY_FREE")
	}
	m.EngineJson = toJSON(e)
	return m
}

// 共享一张卡：依次启动（节点代理中途重启也一样）、换算显存参数、超出预算时告警。
func TestIntegrationShared(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.start()
	ids := []string{"s1", "s2", "s3"}
	var ms []*pb.DesiredMember
	for _, id := range ids {
		ms = append(ms, budgeted(n.desired(id, 0, nil), "8Gi", "6s"))
	}
	n.cp.apply(members(append(ms, budgeted(n.desired("huge", 1, nil), "81Gi", "0s"))...))
	eventually(t, 40*time.Second, "第一个开始启动", func() bool { return len(n.containers("s1"))+len(n.containers("s2"))+len(n.containers("s3")) == 1 })
	n.killAgent() // 接管时，正在启动的那个仍然占着卡
	type span struct{ from, to time.Time }
	var spans []span
	for _, id := range ids {
		s := n.waitState(id, wire.MemberRunning, 60*time.Second)
		from, err := time.Parse(time.RFC3339Nano, n.inspect(n.only(id), "{{.State.StartedAt}}"))
		if err != nil {
			t.Fatal(err)
		}
		spans = append(spans, span{from, time.UnixMilli(s.ReadyUnixMs)})
		if !strings.Contains(s.Command, "--gpu-memory-utilization=0.10") || !strings.Contains(s.Command, "MEMORY_FREE=0.11") || // 假设备占着一成显存
			s.Attempt != 1 {
			t.Errorf("%v", s)
		}
	}
	slices.SortFunc(spans, func(x, y span) int { return x.from.Compare(y.from) })
	for i := 1; i < len(spans); i++ {
		if spans[i].from.Before(spans[i-1].to) {
			t.Errorf("同一张卡上的副本应当依次启动：%v", spans)
		}
	}
	if s := n.waitState("huge", wire.MemberFailed, 10*time.Second); !strings.Contains(string(s.DiagnosisJson), "memory_budget") {
		t.Errorf("%s", s.DiagnosisJson)
	}

	pid, _ := strconv.Atoi(n.inspect(n.only("s1"), "{{.State.Pid}}"))
	n.config(map[string]any{"count": 4, "processes": []plugin.ProcessMemory{{UUID: "0", PID: pid, MemoryUsed: 9 << 30}, {UUID: "0", Container: n.only("s2"), MemoryUsed: 7 << 30}}})
	eventually(t, 20*time.Second, "超出预算的事件", func() bool { return n.cp.hasEvent("MemoryOverBudget") })
	time.Sleep(6 * time.Second)
	n.cp.mu.Lock()
	defer n.cp.mu.Unlock()
	count := 0
	for _, e := range n.cp.events {
		if e.Reason == "MemoryOverBudget" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("10 分钟内只应提醒一次，实际 %d 次", count)
	}
	got := map[string]float64{}
	for _, m := range n.cp.samples[len(n.cp.samples)-1].Members {
		got[m.ReplicaId] = m.Values[deviceMemory]
	}
	if got["s1"] != 9<<30 || got["s2"] != 7<<30 || got["s3"] != 0 {
		t.Errorf("容器显存：%v", got)
	}
}

// MIG：切片可以给单卡副本用，已切分的整卡不行。
func TestIntegrationMIG(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.config(map[string]any{"count": 2, "devices": map[string]any{"0": map[string]any{"mig": []string{"1g.10gb", "3g.40gb"}}}})
	n.model()
	n.start()
	var ds []api.Device
	if err := json.Unmarshal(n.cp.inv.DevicesJson, &ds); err != nil || len(ds) != 4 || !ds[0].MigEnabled || ds[1].MigParent != ds[0].Uuid || ds[1].MemoryBytes != 10<<30 || !strings.HasSuffix(ds[2].Model, " MIG 3g.40gb") {
		t.Fatalf("设备盘点：%+v %v", ds, err)
	}
	two := n.desired("two", 1, nil)
	two.Devices = []string{ds[1].Uuid, ds[2].Uuid}
	n.cp.apply(members(n.desired("slice", 1, nil), n.desired("whole", 0, nil), two))
	s := n.waitState("slice", wire.MemberRunning, 40*time.Second)
	if !strings.Contains(s.Command, "FAKE_VISIBLE_DEVICES="+ds[1].Uuid) {
		t.Errorf("%s", s.Command)
	}
	for id, want := range map[string]string{"whole": "已开启 MIG", "two": "只能给单卡副本"} {
		eventually(t, 20*time.Second, id+" 被拒绝", func() bool { m := n.cp.member(id); return m != nil && strings.Contains(string(m.DiagnosisJson), want) })
	}
}

// 多机通信测试：两个节点各起一个容器，只在测试期间互相放行端口，结束后不留私钥。
func TestIntegrationCommTest(t *testing.T) {
	t.Parallel()
	if _, err := dockerTry(nil, "image", "inspect", testImage); err != nil {
		t.Skip("本机没有镜像 " + testImage)
	}
	// 这两段脚本代替 mpirun 和 sshd，只验证流程：文件、地址、端口、环境变量都要对。
	const check = `set -e; test "$(stat -c %a /yaihub/comm/key)" = 600; grep -q OPENSSH /yaihub/comm/key; grep -q "$YAIHUB_COMM_PORT" /yaihub/comm/known_hosts; test "$NCCL_SOCKET_IFNAME" = "=eth0"; `
	comm := plugin.CommTest{Image: testImage, Pattern: `Avg bus bandwidth\s*:\s*([0-9.]+)`, Unit: "GB/s",
		Worker: []string{"sh", "-c", check + `echo "worker-$YAIHUB_COMM_RANK" | nc -l -s "$YAIHUB_COMM_ADDRESS" -p "$YAIHUB_COMM_PORT"`},
		Launch: []string{"sh", "-c", check + `for h in $(sed 1d /yaihub/comm/hosts); do n=0; until nc -w 2 "$h" "$YAIHUB_COMM_PORT" </dev/null | grep worker-1; do n=$((n+1)); [ $n -lt 20 ]; sleep 1; done; done; echo "# Avg bus bandwidth    : 41.5"`}}
	g := newGroup(t, 2, func(n *dindNode) {
		n.load(testImage)
		n.config(map[string]any{"count": 2, "commTest": comm})
	})
	a, b := g.nodes[0], g.nodes[1]
	args, err := launch.PlanCommTest([]launch.CommTestNode{{Address: a.ip(), Devices: []string{a.gpu(0), a.gpu(1)}}, {Address: b.ip(), Devices: []string{b.gpu(0), b.gpu(1)}}}, 29984)
	if err != nil {
		t.Fatal(err)
	}
	var rs [2]*pb.CommandResult
	var wg sync.WaitGroup
	for i, n := range g.nodes {
		wg.Go(func() { rs[i] = n.cp.command(launch.CmdCommTest, args[i], 60*time.Second) })
	}
	wg.Wait()
	var out []api.CheckResult
	if !rs[0].Ok || !rs[1].Ok || json.Unmarshal(rs[0].DataJson, &out) != nil || len(out) != 1 || !out[0].Ok || out[0].Value != 41.5 || out[0].Unit != "GB/s" || out[0].Target != b.ip() || string(rs[1].DataJson) != "[]" {
		t.Fatalf("%v\n%v", rs[0], rs[1])
	}
	t.Logf("%s", rs[0].DataJson)
	for _, n := range g.nodes {
		if x := n.sh("ls /var/lib/yaihub/state | grep comm- || true; docker ps -aq --filter label=" + wire.LabelKind + "=check"); x != "" {
			t.Errorf("没有清理：%s", x)
		}
	}
	a.sh("nc -l -p 29984 >/dev/null 2>&1 & sleep 0.5")
	if _, err := dockerTry(nil, "exec", b.name, "nc", "-z", "-w", "2", a.ip(), "29984"); err == nil {
		t.Error("测试结束后应当收回放行")
	}
	// 端口被占、节点上还有副本时，直接说明原因。
	busy := args[0]
	busy.Rank, busy.Hosts = 1, []string{b.ip(), a.ip()}
	if r := a.cp.command(launch.CmdCommTest, busy, 20*time.Second); r.Ok || !strings.Contains(r.Message, "已被占用") {
		t.Errorf("%v", r)
	}
	b.cp.apply(members(b.desired("r1", 0, nil)))
	b.waitState("r1", wire.MemberRunning, 40*time.Second)
	if r := b.cp.command(launch.CmdCommTest, args[1], 20*time.Second); r.Ok || !strings.Contains(r.Message, "先排空") {
		t.Errorf("%v", r)
	}
}

// LoRA 适配器：没有缓存时不启动，有了之后只读挂载；使用中不能删，节点代理重启后也一样。
func TestIntegrationAdapters(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.sh("mkdir -p /data/zh /data/own; echo '{}' > /data/zh/adapter_config.json; echo '{}' > /data/own/adapter_config.json")
	n.start()
	ref := api.ModelRef{Source: api.SourceImported, Id: "team/zh", Revision: "v1"}
	id := wire.ModelID(ref)
	d := n.desired("r1", 0, nil)
	var spec api.DeploymentSpec
	if err := json.Unmarshal(d.SpecJson, &spec); err != nil {
		t.Fatal(err)
	}
	spec.Adapters = []api.Adapter{{Name: "zh", Model: ref}, {Name: "own", Model: api.ModelRef{Source: api.SourceLocal, Id: "/data/own"}}}
	d.SpecJson = toJSON(spec)
	n.cp.apply(func(m *pb.Manifest) {
		m.Members = []*pb.DesiredMember{d}
		m.Models = []*pb.ModelTask{{ModelId: id, ModelJson: toJSON(ref), Go: true}}
	})
	eventually(t, 30*time.Second, "说明缺少哪个适配器", func() bool {
		m := n.cp.member("r1")
		return m != nil && strings.Contains(string(m.DiagnosisJson), "team/zh")
	})
	if len(n.containers("r1")) != 0 {
		t.Fatal("适配器没有缓存时不应启动")
	}
	if r := n.cp.command(wire.CmdModelImport, wire.ImportArgs{ModelID: id, Path: "/data/zh", Ref: ref}, 30*time.Second); !r.Ok {
		t.Fatal(r.Message)
	}
	s := n.waitState("r1", wire.MemberRunning, 60*time.Second)
	got := n.inspect(n.only("r1"), `{{range .Mounts}}{{.Destination}}={{.Source}}:{{.RW}} {{end}}`)
	if !strings.Contains(got, "/adapters/own=/data/own:false") || !strings.Contains(got, "/adapters/zh=/var/lib/yaihub/models/") || strings.Contains(got, ":true") {
		t.Errorf("挂载：%s", got)
	}
	models := n.sh(fmt.Sprintf("wget -q -O - --header 'Authorization: Bearer %s' http://%s:%d/v1/models", s.EngineKey, s.Address, s.Port))
	if !strings.Contains(models, `"zh"`) || !strings.Contains(models, `"own"`) {
		t.Errorf("引擎没有加载适配器：%s", models)
	}
	remove := func() *pb.CommandResult {
		return n.cp.command(wire.CmdCacheDelete, wire.CacheArgs{ModelID: id}, 30*time.Second)
	}
	if remove().Ok {
		t.Error("使用中的适配器不应能删除")
	}
	n.killAgent()
	n.waitState("r1", wire.MemberRunning, 30*time.Second)
	if remove().Ok {
		t.Error("节点代理重启后忘了适配器还在使用")
	}
	v := n.cp.apply(func(m *pb.Manifest) { m.Members, m.Models = nil, nil })
	eventually(t, 40*time.Second, "停止", func() bool { return n.cp.appliedVersion() == v })
	if r := remove(); !r.Ok {
		t.Errorf("不再使用后应当能删除：%s", r.Message)
	}
}

// 加载权重和就绪两个阶段超时：说明是哪个阶段，并停掉容器。
func TestIntegrationPhaseTimeout(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.start()
	load := n.desired("load", 0, map[string]string{"FAKE_START_DELAY": "120s"})
	var spec api.DeploymentSpec
	if err := json.Unmarshal(load.SpecJson, &spec); err != nil {
		t.Fatal(err)
	}
	spec.StartupTimeout = "4s"
	load.SpecJson = toJSON(spec)
	ready := n.desired("ready", 1, nil)
	var engine api.EngineVersionSpec
	if err := json.Unmarshal(ready.EngineJson, &engine); err != nil {
		t.Fatal(err)
	}
	engine.Ready.Http, engine.Ready.Timeout = "/v1/never", "4s"
	ready.EngineJson = toJSON(engine)
	n.cp.apply(members(load, ready))
	for id, phase := range map[string]api.Phase{"load": api.PhaseLoad, "ready": api.PhaseReady} {
		var d api.Diagnosis
		eventually(t, 90*time.Second, id+" 第一次启动超时", func() bool {
			m := n.cp.member(id)
			return m != nil && len(m.DiagnosisJson) > 0 && json.Unmarshal(m.DiagnosisJson, &d) == nil && d.Code != ""
		})
		if d.Code != "startup_timeout" || d.Phase != phase || !strings.Contains(strings.Join(d.Log, " "), "阶段超时") {
			t.Errorf("%s：%+v", id, d)
		}
	}
	v := n.cp.apply(members())
	eventually(t, 60*time.Second, "停止", func() bool { return n.cp.appliedVersion() == v })
}

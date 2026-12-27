// SPDX-License-Identifier: Apache-2.0

//go:build integration

package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/wire"
)

func (n *dindNode) inspect(id, format string) string {
	return n.sh("docker inspect -f '" + format + "' " + id)
}

func (n *dindNode) only(replica string) string {
	n.t.Helper()
	ids := n.containers(replica)
	if len(ids) != 1 {
		n.t.Fatalf("副本 %s 应当只有一个容器，实际 %v", replica, ids)
	}
	return ids[0]
}

// killAgent 用 SIGKILL 杀掉节点代理进程，模拟崩溃；Docker 会把它重新拉起。
func (n *dindNode) killAgent() {
	n.t.Helper()
	n.cp.mu.Lock()
	before := n.cp.connects
	n.cp.mu.Unlock()
	n.sh("kill -9 $(docker inspect -f '{{.State.Pid}}' agent)")
	eventually(n.t, 40*time.Second, "节点代理重启后重连", func() bool { n.cp.mu.Lock(); defer n.cp.mu.Unlock(); return n.cp.connects > before })
}

func members(xs ...*pb.DesiredMember) func(*pb.Manifest) {
	return func(m *pb.Manifest) { m.Members = xs }
}

// 代理崩溃：引擎不受影响并被接管；清单重复下发不产生变化；离线期间移除的副本在回来后清理。
func TestIntegrationAdopt(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.start()
	r1, r2 := n.desired("r1", 0, nil), n.desired("r2", 1, nil)
	n.cp.apply(members(r1, r2))
	s := n.waitState("r1", wire.MemberRunning, 40*time.Second)
	n.waitState("r2", wire.MemberRunning, 20*time.Second)
	id := n.only("r1")
	at := n.inspect(id, "{{.State.StartedAt}}")

	n.killAgent()
	n.cp.mu.Lock()
	n.cp.status = nil
	n.cp.mu.Unlock()
	got := n.waitState("r1", wire.MemberRunning, 30*time.Second)
	if got.Port != s.Port || got.EngineKey != s.EngineKey || got.ContainerId != id || got.ReadyUnixMs != s.ReadyUnixMs {
		t.Fatalf("接管后状态变了：%v → %v", s, got)
	}
	if n.only("r1") != id || n.inspect(id, "{{.State.StartedAt}}") != at {
		t.Fatal("引擎容器被重启过")
	}

	for range 5 {
		v := n.cp.apply(func(*pb.Manifest) {})
		eventually(t, 10*time.Second, "确认重复的清单", func() bool { return n.cp.appliedVersion() == v })
	}
	if n.only("r1") != id || n.inspect(id, "{{.State.StartedAt}}") != at {
		t.Fatal("重复下发清单不应改变容器")
	}

	// 代理停着的时候清单变了。
	n.sh("docker stop -t 5 agent")
	v := n.cp.apply(members(r1))
	if len(n.containers("r2")) != 1 {
		t.Fatal("节点代理停止时引擎不应停止")
	}
	n.sh("docker start agent")
	eventually(t, 60*time.Second, "清理多余的容器", func() bool { return n.cp.appliedVersion() == v })
	if len(n.containers("r2")) != 0 || n.only("r1") != id {
		t.Fatal("应当只删除 r2")
	}
	if n.cp.joins != 1 {
		t.Fatalf("加入了 %d 次", n.cp.joins)
	}
}

// 引擎启动失败和运行中崩溃：诊断、换端口重试、不重试、按次数重试后放弃。
func TestIntegrationCrash(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.start()
	n.cp.apply(members(
		n.desired("ok", 0, nil),
		n.desired("port", 1, map[string]string{"FAKE_FAIL": "port_in_use", "FAKE_FAIL_PORTS": "20000,20001,20002,20003"}),
		n.desired("bad", 2, map[string]string{"FAKE_FAIL": "bad_argument"}),
		n.desired("unknown", 3, map[string]string{"FAKE_FAIL": "unknown"}),
	))
	bad := n.waitState("bad", wire.MemberFailed, 30*time.Second)
	var d api.Diagnosis
	if err := json.Unmarshal(bad.DiagnosisJson, &d); err != nil || d.Code != "bad_argument" || d.Attempts != 1 || len(d.Log) == 0 || d.Advice == "" {
		t.Fatalf("诊断不对：%s", bad.DiagnosisJson)
	}
	port := n.waitState("port", wire.MemberRunning, 60*time.Second)
	if port.Attempt < 2 || port.Port < 20004 {
		t.Fatalf("应当换端口重试：%v", port)
	}

	n.waitState("ok", wire.MemberRunning, 20*time.Second)
	old := n.only("ok")
	n.sh("docker kill " + old)
	eventually(t, 15*time.Second, "崩溃后重新启动", func() bool {
		m := n.cp.member("ok")
		return m != nil && m.State == wire.MemberStarting && m.Attempt == 2
	})
	if !strings.Contains(n.cp.member("ok").Message, "上一次失败") {
		t.Fatalf("没有说明上一次失败：%v", n.cp.member("ok"))
	}
	n.waitState("ok", wire.MemberRunning, 40*time.Second)
	if n.only("ok") == old {
		t.Fatal("应当是新容器")
	}

	un := n.waitState("unknown", wire.MemberFailed, 160*time.Second)
	if err := json.Unmarshal(un.DiagnosisJson, &d); err != nil || d.Attempts != 4 {
		t.Fatalf("应当在重试 3 次后放弃：%s", un.DiagnosisJson)
	}
	v := n.cp.apply(members())
	eventually(t, 40*time.Second, "全部停止", func() bool { return n.cp.appliedVersion() == v })
}

// foreign 在节点上起一个平台以外的程序监听端口，返回从别的主机能不能连上它。
func (n *dindNode) foreign(port int) func() bool {
	n.t.Helper()
	n.sh(fmt.Sprintf("nohup nc -lk -p %d -e true >/dev/null 2>&1 & sleep 0.3", port))
	ip := dockerRun(n.t, "inspect", "-f", "{{.NetworkSettings.Networks.bridge.IPAddress}}", n.name)
	return func() bool {
		_, err := dockerTry(nil, "run", "--rm", "--entrypoint", "nc", dindImage, "-z", "-w", "2", ip, strconv.Itoa(port))
		return err == nil
	}
}

// 防火墙：只有允许的来源能访问引擎端口，节点代理重启前后都有效。
func TestIntegrationFirewall(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.start()
	peer := func() (name, ip string) {
		name = "yaihub-n-" + randHex(4) + "-peer"
		dockerRun(t, "run", "-d", "--name", name, "--entrypoint", "sleep", dindImage, "600")
		t.Cleanup(func() { _, _ = dockerTry(nil, "rm", "-f", name) })
		return name, dockerRun(t, "inspect", "-f", "{{.NetworkSettings.Networks.bridge.IPAddress}}", name)
	}
	good, goodIP := peer()
	bad, _ := peer()
	n.cp.apply(func(m *pb.Manifest) {
		m.Members = []*pb.DesiredMember{n.desired("r1", 0, nil)}
		m.AllowedSources = []string{goodIP}
	})
	s := n.waitState("r1", wire.MemberRunning, 40*time.Second)
	addr := "http://" + net.JoinHostPort(s.Address, strconv.Itoa(int(s.Port))) + "/health"
	get := func(from string) error {
		_, err := dockerTry(nil, "exec", from, "wget", "-q", "-T", "2", "-O", "-", addr)
		return err
	}
	check := func(when string) {
		t.Helper()
		if err := get(good); err != nil {
			t.Fatalf("%s：允许的来源访问不了：%v", when, err)
		}
		if get(bad) == nil {
			t.Fatalf("%s：不允许的来源能访问引擎", when)
		}
	}
	check("启动后")
	n.sh("docker stop -t 5 agent")
	check("节点代理停止时")
	n.sh("docker start agent")
	time.Sleep(3 * time.Second)
	check("节点代理重启后")
	n.sh("docker run --rm --network host --cap-add NET_ADMIN --entrypoint yaihub-node " + agentImage + " version")
	// 换到一段有别的程序在用的端口：不启用新区间，不拦那个程序，原来的引擎继续受保护；那个程序停掉后自动启用。
	reach := n.foreign(12345)
	n.cp.apply(func(m *pb.Manifest) { m.SettingsJson = []byte(`{"replicaPorts":"12000-13000"}`) })
	eventually(t, 15*time.Second, "报告端口被占用", func() bool { return n.cp.event("PortsInUse") != "" })
	if e := n.cp.event("PortsInUse"); !strings.Contains(e, "12345") {
		t.Errorf("应说明是哪个端口：%s", e)
	}
	if !reach() {
		t.Error("拦住了别的程序")
	}
	check("新区间不能用时")
	n.sh("killall nc")
	n.cp.apply(func(m *pb.Manifest) { m.SettingsJson = nil })
	n.cp.apply(func(m *pb.Manifest) { m.AllowedSources = nil })
	eventually(t, 15*time.Second, "收回授权", func() bool { return get(good) != nil })
}

// 控制面断开：引擎不停；断开期间崩溃的引擎由节点代理自己恢复；重连后补报指标。
func TestIntegrationOffline(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.start()
	n.cp.apply(members(n.desired("r1", 0, nil), n.desired("r2", 1, nil)))
	n.waitState("r1", wire.MemberRunning, 40*time.Second)
	n.waitState("r2", wire.MemberRunning, 20*time.Second)
	id, crashed := n.only("r1"), n.only("r2")
	online := n.cp.offline()
	n.sh("docker kill " + crashed)
	killed := time.Now()
	// 退避 10 秒后重建；机器忙时 Docker 会慢，所以记录用时，不卡死在一个时间点上。
	defer func() {
		if t.Failed() {
			t.Logf("成员状态：%s", n.sh("cat /var/lib/yaihub/state/*.json | head -c 6000; docker events --since 3m --until 0s --filter type=container --format '{{.TimeNano}} {{.Action}} {{.Actor.Attributes.name}}' | tail -40"))
		}
	}()
	eventually(t, 60*time.Second, "断开期间重建崩溃的引擎", func() bool {
		ids := n.containers("r2")
		return len(ids) == 1 && ids[0] != crashed
	})
	t.Logf("崩溃后 %s 重建", time.Since(killed).Round(time.Second))
	if log := n.sh("docker logs agent 2>&1 | grep ReplicaAttemptFailed || true"); !strings.Contains(log, "后退出：引擎被强制结束") || strings.Contains(log, "启动失败") {
		t.Errorf("运行中被杀掉的引擎，事件没有说清楚：%s", log)
	}
	t.Logf("事件：%s", n.sh("docker logs --since 2m agent 2>&1 | grep -E 'Attempt|就绪'; docker events --since 3m --until 0s --filter type=container --format '{{.TimeNano}} {{.Action}} {{.Actor.Attributes.name}}' | tail -40"))
	offline := 35 * time.Second
	if d, err := time.ParseDuration(os.Getenv("YAIHUB_TEST_OFFLINE")); err == nil { // 发版前设为 30m
		offline = d
	}
	time.Sleep(max(0, offline-time.Since(killed)))
	if n.inspect(id, "{{.State.Running}}") != "true" {
		t.Fatal("断开后引擎停了")
	}
	// 断开时节点代理重启，也要按本地清单继续管理。
	n.sh("kill -9 $(docker inspect -f '{{.State.Pid}}' agent)")
	time.Sleep(5 * time.Second)
	if n.only("r1") != id {
		t.Fatal("节点代理重启后换了容器")
	}
	to := time.Now()
	online()
	eventually(t, 60*time.Second, "重连", func() bool { n.cp.mu.Lock(); defer n.cp.mu.Unlock(); return n.cp.stream != nil })
	n.waitState("r1", wire.MemberRunning, 20*time.Second)
	if s := n.waitState("r2", wire.MemberRunning, 20*time.Second); s.ContainerId != n.only("r2") || n.cp.member("r1").ContainerId != id {
		t.Errorf("重连后上报的容器与节点上的不一致：%v", s)
	}
	eventually(t, 20*time.Second, "恢复上报", func() bool {
		n.cp.mu.Lock()
		defer n.cp.mu.Unlock()
		return slices.ContainsFunc(n.cp.samples, func(s *pb.MetricsSample) bool { return s.UnixMs > to.UnixMilli() })
	})
}

// 断开不重启代理时，断线期间的指标在重连后补报。
func TestIntegrationMetrics(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.start()
	n.cp.apply(members(n.desired("r1", 0, nil)))
	s := n.waitState("r1", wire.MemberRunning, 40*time.Second)
	online := n.cp.offline()
	from := time.Now().Add(2 * time.Second).UnixMilli()
	time.Sleep(16 * time.Second)
	to := time.Now().UnixMilli()
	online()
	eventually(t, 60*time.Second, "补报断线期间的指标", func() bool {
		n.cp.mu.Lock()
		defer n.cp.mu.Unlock()
		c := 0
		for _, x := range n.cp.samples {
			if x.UnixMs > from && x.UnixMs < to {
				c++
			}
		}
		return c >= 2
	})
	n.cp.mu.Lock()
	x := n.cp.samples[len(n.cp.samples)-1]
	n.cp.mu.Unlock()
	if len(x.Devices) != 4 || x.Node.MemoryUsed == 0 || len(x.Members) != 1 || x.Members[0].MemoryBytes == 0 {
		t.Fatalf("样本不完整：%v", x)
	}
	if _, ok := x.Members[0].Values["running"]; !ok {
		t.Fatalf("缺少引擎指标：%v", x.Members[0])
	}

	// 采集间隔：平时 5 秒，压测期间 1 秒。
	gap := func() (out time.Duration) {
		start := time.Now().UnixMilli()
		eventually(t, 40*time.Second, "收到 4 个新样本", func() bool {
			n.cp.mu.Lock()
			defer n.cp.mu.Unlock()
			var at []int64
			for _, x := range n.cp.samples {
				if x.UnixMs > start {
					at = append(at, x.UnixMs)
				}
			}
			if len(at) < 4 {
				return false
			}
			slices.Sort(at)
			out = time.Duration(at[3]-at[1]) * time.Millisecond / 2
			return true
		})
		return out
	}
	if g := gap(); g < 4*time.Second || g > 6*time.Second {
		t.Errorf("平时的采集间隔是 %s，应为 5 秒", g)
	}
	n.cp.apply(func(m *pb.Manifest) { m.FastMetrics = true })
	eventually(t, 15*time.Second, "切到快速采集", func() bool { return n.cp.appliedVersion() == n.cp.manifest.Version })
	time.Sleep(6 * time.Second)
	if g := gap(); g < 500*time.Millisecond || g > 2*time.Second {
		t.Errorf("压测期间的采集间隔是 %s，应为 1 秒", g)
	}
	n.cp.apply(func(m *pb.Manifest) { m.FastMetrics = false })

	url := "http://127.0.0.1:19091/metrics"
	if _, err := n.try("wget -q -O - " + url); err == nil {
		t.Fatal("没有令牌也能抓取")
	}
	out := n.sh("wget -q -O - --header 'Authorization: Bearer " + metricToken + "' " + url)
	for _, want := range []string{`yaihub_device_temperature_celsius{`, `deployment="chat"`, `vllm:num_requests_running{`, `yaihub_member_running{`} {
		if !strings.Contains(out, want) {
			t.Errorf("指标里没有 %s", want)
		}
	}
	if strings.Contains(out, s.EngineKey) {
		t.Error("指标里有引擎密钥")
	}

	// 日志流。
	n.cp.mu.Lock()
	err := n.cp.stream.Send(&pb.ControlMessage{Kind: &pb.ControlMessage_Log{Log: &pb.LogRequest{StreamId: "l1", ReplicaId: "r1", Tail: 50}}})
	n.cp.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "日志", func() bool {
		n.cp.mu.Lock()
		defer n.cp.mu.Unlock()
		c := n.cp.chunks["l1"]
		return len(c) > 1 && len(c[0].LinesJson) > 0 && c[len(c)-1].Eof
	})

	// 卡死检测：让引擎卡住，并挂一个请求上去。
	n.sh("docker kill -s USR1 " + n.only("r1"))
	n.sh(fmt.Sprintf(`(wget -q -T 150 -O /dev/null --header 'Authorization: Bearer %s' --header 'Content-Type: application/json' --post-data '{"model":"chat","prompt":"hi","max_tokens":5}' http://%s:%d/v1/completions >/dev/null 2>&1 &)`, s.EngineKey, s.Address, s.Port))
	st := n.waitState("r1", wire.MemberStalled, 90*time.Second)
	if !strings.Contains(st.Message, "没有生成新的 token") {
		t.Errorf("卡死说明不对：%v", st.Message)
	}
	if n.inspect(n.only("r1"), "{{.State.Running}}") != "true" {
		t.Error("节点代理不应自己停掉卡死的副本")
	}
}

// 同时启动 8 个副本，其中一个候选端口已被别的程序占用。
func TestIntegrationPorts(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.config(map[string]any{"count": 8})
	n.start()
	eventually(t, 15*time.Second, "启用端口区间", func() bool { _, err := n.try("test -f /var/lib/yaihub/state/ports.json"); return err == nil })
	n.sh("nohup nc -lk -p 20002 >/dev/null 2>&1 &") // 启用之后才来占端口的程序：避开它
	var ms []*pb.DesiredMember
	for i := range 8 {
		ms = append(ms, n.desired(fmt.Sprintf("r%d", i), i, nil))
	}
	n.cp.apply(members(ms...))
	seen := map[int32]bool{20002: true}
	for i := range 8 {
		s := n.waitState(fmt.Sprintf("r%d", i), wire.MemberRunning, 60*time.Second)
		if seen[s.Port] || s.Attempt != 1 {
			t.Fatalf("端口冲突：%v", s)
		}
		seen[s.Port] = true
	}
	v := n.cp.apply(func(m *pb.Manifest) { m.Maintenance = true; m.Members = ms[:7] })
	eventually(t, 40*time.Second, "维护时仍能停止", func() bool { return n.cp.appliedVersion() == v })
	n.cp.apply(func(m *pb.Manifest) { m.Members = ms })
	time.Sleep(5 * time.Second)
	if len(n.containers("r7")) != 0 {
		t.Fatal("维护中不应启动新副本")
	}
}

// 主机重启（dind 整个重启）后，引擎自动恢复，且不计入失败次数。
func TestIntegrationReboot(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.start()
	n.cp.apply(members(n.desired("r1", 0, nil)))
	n.waitState("r1", wire.MemberRunning, 40*time.Second)
	id := n.only("r1")
	n.cp.mu.Lock()
	before := n.cp.connects
	n.cp.mu.Unlock()
	dockerRun(t, "restart", "-t", "10", n.name)
	n.waitDocker()
	eventually(t, 60*time.Second, "重启后重连", func() bool { n.cp.mu.Lock(); defer n.cp.mu.Unlock(); return n.cp.connects > before })
	eventually(t, 60*time.Second, "引擎恢复", func() bool {
		m := n.cp.member("r1")
		return m != nil && m.State == wire.MemberRunning && m.ContainerId != id && m.ContainerId != ""
	})
	if a := n.cp.member("r1").Attempt; a != 1 {
		t.Fatalf("主机重启不应计入失败次数：%d", a)
	}
}

// 设备插件卡死：杀掉重启；反复卡死后卡标为故障；恢复后自动变好。掉卡也能发现。
func TestIntegrationPlugin(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.start()
	n.cp.apply(members(n.desired("r1", 0, nil)))
	n.waitState("r1", wire.MemberRunning, 40*time.Second)
	id := n.only("r1")
	health := func(i int) api.Device {
		n.cp.mu.Lock()
		defer n.cp.mu.Unlock()
		var ds []api.Device
		_ = json.Unmarshal(n.cp.inv.DevicesJson, &ds)
		return ds[i]
	}
	n.config(map[string]any{"count": 4, "hang": []string{"health"}})
	eventually(t, 60*time.Second, "插件失败事件", func() bool { return n.cp.hasEvent("DevicePluginFailed") })
	eventually(t, 120*time.Second, "卡标为故障", func() bool { return health(0).Health == api.DeviceFaulty })
	if n.only("r1") != id {
		t.Fatal("插件故障不应影响引擎")
	}
	n.config(map[string]any{"count": 4})
	eventually(t, 60*time.Second, "插件恢复", func() bool { return health(0).Health == api.DeviceHealthy })
	n.config(map[string]any{"count": 4, "devices": map[string]any{"2": map[string]any{"missing": true}}})
	eventually(t, 30*time.Second, "发现掉卡", func() bool { return health(2).Missing && health(2).Health == api.DeviceFaulty })
}

// 控制面从备份恢复：纪元变了，清单里没有的旧容器保留，收到指令后才清理。
func TestIntegrationEpoch(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.start()
	r1, r2 := n.desired("r1", 0, nil), n.desired("r2", 1, nil)
	n.cp.apply(members(r1, r2))
	n.waitState("r1", wire.MemberRunning, 40*time.Second)
	n.waitState("r2", wire.MemberRunning, 20*time.Second)
	id1, id2 := n.only("r1"), n.only("r2")
	v := n.cp.apply(func(m *pb.Manifest) { m.Epoch, m.Version, m.Members = 2, 0, []*pb.DesiredMember{r1} })
	eventually(t, 20*time.Second, "新纪元生效", func() bool { return n.cp.appliedVersion() == v })
	eventually(t, 20*time.Second, "旧容器事件", func() bool { return n.cp.hasEvent("OrphanContainer") })
	time.Sleep(5 * time.Second)
	if n.only("r1") != id1 || n.only("r2") != id2 {
		t.Fatal("纪元变化不应动任何容器")
	}
	n.killAgent()
	time.Sleep(5 * time.Second)
	if n.only("r1") != id1 || n.only("r2") != id2 {
		t.Fatal("重启后也不应动旧容器")
	}
	if r := n.cp.command(wire.CmdRemoveOrphans, struct{}{}, 60*time.Second); !r.Ok {
		t.Fatal(r.Message)
	}
	if len(n.containers("r2")) != 0 || n.only("r1") != id1 {
		t.Fatal("应当只清理旧容器")
	}
}

// 升级：坏镜像退回；连不上控制面退回；好镜像接管。引擎全程不重启。
func TestIntegrationUpgrade(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.model()
	n.start()
	n.cp.apply(members(n.desired("r1", 0, nil)))
	n.waitState("r1", wire.MemberRunning, 40*time.Second)
	id := n.only("r1")
	at := n.inspect(id, "{{.State.StartedAt}}")
	n.sh("docker tag " + agentImage + " yaihub/node-test:v2 && docker tag " + engineImage + " yaihub/node-test:broken")
	agent := n.inspect("agent", "{{.Id}}")

	r := n.cp.command(wire.CmdUpgrade, wire.ImageArgs{Image: "yaihub/node-test:broken"}, 100*time.Second)
	if r.Ok || !strings.Contains(r.Message, "旧版本") {
		t.Fatalf("坏镜像应当失败并说明：%v", r)
	}
	if n.inspect("agent", "{{.Id}}") != agent || n.sh("docker ps -aq --filter name=agent-next") != "" {
		t.Fatal("没有退回旧版本")
	}

	send := func() {
		if err := n.cp.stream.Send(&pb.ControlMessage{Kind: &pb.ControlMessage_Command{Command: &pb.Command{Id: "up", Type: wire.CmdUpgrade, ArgsJson: toJSON(wire.ImageArgs{Image: "yaihub/node-test:v2"}), TimeoutSeconds: 120}}}); err != nil {
			t.Error(err)
		}
	}
	// 自检通过，但接管之后连不上控制面：退回旧版本。
	n.cp.mu.Lock()
	n.cp.trap = true
	send()
	n.cp.mu.Unlock()
	eventually(t, 60*time.Second, "交接", func() bool { n.cp.mu.Lock(); defer n.cp.mu.Unlock(); return n.cp.refuse })
	eventually(t, 150*time.Second, "删除接管失败的新容器", func() bool {
		return n.inspect("agent", "{{.RestartCount}}") == "1" && n.sh("docker ps -aq --filter name=agent-next") == ""
	})
	n.cp.mu.Lock()
	n.cp.refuse = false
	n.cp.mu.Unlock()
	eventually(t, 60*time.Second, "退回事件", func() bool { return n.cp.hasEvent("AgentRolledBack") })
	if n.inspect("agent", "{{.Id}}") != agent || n.only("r1") != id {
		t.Fatal("退回后不对")
	}

	n.cp.mu.Lock()
	before := n.cp.connects
	send()
	n.cp.mu.Unlock()
	eventually(t, 60*time.Second, "新版本接管", func() bool {
		n.cp.mu.Lock()
		defer n.cp.mu.Unlock()
		return n.cp.connects > before && slices.ContainsFunc(n.cp.events, func(e *pb.NodeEvent) bool { return e.Reason == "AgentUpgraded" })
	})
	if n.inspect("agent", "{{.Config.Image}} {{.HostConfig.RestartPolicy.Name}}") != "yaihub/node-test:v2 unless-stopped" || n.inspect("agent", "{{.Id}}") == agent {
		t.Fatal("新容器的名字、镜像或重启策略不对")
	}
	n.waitState("r1", wire.MemberRunning, 20*time.Second)
	if n.only("r1") != id || n.inspect(id, "{{.State.StartedAt}}") != at {
		t.Fatal("升级时引擎被重启")
	}
}

// 指令、部署策略和多成员启动门。
func TestIntegrationCommands(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	dir := n.model()
	n.sh(`printf 'kind: NodePolicy\nallowedHostPaths: [/data/tiny, /data/shared]\nallowedRegistries: [ghcr.io/yaibest]\n' > /var/lib/yaihub/policy.yaml`)
	n.start()
	r := n.cp.command(wire.CmdReadModelMeta, wire.PathArgs{Path: dir}, 20*time.Second)
	if !r.Ok || !strings.Contains(string(r.DataJson), `"model_type":"tiny"`) {
		t.Fatalf("读取元数据：%v", r)
	}
	if r := n.cp.command(wire.CmdReadModelMeta, wire.PathArgs{Path: "/etc"}, 20*time.Second); r.Ok {
		t.Fatal("策略不允许的目录应当拒绝")
	}
	ref := api.ModelRef{Source: api.SourceImported, Id: "my/tiny", Revision: "v1"}
	id := wire.ModelID(ref)
	if r := n.cp.command(wire.CmdModelImport, wire.ImportArgs{Path: dir, ModelID: id, Ref: ref}, 60*time.Second); !r.Ok {
		t.Fatalf("导入：%s", r.Message)
	}
	if r := n.cp.command(wire.CmdReadModelMeta, wire.PathArgs{Path: "cache:" + id}, 20*time.Second); !r.Ok {
		t.Fatalf("读取缓存元数据：%s", r.Message)
	}
	if r := n.cp.command(wire.CmdCacheVerify, wire.CacheArgs{ModelID: id}, 60*time.Second); !r.Ok {
		t.Fatalf("校验：%s", r.Message)
	}

	d := n.desired("r1", 0, nil)
	d.SpecJson = toJSON(api.DeploymentSpec{Engine: "fake/v1", Model: ref})
	denied := n.desired("denied", 1, nil)
	denied.Image = "docker.io/library/nginx:1"
	rankA, rankB := n.desired("multi", 2, nil), n.desired("multi", 3, nil)
	for i, m := range []*pb.DesiredMember{rankA, rankB} {
		m.Rank, m.Size, m.Start, m.MasterAddress, m.DistPort = int32(i), 2, false, "127.0.0.1", 25100
	}
	n.cp.apply(members(d, denied, rankA, rankB))
	n.waitState("r1", wire.MemberRunning, 40*time.Second)
	f := n.waitState("denied", wire.MemberFailed, 20*time.Second)
	if !strings.Contains(string(f.DiagnosisJson), "policy_denied") {
		t.Fatalf("策略诊断：%s", f.DiagnosisJson)
	}
	n.waitState("multi", wire.MemberPrepared, 30*time.Second)
	time.Sleep(2 * time.Second)
	if len(n.containers("multi")) != 0 {
		t.Fatal("下令之前不应启动")
	}
	if r := n.cp.command(wire.CmdCacheDelete, wire.CacheArgs{ModelID: id}, 30*time.Second); r.Ok {
		t.Fatal("使用中的模型不应能删除")
	}
	con := n.cp.command(wire.CmdConnectivity, struct{}{}, 100*time.Second)
	t.Logf("连通性：%s", con.DataJson)
	if !con.Ok || !strings.Contains(string(con.DataJson), "控制面") {
		t.Fatalf("连通性：%v", con)
	}
	n.cp.mu.Lock()
	for _, rs := range n.cp.results {
		for _, x := range rs {
			if x.Partial && strings.Contains(string(x.DataJson), "probeAddress") {
				t.Logf("测试端口：%s", x.DataJson)
			}
		}
	}
	n.cp.mu.Unlock()
	v := n.cp.apply(members())
	eventually(t, 60*time.Second, "停止", func() bool { return n.cp.appliedVersion() == v })
	acc := n.cp.command(wire.CmdAcceptance, struct{}{}, 150*time.Second)
	t.Logf("验收：%s", acc.DataJson)
	if !acc.Ok || !strings.Contains(string(acc.DataJson), "磁盘顺序读") {
		t.Fatalf("验收：%v", acc)
	}
	if r := n.cp.command(wire.CmdLeave, wire.LeaveArgs{CleanCache: true}, 60*time.Second); !r.Ok {
		t.Fatal(r.Message)
	}
	eventually(t, 30*time.Second, "节点代理停止", func() bool { return n.inspect("agent", "{{.State.Running}}") == "false" })
	if out := n.sh("ls /var/lib/yaihub"); strings.Contains(out, "identity") || strings.Contains(out, "models") {
		t.Fatalf("没有清理干净：%s", out)
	}
}

// 接入前检查：参数齐全时通过，缺少关键参数时指出来。
func TestIntegrationCheck(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	base := "docker run --rm -e YAIHUB_PLUGIN_FAKE_CONFIG=/var/lib/yaihub/fake.json -e YAIHUB_DEVICE_PLUGIN=/usr/local/bin/yaihub-plugin-fake -v /var/run/docker.sock:/var/run/docker.sock "
	run := func(flags string) (string, error) {
		return n.try(base + flags + " " + agentImage + fmt.Sprintf(" check --min-disk-gb 1 --server https://host.docker.internal:%d --ca-sha256 %s", n.cp.port, n.cp.ca.Fingerprint()))
	}
	out, err := run("--network host --cap-add NET_ADMIN -v /var/lib/yaihub:/var/lib/yaihub")
	if err != nil || strings.Contains(out, "[失败]") {
		t.Errorf("应当全部通过：%s", out)
	}
	for flags, want := range map[string]string{
		"--add-host host.docker.internal:host-gateway --cap-add NET_ADMIN -v /var/lib/yaihub:/var/lib/yaihub": "没有使用主机网络",
		"--network host -v /var/lib/yaihub:/var/lib/yaihub":                                                   "operation not permitted",
		"--network host --cap-add NET_ADMIN -v /var/lib/yaihub/fake.json:/var/lib/yaihub/fake.json":           "没有从主机挂载",
	} {
		if out, err := run(flags); err == nil || !strings.Contains(out, want) {
			t.Errorf("%s：应当失败并提到 %q：%s", flags, want, out)
		}
	}
	// 其余各项逐个造故障：都要停止加入，指出是哪一项，并给出修复办法。
	good := map[string]any{"count": 4}
	full := "--network host --cap-add NET_ADMIN -v /var/lib/yaihub:/var/lib/yaihub"
	fault := func(item, want string) {
		t.Helper()
		out, err := run(full)
		i := strings.Index(out, "[失败] "+item)
		if err == nil || i < 0 || !strings.Contains(out[i:], want) || strings.Count(out, "[失败]") != 1 {
			t.Errorf("%s：应当只有这一项失败并提到 %q：%s", item, want, out)
		}
	}
	n.config(map[string]any{"count": 0})
	fault("加速卡", "确认驱动已安装")
	n.config(map[string]any{"count": 4, "fail": []string{"inventory"}})
	fault("加速卡", "注入的错误")
	n.config(map[string]any{"count": 4, "cdi": true})
	fault("加速卡注入容器", "nvidia-container-toolkit")
	n.config(map[string]any{"count": 4, "checks": []api.CheckResult{{Name: "Fabric Manager", Message: "没有运行", Fix: "systemctl start nvidia-fabricmanager"}}})
	fault("Fabric Manager", "systemctl start nvidia-fabricmanager")
	n.config(good)
	ports := n.sh("cat /proc/sys/net/ipv4/ip_local_port_range")
	n.sh("echo '20000 40000' > /proc/sys/net/ipv4/ip_local_port_range")
	fault("端口", "ip_local_reserved_ports=20000-29999")
	n.sh("echo '" + ports + "' > /proc/sys/net/ipv4/ip_local_port_range")
	// 端口区间里有别的程序：停止加入，并给出一段能用的端口；换成那段后通过。检查本身不留下防火墙规则。
	n.sh("nohup nc -lk -s 127.0.0.1 -p 25432 -e true >/dev/null 2>&1 & sleep 0.3") // 只监听本机的不算，例如平台自带的数据库
	if out, err := run(full); err != nil {
		t.Errorf("只监听本机的程序不应影响加入：%s", out)
	}
	reach := n.foreign(26379)
	fault("端口", "--replica-ports 20000-21999 --dist-ports 22000-24999")
	if out, err := n.try(base + full + " " + agentImage + fmt.Sprintf(" check --min-disk-gb 1 --server https://host.docker.internal:%d --ca-sha256 %s --replica-ports 20000-21999 --dist-ports 22000-24999", n.cp.port, n.cp.ca.Fingerprint())); err != nil {
		t.Errorf("换端口后应当通过：%s", out)
	}
	if !reach() {
		t.Error("接入前检查拦住了别的程序")
	}
	n.sh("killall nc")
	skew := func(d time.Duration) { n.cp.mu.Lock(); n.cp.skew = d; n.cp.mu.Unlock() }
	skew(10 * time.Second)
	fault("时间同步", "chrony")
	skew(0)
	disk := func(args string) (string, error) {
		return n.try(base + full + " " + agentImage + " check " + args)
	}
	if out, err := disk(fmt.Sprintf("--min-disk-gb 9999999 --server https://host.docker.internal:%d --ca-sha256 %s", n.cp.port, n.cp.ca.Fingerprint())); err == nil || !strings.Contains(out, "[失败] 磁盘") {
		t.Errorf("磁盘不够时应当失败：%s", out)
	}
	if out, err := disk("--min-disk-gb 1 --server https://host.docker.internal:1 --ca-sha256 " + n.cp.ca.Fingerprint()); err == nil || !strings.Contains(out, "[失败] 连接控制面") || !strings.Contains(out, "防火墙") {
		t.Errorf("连不上控制面时应当失败：%s", out)
	}
	if out, err := run(full); err != nil {
		t.Errorf("故障都恢复后应当通过：%s", out)
	}
}

// ---- 模型下载 ----

// slowHub 模拟 Hugging Face，按固定速度发送，并记录断点续传的请求。
type slowHub struct {
	files map[string][]byte
	rate  int
	port  int

	mu     sync.Mutex
	ranges []string
	auth   []string
}

func newSlowHub(t *testing.T, size, rate int) *slowHub {
	h := &slowHub{rate: rate, files: map[string][]byte{"config.json": []byte(`{"model_type":"tiny"}`), "model.safetensors": bytes.Repeat([]byte("0123456789abcdef"), size/16)}}
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	h.port = ln.Addr().(*net.TCPAddr).Port
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return h
}

func (h *slowHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	h.mu.Lock()
	h.auth = append(h.auth, r.Header.Get("Authorization"))
	h.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/api/models/o/") {
		var sib []any
		for k, v := range h.files {
			s := sha256.Sum256(v)
			sib = append(sib, map[string]any{"rfilename": k, "size": len(v), "blobId": strings.Repeat("b", 40), "lfs": map[string]any{"size": len(v), "sha256": hex.EncodeToString(s[:]), "pointerSize": 1}})
		}
		_, _ = w.Write(toJSON(map[string]any{"id": "o/" + strings.Split(r.URL.Path, "/")[4], "sha": sha, "siblings": sib}))
		return
	}
	_, name, _ := strings.Cut(r.URL.Path, "/resolve/"+sha+"/")
	b, ok := h.files[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	start := 0
	w.Header().Set("ETag", `"x"`)
	w.Header().Set("X-Repo-Commit", sha)
	if v := r.Header.Get("Range"); v != "" {
		_, _ = fmt.Sscanf(v, "bytes=%d-", &start)
		h.mu.Lock()
		h.ranges = append(h.ranges, v)
		h.mu.Unlock()
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(b)-1, len(b)))
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(b)-start))
	if start > 0 {
		w.WriteHeader(http.StatusPartialContent)
	}
	if r.Method == http.MethodHead {
		return
	}
	for step := h.rate / 10; start < len(b); start += step {
		if _, err := w.Write(b[start:min(start+step, len(b))]); err != nil {
			return
		}
		w.(http.Flusher).Flush()
		time.Sleep(100 * time.Millisecond)
	}
}

// useFullImage 改用正式镜像。里面没有假设备插件，从测试镜像里取出来放到数据目录。
func (n *dindNode) useFullImage() {
	n.t.Helper()
	n.image = fullImage
	n.sh("c=$(docker create " + agentImage + ") && docker cp $c:/usr/local/bin/yaihub-plugin-fake /var/lib/yaihub/plugin-fake && docker rm $c")
	n.flags = []string{"--device-plugin", "/var/lib/yaihub/plugin-fake"}
}

// 下载中断后续传：先杀下载器，再杀节点代理。需要完整镜像。
func TestIntegrationDownload(t *testing.T) {
	t.Parallel()
	const size = 60 << 20
	h := newSlowHub(t, size, 3<<20)
	n := startNode(t, fullImage)
	n.useFullImage()
	set := toJSON(api.EnvSettings{Huggingface: api.ModelSourceSettings{Endpoint: fmt.Sprintf("http://host.docker.internal:%d", h.port)}})
	n.cp.manifest.SettingsJson = set
	n.start()
	ref := api.ModelRef{Source: api.SourceHuggingFace, Id: "o/m", Revision: strings.Repeat("a", 40)}
	d := n.desired("r1", 0, nil)
	d.SettingsJson = set
	d.SpecJson = toJSON(api.DeploymentSpec{Engine: "fake/v1", Model: ref})
	same := n.desired("r2", 1, nil)
	same.SettingsJson, same.SpecJson = d.SettingsJson, d.SpecJson
	var ev api.EngineVersionSpec
	if err := json.Unmarshal(d.EngineJson, &ev); err != nil {
		t.Fatal(err)
	}
	ev.CacheDirs = []string{"/root/.cache/x"}
	d.EngineJson = toJSON(ev)
	n.cp.apply(members(d, same))
	progress := func() float64 {
		m := n.cp.member("r1")
		if m == nil || m.Phase != string(api.PhaseModel) {
			return 0
		}
		return m.Progress
	}
	eventually(t, 60*time.Second, "下载过半之前", func() bool { return progress() > 0.2 })
	if c := n.sh("ps -o args | grep -c '[d]ownload.py'"); c != "1" {
		t.Errorf("两个副本用同一个模型，应当只有一个下载任务，实际 %s 个", c)
	}
	n.sh("pkill -9 -f download.py")
	eventually(t, 60*time.Second, "续传", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.ranges) > 0 })
	eventually(t, 60*time.Second, "继续前进", func() bool { return progress() > 0.5 })
	n.killAgent()
	s := n.waitState("r1", wire.MemberRunning, 90*time.Second)
	n.waitState("r2", wire.MemberRunning, 60*time.Second)
	if !n.cp.hasEvent("ModelFromMirror") {
		t.Error("没有提示模型来自第三方镜像站")
	}
	h.mu.Lock()
	t.Logf("续传请求：%v；最终 %v", h.ranges, s.State)
	if len(h.ranges) < 2 || strings.HasPrefix(h.ranges[len(h.ranges)-1], "bytes=0-") {
		t.Errorf("没有续传：%v", h.ranges)
	}
	h.mu.Unlock()
	if out, err := n.try("ps -o args | grep -c '[d]ownload.py'"); err == nil {
		t.Errorf("还有残留的下载进程：%s", out)
	}
	eventually(t, 10*time.Second, "缓存完整", func() bool {
		n.cp.mu.Lock()
		defer n.cp.mu.Unlock()
		return len(n.cp.caches) == 1 && n.cp.caches[0].State == api.CacheComplete
	})
	// 编译缓存：引擎换新后挂的还是同一个目录，里面的东西还在。
	const source = `{{range .Mounts}}{{if eq .Destination "/root/.cache/x"}}{{.Source}} {{.RW}}{{end}}{{end}}`
	old := n.only("r1")
	dir := n.inspect(old, source)
	if other := n.inspect(n.only("r2"), source); dir == "" {
		dir = other
	} else if other != "" {
		t.Errorf("两个副本同时启动，只能有一个用缓存：%q、%q", dir, other)
	}
	if !strings.HasPrefix(dir, "/var/lib/yaihub/engine-cache/"+wire.ModelID(ref)+"/") || !strings.HasSuffix(dir, " true") {
		t.Fatalf("没有挂上可写的编译缓存：%q", dir)
	}
	n.sh("touch " + strings.TrimSuffix(dir, " true") + "/kept")
	d.Generation++
	n.cp.apply(members(d, same))
	eventually(t, 60*time.Second, "换成新容器", func() bool { c := n.containers("r1"); return len(c) == 1 && c[0] != old })
	n.waitState("r1", wire.MemberRunning, 60*time.Second)
	if again := n.inspect(n.only("r1"), source); again != dir {
		t.Errorf("换新后没有用同一个目录：%q，原来是 %q", again, dir)
	}
	n.sh("test -e " + strings.TrimSuffix(dir, " true") + "/kept")
}

// 从真实的 Hugging Face 和 ModelScope 各下载一个小模型。需要外网和完整镜像，默认跳过。
func TestIntegrationPublicSources(t *testing.T) {
	if os.Getenv("YAIHUB_TEST_PUBLIC") == "" {
		t.Skip("设置 YAIHUB_TEST_PUBLIC=1 后运行")
	}
	t.Parallel()
	n := startNode(t, fullImage)
	n.useFullImage()
	n.start()
	hf, ms := n.desired("hf", 0, nil), n.desired("ms", 1, nil)
	hf.SpecJson = toJSON(api.DeploymentSpec{Engine: "fake/v1", Model: api.ModelRef{Source: api.SourceHuggingFace, Id: "hf-internal-testing/tiny-random-gpt2", Revision: "71034c5d8bde858ff824298bdedc65515b97d2b9"}})
	ms.SpecJson = toJSON(api.DeploymentSpec{Engine: "fake/v1", Model: api.ModelRef{Source: api.SourceModelScope, Id: "Qwen/Qwen2.5-0.5B-Instruct", Revision: "master", Include: []string{"*.json"}}})
	n.cp.apply(members(hf, ms))
	n.waitState("hf", wire.MemberRunning, 150*time.Second)
	n.waitState("ms", wire.MemberRunning, 150*time.Second)
	t.Logf("缓存：%s", n.sh("cd /var/lib/yaihub/models && find . -type f -not -path './.helper/*' | xargs ls -l"))
	con := n.cp.command(wire.CmdConnectivity, struct{}{}, 100*time.Second)
	t.Logf("连通性：%s", con.DataJson)
	r := n.cp.command(wire.CmdResolveImage, wire.ImageArgs{Image: "alpine:3.20"}, 30*time.Second)
	t.Logf("镜像摘要：%v", r)
}

// 加入与续期：指纹或令牌不对时拒绝并说明原因；续期后新证书可用。不需要 dind。
func TestIntegrationIdentity(t *testing.T) {
	t.Parallel()
	c := newFakeControl(t)
	agent := func(token, fp string) *Agent {
		d := dirs{t.TempDir()}
		if err := d.init(); err != nil {
			t.Fatal(err)
		}
		return &Agent{d: d, opt: Options{Server: fmt.Sprintf("https://127.0.0.1:%d", c.port), Token: token, CASHA256: fp, Name: "n1"}}
	}
	if err := agent("wrong", c.ca.Fingerprint()).EnsureJoined(t.Context()); err == nil || !strings.Contains(err.Error(), "令牌无效") {
		t.Errorf("令牌不对：%v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := agent(joinToken, strings.Repeat("ab", 32)).EnsureJoined(ctx); err == nil || !strings.Contains(err.Error(), "指纹") {
		t.Errorf("指纹不对时应当立即拒绝并说明：%v", err)
	}
	a := agent(joinToken, c.ca.Fingerprint())
	if err := a.EnsureJoined(t.Context()); err != nil {
		t.Fatal(err)
	}
	old := a.identity()
	if err := a.renew(t.Context()); err != nil {
		t.Fatal(err)
	}
	if id := a.identity(); id.Cert == old.Cert || id.Key == old.Key {
		t.Error("证书没有换新")
	}
	again := agent("", "")
	again.d = a.d
	if err := again.EnsureJoined(t.Context()); err != nil {
		t.Fatalf("重启后应当使用已有身份，不需要令牌：%v", err)
	}
	if err := again.renew(t.Context()); err != nil {
		t.Errorf("新证书不能用：%v", err)
	}
}

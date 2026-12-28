// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/yaibest/yaihub/internal/apiv1"
)

func online(t *testing.T, node string) bool {
	t.Helper()
	code, b, err := call("GET", "/nodes/"+node, nil)
	return err == nil && code == 200 && strings.Contains(string(b), `"state":"online"`)
}

func otherNode(n string) string {
	if n == "node1" {
		return "node2"
	}
	return "node1"
}

// 杀掉节点代理：引擎不受影响；节点代理自动重启并接管原来的容器。
func TestFaultKillAgent(t *testing.T) {
	a := deploy(t, "kill-agent", 2, 1, "")
	before := append(containers(t, "node1", a.name), containers(t, "node2", a.name)...)
	started := sh(t, "node1", "docker inspect -f '{{.State.StartedAt}}' yaihub-node")
	a.during(func() {
		sh(t, "node1", "kill -9 $(docker inspect -f '{{.State.Pid}}' yaihub-node)")
		eventually(t, 60*time.Second, "节点代理重启并连上", func() bool {
			now, err := trySh("node1", "docker inspect -f '{{.State.StartedAt}} {{.State.Running}}' yaihub-node")
			return err == nil && !strings.HasPrefix(now, started) && strings.HasSuffix(now, "true") && online(t, "node1")
		})
		time.Sleep(5 * time.Second)
	})
	if after := append(containers(t, "node1", a.name), containers(t, "node2", a.name)...); !slices.Equal(before, after) {
		t.Errorf("引擎容器变了：%v → %v", before, after)
	}
}

// 控制面和数据库都停掉：推理继续；网关重启后按快照转发和鉴权；恢复后状态一致。
func TestFaultControlPlaneDown(t *testing.T) {
	a := deploy(t, "cp-down", 2, 1, "")
	before := append(containers(t, "node1", a.name), containers(t, "node2", a.name)...)
	t.Cleanup(func() { compose(t, "up", "-d", "--wait", "postgres", "server") }) // 失败时也要恢复，不影响后面的测试
	a.during(func() {
		compose(t, "stop", "--timeout", "3", "server", "postgres")
		time.Sleep(20 * time.Second)
	})
	compose(t, "restart", "--timeout", "3", "gateway")
	eventually(t, 15*time.Second, "网关按快照恢复服务", func() bool { return a.chat() == nil })
	good := a.key
	a.key = "yk-wrong"
	if err := a.chat(); err == nil || !strings.HasPrefix(err.Error(), "401") {
		t.Errorf("控制面停掉时，错误的密钥应该得到 401：%v", err)
	}
	a.key = good
	a.during(func() {
		compose(t, "up", "-d", "--wait", "postgres", "server")
		eventually(t, 60*time.Second, "节点重新连上", func() bool { return online(t, "node1") && online(t, "node2") })
		a.running(30 * time.Second)
	})
	if after := append(containers(t, "node1", a.name), containers(t, "node2", a.name)...); !slices.Equal(before, after) {
		t.Errorf("引擎容器变了：%v → %v", before, after)
	}
}

// 控制面停住（虚拟机暂停、主机卡死）又恢复：不能因为自己没收到心跳，就把好好的节点判成失联。
func TestFaultControlPlaneFrozen(t *testing.T) {
	a := deploy(t, "cp-frozen", 2, 1, "")
	start := time.Now().Add(-time.Second)
	box := project + "-server-1"
	t.Cleanup(func() { _, _ = docker("unpause", box) })
	a.during(func() {
		for range 2 {
			if out, err := docker("pause", box); err != nil {
				t.Fatal(out)
			}
			time.Sleep(40 * time.Second)
			if out, err := docker("unpause", box); err != nil {
				t.Fatal(out)
			}
			eventually(t, 60*time.Second, "节点都在线", allOnline)
			time.Sleep(5 * time.Second)
		}
	})
	if event(t, "NodeLost", start) {
		t.Error("误判了节点失联")
	}
}

// 设备插件卡住：节点代理继续工作并产生事件，已有副本不受影响；恢复后有恢复事件。
func TestFaultPluginHang(t *testing.T) {
	a := deploy(t, "plugin-hang", 1, 1, "")
	node := a.replicas()[0].Members[0].Node
	start := time.Now().Add(-time.Second)
	t.Cleanup(func() { gpus(t, node, "") })
	a.during(func() {
		gpus(t, node, `,"hang":["health","metrics","inventory"]`)
		eventually(t, 90*time.Second, "插件失败事件", func() bool { return event(t, "DevicePluginFailed", start) })
		if !online(t, node) {
			t.Error("插件卡住时节点掉线了")
		}
		gpus(t, node, "")
		eventually(t, 90*time.Second, "插件恢复事件", func() bool { return event(t, "DevicePluginRecovered", start) })
	})
}

// 掉卡：15 秒内看到；副本迁到好的卡上；故障标记要手动恢复。
func TestFaultCardDrop(t *testing.T) {
	a := deploy(t, "card-drop", 2, 1, "")
	m := a.replicas()[0].Members[0]
	idx, uuid := m.DeviceIndexes[0], m.Devices[0]
	t.Cleanup(func() {
		gpus(t, m.Node, "")
		eventually(t, 30*time.Second, "手动恢复这张卡", func() bool {
			code, _, err := call("POST", "/nodes/"+m.Node+"/devices/"+uuid+"/actions", api.DeviceAction{Action: "recover"})
			return err == nil && code < 300
		})
	})
	gpus(t, m.Node, fmt.Sprintf(`,"devices":{"%d":{"missing":true}}`, idx))
	seen := eventually(t, 15*time.Second, "控制面看到卡故障", func() bool {
		var n api.Node
		ok(t, "GET", "/nodes/"+m.Node, nil, &n)
		i := slices.IndexFunc(n.Devices, func(d api.Device) bool { return d.Uuid == uuid })
		return i < 0 || n.Devices[i].Health == api.DeviceFaulty
	})
	t.Logf("%s 后看到掉卡", seen.Round(100*time.Millisecond))
	eventually(t, 60*time.Second, "副本换到好的卡", func() bool {
		rs := a.replicas()
		return len(rs) == 2 && !slices.ContainsFunc(rs, func(r api.Replica) bool {
			return r.State != api.ReplicaRunning || slices.Contains(r.Members[0].Devices, uuid)
		})
	})
	if err := a.chat(); err != nil {
		t.Error(err)
	}
}

// 引擎卡死：网关摘除，节点代理截取日志后重启副本。
func TestFaultEngineHang(t *testing.T) {
	a := deploy(t, "hang", 2, 1, "stallTimeout: 5s")
	m := a.replicas()[0].Members[0]
	start := time.Now().Add(-time.Second)
	sh(t, m.Node, "docker kill -s USR1 "+m.ContainerId)
	go func() { // 卡住的请求必须存在，才能判定卡死
		for range 8 {
			go func() { _ = a.chat() }()
		}
	}()
	eventually(t, 60*time.Second, "卡死事件", func() bool { return event(t, "ReplicaStalled", start) })
	eventually(t, 60*time.Second, "重启后全部就绪", func() bool {
		rs := a.replicas()
		return len(rs) == 2 && !slices.ContainsFunc(rs, func(r api.Replica) bool {
			return r.State != api.ReplicaRunning || r.Members[0].ContainerId == m.ContainerId
		})
	})
	a.during(func() { time.Sleep(3 * time.Second) })
}

// Docker 重启（等于整台节点重启）：节点代理自动起来，引擎重新启动，另一台节点继续服务。
func TestFaultDockerRestart(t *testing.T) {
	a := deploy(t, "docker-restart", 2, 1, "")
	node := a.replicas()[0].Members[0].Node
	if a.replicas()[1].Members[0].Node == node {
		t.Fatal("两个副本应该分散在两台节点上")
	}
	total, bad := a.traffic(func() {
		compose(t, "restart", "--timeout", "10", node)
		eventually(t, 90*time.Second, "节点恢复", func() bool { return online(t, node) && len(containers(t, node, a.name)) == 1 })
		a.running(60 * time.Second)
	})
	// 断开时正在处理的请求无法重试，其余都要成功。
	t.Logf("期间 %d 个请求，失败 %d 个", total, bad)
	if bad > 2 || total == 0 {
		t.Errorf("失败的请求太多：%d/%d", bad, total)
	}
}

// 节点失联：15 秒内停止转发；超过等待时间后迁走；恢复后不会多出副本。
func TestFaultNodeLost(t *testing.T) {
	var g api.GlobalSettings
	ok(t, "GET", "/settings", nil, &g)
	g.MigrateAfterSeconds = 25
	ok(t, "PUT", "/settings", g, nil)
	a := deploy(t, "node-lost", 2, 1, "")
	node := a.replicas()[0].Members[0].Node
	if _, err := docker("pause", project+"-"+node+"-1"); err != nil {
		t.Fatal(err)
	}
	paused := true
	unpause := func() {
		if paused {
			_, _ = docker("unpause", project+"-"+node+"-1")
			paused = false
		}
	}
	t.Cleanup(unpause)
	d := eventually(t, 25*time.Second, "标为失联", func() bool { return !online(t, node) })
	t.Logf("%s 后标为失联", d.Round(100*time.Millisecond))
	if d > 15*time.Second {
		t.Errorf("用了 %s 才标为失联，要求 15 秒", d)
	}
	a.during(func() {
		eventually(t, 90*time.Second, "副本迁到另一台节点", func() bool {
			n := 0
			for _, r := range a.replicas() {
				if r.State == api.ReplicaRunning && r.Members[0].Node == otherNode(node) {
					n++
				}
			}
			return n == 2
		})
		unpause()
		eventually(t, 60*time.Second, "节点恢复，旧副本停掉", func() bool {
			return online(t, node) && len(containers(t, node, a.name)) == 0 && len(a.replicas()) == 2
		})
	})
}

// 备用目标：杀掉主部署的引擎，1 秒内转到备用；主部署的机器断电，10 秒内转到备用；恢复后都马上回来。
func TestFaultFallback(t *testing.T) { // 2-L6
	for _, n := range []string{"node1", "node2"} {
		var v api.Node
		ok(t, "GET", "/nodes/"+n, nil, &v)
		ok(t, "PUT", "/nodes/"+n, api.NodeInput{Version: v.Version, Labels: map[string]string{"box": n}}, nil)
	}
	main := deploy(t, "fallback-main", 1, 1, "placement: { nodeSelector: { box: node1 } }")
	spare := deploy(t, "fallback-spare", 1, 1, "placement: { nodeSelector: { box: node2 } }")
	set := func(fallback []api.ServiceFallback) {
		t.Helper()
		var s api.Service
		ok(t, "GET", "/services/"+main.name, nil, &s)
		s.Spec.Fallback = fallback
		ok(t, "PUT", "/services/"+main.name, api.ServiceInput{Name: s.Name, Version: s.Version, Spec: s.Spec}, nil)
	}
	set([]api.ServiceFallback{{Deployment: spare.name}})
	t.Cleanup(func() { set(nil) }) // 还当着备用的部署删不掉
	time.Sleep(2 * time.Second)

	// 每 20 毫秒发一个，不等前面的返回，记下各由谁处理。
	type shot struct {
		at time.Time
		by string // 空的是失败
	}
	watch := func(what string, within time.Duration, cut, restore func()) {
		t.Helper()
		var mu sync.Mutex
		var wg sync.WaitGroup
		var shots []shot
		stop, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				case <-time.After(20 * time.Millisecond):
				}
				wg.Go(func() {
					at := time.Now()
					by, err := main.who()
					mu.Lock()
					defer mu.Unlock()
					if err != nil && !strings.HasPrefix(err.Error(), "502") {
						t.Errorf("%s：%s 发出的请求过了 %s 失败：%v", what, at.Format("15:04:05.000"), time.Since(at).Round(time.Millisecond), err)
					}
					shots = append(shots, shot{at, by})
				})
			}
		}()
		last := func(by string) bool { // 最近的请求由谁处理
			mu.Lock()
			defer mu.Unlock()
			return len(shots) > 0 && shots[len(shots)-1].by == by
		}
		time.Sleep(time.Second)
		start := time.Now()
		cut()
		gone := time.Now()
		moved := eventually(t, 30*time.Second, "转到备用", func() bool { return last(spare.name) })
		var s api.Service
		eventually(t, 15*time.Second, "服务写着正在用备用目标", func() bool {
			ok(t, "GET", "/services/"+main.name, nil, &s)
			return s.UsingFallback != nil && s.UsingFallback.Target == spare.name
		})
		restore()
		main.running(120 * time.Second)
		back := eventually(t, 30*time.Second, "回到主部署", func() bool { return last(main.name) })
		eventually(t, 30*time.Second, "结束的事件", func() bool { return event(t, "FallbackEnded", start) })
		close(stop)
		<-done
		wg.Wait()
		by := map[string]int{}
		for _, x := range shots {
			if by[x.by]++; x.by == "" && x.at.After(gone) { // 断开之前已经发给引擎的会失败，之后的一个都不能
				t.Errorf("%s：断开 %s 以后发出的请求失败了", what, x.at.Sub(gone).Round(time.Millisecond))
			}
		}
		t.Logf("%s：%s 后转到备用；主部署就绪后 %s 回来；备用处理了 %d 个，断开那一刻正在处理的失败了 %d 个", what, moved.Round(10*time.Millisecond), back.Round(10*time.Millisecond), by[spare.name], by[""])
		if moved > within || !event(t, "FallbackStarted", start) {
			t.Errorf("%s：要求 %s 内转过去，并记下事件", what, within)
		}
	}

	watch("引擎进程退出", time.Second, func() {
		sh(t, "node1", "docker kill -s KILL "+main.replicas()[0].Members[0].ContainerId)
	}, func() { // 节点代理会自己重启引擎，先等控制面看到它停了
		eventually(t, 30*time.Second, "主部署停了", func() bool { return main.get().Ready == 0 })
	})

	box, network := project+"-node1-1", project+"_default"
	ip, err := docker("inspect", "-f", `{{(index .NetworkSettings.Networks "`+network+`").IPAddress}}`, box)
	if err != nil {
		t.Fatal(ip)
	}
	connected := true
	connect := func() {
		if !connected {
			if out, err := docker("network", "connect", "--ip", strings.TrimSpace(ip), "--alias", "node1", network, box); err != nil {
				t.Fatal(out)
			}
			connected = true
		}
	}
	t.Cleanup(connect)
	// 从网络上看，拔掉网线和断电一样：没有人回包，也没有人说连接断了。
	watch("机器断电", 10*time.Second, func() {
		if out, err := docker("network", "disconnect", network, box); err != nil {
			t.Fatal(out)
		}
		connected = false
	}, connect)
}

// 磁盘写满：下载前就说明缺多少空间，节点代理和已有副本不受影响。
func TestFaultDiskFull(t *testing.T) {
	a := deploy(t, "disk-full", 1, 1, "")
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)
	hub := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Repo-Commit", sha)
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/models/org/huge"):
			_, _ = fmt.Fprintf(w, `{"id":"org/huge","sha":%q,"siblings":[{"rfilename":"model.safetensors","size":900000000000000,"blobId":"x","lfs":{"sha256":"%064d","size":900000000000000,"pointerSize":100}}]}`, sha, 0)
		case strings.HasSuffix(r.URL.Path, "config.json"):
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	})}
	go func() { _ = hub.Serve(ln) }()
	t.Cleanup(func() { _ = hub.Close() })
	endpoint := fmt.Sprintf("http://host.docker.internal:%d", ln.Addr().(*net.TCPAddr).Port)
	a.during(func() {
		spec := api.DeploymentSpec{Model: api.ModelRef{Source: api.SourceHuggingFace, Id: "org/huge"}, Engine: "fake", EngineVersion: "v1", DrainTimeout: "1s"}
		spec.Settings.Huggingface.Endpoint = endpoint
		big := &app{t: t, name: "huge"}
		t.Cleanup(big.remove)
		one := 1
		ok(t, "POST", "/deployments", api.DeploymentInput{Name: "huge", Replicas: &one, Spec: spec}, nil)
		eventually(t, 60*time.Second, "说明磁盘空间不够", func() bool {
			return slices.ContainsFunc(big.replicas(), func(r api.Replica) bool {
				return strings.Contains(r.Reason+r.Diagnosis.Title+r.Diagnosis.Advice+strings.Join(r.Diagnosis.Log, ""), "空间")
			})
		})
		b := big.replicas()[0]
		t.Logf("原因：%s %s %s", b.Reason, b.Diagnosis.Title, b.Diagnosis.Advice)
	})
	if !online(t, "node1") || !online(t, "node2") {
		t.Error("节点代理受影响了")
	}
}

// 每种设备故障各走一遍：故障的卡上副本迁走，恢复正常后也不自动启用，要管理员手动恢复；
// 降级的卡上副本留着，但不再放新副本。掉卡和插件卡死另有测试。
func TestFaultDevices(t *testing.T) { // 1A-J1
	device := func(node, uuid string) (d api.Device) {
		var n api.Node
		ok(t, "GET", "/nodes/"+node, nil, &n)
		if i := slices.IndexFunc(n.Devices, func(d api.Device) bool { return d.Uuid == uuid }); i >= 0 {
			return n.Devices[i]
		}
		return d
	}
	a := deploy(t, "device-fault", 1, 1, "")
	t.Cleanup(func() { gpus(t, "node1", ""); gpus(t, "node2", "") })
	for _, c := range []struct{ name, fault, reason string }{
		{"Xid 错误", `"xid":79`, "Xid 79"},
		{"不可纠正的 ECC 错误", `"ecc":1`, "不可纠正"},
	} {
		m := a.replicas()[0].Members[0]
		uuid := m.Devices[0]
		start := time.Now()
		gpus(t, m.Node, fmt.Sprintf(`,"devices":{"%d":{%s}}`, m.DeviceIndexes[0], c.fault))
		eventually(t, 60*time.Second, c.name+"：副本迁走", func() bool {
			rs := a.replicas()
			return len(rs) == 1 && rs[0].State == api.ReplicaRunning && !slices.Contains(rs[0].Members[0].Devices, uuid)
		})
		if !event(t, "DeviceFaulty", start) {
			t.Errorf("%s：没有故障事件", c.name)
		}
		gpus(t, m.Node, "")
		time.Sleep(15 * time.Second) // 健康检查每 10 秒一次，等节点报告恢复正常
		if d := device(m.Node, uuid); !d.ManualFault || d.Health != api.DeviceFaulty || !strings.Contains(d.HealthReason, c.reason) {
			t.Errorf("%s：应当保留故障标记和原因，等管理员处理：%+v", c.name, d)
		}
		ok(t, "POST", "/nodes/"+m.Node+"/devices/"+uuid+"/actions", api.DeviceAction{Action: "recover"}, nil)
		if d := device(m.Node, uuid); d.ManualFault || d.Health != api.DeviceHealthy {
			t.Errorf("%s：手动恢复没有生效：%+v", c.name, d)
		}
	}
	for _, c := range []struct{ name, fault string }{{"可纠正的 ECC 错误增多", `"eccCorrected":101`}, {"其他降级", `"degraded":"PCIe 降速"`}} {
		r := a.replicas()[0]
		m, start := r.Members[0], time.Now()
		uuid := m.Devices[0]
		gpus(t, m.Node, fmt.Sprintf(`,"devices":{"%d":{%s}}`, m.DeviceIndexes[0], c.fault))
		eventually(t, 30*time.Second, c.name+"：看到降级", func() bool { return device(m.Node, uuid).Health == api.DeviceDegraded })
		eventually(t, 5*time.Second, c.name+"：警告事件", func() bool { return event(t, "DeviceDegraded", start) })
		if now := a.replicas(); len(now) != 1 || now[0].Id != r.Id {
			t.Errorf("%s：降级时副本不应迁走", c.name)
		}
		// 占满其余 7 张卡，再多要一个就只能等待，不会用降级的卡。
		full := &app{t: t, name: "device-full"}
		ok(t, "POST", "/deployments/"+a.name+"/actions", api.DeploymentAction{Action: api.Scale, Replicas: 0}, nil)
		eventually(t, 30*time.Second, "原副本停掉", func() bool { return len(a.replicas()) == 0 })
		ok(t, "POST", "/apply", api.ApplyInput{Yaml: full.yaml(8, 1, "")}, nil)
		eventually(t, 90*time.Second, c.name+"：7 个运行、1 个等待", func() bool {
			run, wait := 0, 0
			for _, r := range full.replicas() {
				switch r.State {
				case api.ReplicaRunning:
					run++
					if slices.Contains(r.Members[0].Devices, uuid) {
						t.Fatalf("%s：新副本放到了降级的卡上", c.name)
					}
				case api.ReplicaWaiting:
					wait++
				}
			}
			return run == 7 && wait == 1
		})
		full.remove()
		gpus(t, m.Node, "")
		eventually(t, 30*time.Second, c.name+"：恢复正常", func() bool { return device(m.Node, uuid).Health == api.DeviceHealthy })
		ok(t, "POST", "/deployments/"+a.name+"/actions", api.DeploymentAction{Action: api.Scale, Replicas: 1}, nil)
		a.running(90 * time.Second)
	}
}

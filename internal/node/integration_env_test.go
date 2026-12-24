// SPDX-License-Identifier: Apache-2.0

//go:build integration

package node

import (
	"bytes"
	"crypto"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	api "github.com/yaibest/yaihub/internal/apiv1"
	"github.com/yaibest/yaihub/internal/pb"
	"github.com/yaibest/yaihub/internal/pki"
	"github.com/yaibest/yaihub/internal/wire"
)

func (n *dindNode) put(path, content string) {
	n.t.Helper()
	if out, err := dockerTry(strings.NewReader(content), "exec", "-i", n.name, "sh", "-c", `mkdir -p "$(dirname "$1")" && cat > "$1"`, "sh", path); err != nil {
		n.t.Fatalf("写 %s：%v %s", path, err, out)
	}
}

func (n *dindNode) cache(id string) (e api.CacheEntry, ok bool) {
	n.cp.mu.Lock()
	defer n.cp.mu.Unlock()
	i := slices.IndexFunc(n.cp.caches, func(e api.CacheEntry) bool { return e.ModelId == id })
	if i < 0 {
		return e, false
	}
	return n.cp.caches[i], true
}

// 盘点：设计 13“节点盘点数据”表的每一类都有值，变化时重新上报。硬件信息来自假的 /sys 和假设备插件。
func TestIntegrationInventory(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.fakeSys()
	n.sh(`S=/var/lib/yaihub/sys; echo 100000 > $S/class/net/eth0/speed; echo 1 > $S/class/net/eth0/device/numa_node; echo '4: ACTIVE' > $S/class/infiniband/mlx5_0/ports/1/state`)
	n.config(map[string]any{"count": 4, "topology": "pcie", "fabricManager": "running", "devices": map[string]any{"3": map[string]any{"mig": []string{"1g.10gb"}}}})
	n.start()
	var inv api.Inventory
	var ds []api.Device
	read := func() {
		n.cp.mu.Lock()
		defer n.cp.mu.Unlock()
		inv, ds = api.Inventory{}, nil
		if err := json.Unmarshal(n.cp.inv.InventoryJson, &inv); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(n.cp.inv.DevicesJson, &ds); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, 30*time.Second, "主机和设备都盘点完", func() bool { read(); return inv.DockerVersion != "" && len(ds) == 5 && len(inv.DeviceLinks) > 0 })
	t.Logf("%+v", inv)
	// ARM 的 /proc/cpuinfo 没有 model name，所以型号不在这里检查。
	for name, ok := range map[string]bool{
		"主机名":            inv.Hostname != "",
		"CPU 架构和核数":      inv.Arch != "" && inv.CpuCores > 0,
		"内存":             inv.MemoryBytes > 1<<30,
		"NUMA 节点":        len(inv.NumaNodes) == 2 && inv.NumaNodes[1].Cpus == "2-3" && inv.NumaNodes[0].MemoryBytes == 1024<<10,
		"磁盘":             inv.Disk.TotalBytes > 0 && inv.Disk.FreeBytes > 0 && inv.Disk.FsType != "",
		"操作系统和内核":        inv.Os != "" && inv.Kernel != "",
		"Docker":         strings.HasPrefix(inv.DockerVersion, "29."),
		"驱动、CUDA、容器工具包":  inv.DriverVersion == "595.45" && inv.MaxCuda == "13.4" && inv.ToolkitVersion == "fake",
		"Fabric Manager": inv.FabricManager == "running",
		"卡与卡的连接方式（同一交换芯片、跨插槽）": slices.ContainsFunc(inv.DeviceLinks, func(l api.DeviceLink) bool { return l.Type == "switch" }) && slices.ContainsFunc(inv.DeviceLinks, func(l api.DeviceLink) bool { return l.Type == "system" }),
	} {
		if !ok {
			t.Errorf("盘点缺少或不对：%s", name)
		}
	}
	if len(inv.Nics) != 1 {
		t.Fatalf("网卡：%+v", inv.Nics)
	}
	if c := inv.Nics[0]; c.Name != "eth0" || len(c.Addresses) == 0 || c.SpeedMbps != 100000 || c.Type != api.Roce || c.RdmaDevice != "mlx5_0" || c.NumaNode != 1 || c.Link != api.LinkUp {
		t.Errorf("网卡：%+v", c)
	}
	d := ds[1]
	if d.Uuid == "" || d.PciAddress != "00000000:02:00.0" || d.Model == "" || d.MemoryBytes != 80<<30 || d.ComputeCapability != "9.0" || d.Vendor != "fake" || d.Health != api.DeviceHealthy {
		t.Errorf("设备：%+v", d)
	}
	if ds[2].NumaNode != 1 || !slices.ContainsFunc(ds, func(d api.Device) bool { return d.MigEnabled }) || !slices.ContainsFunc(ds, func(d api.Device) bool { return d.MigParent != "" }) {
		t.Errorf("NUMA 或 MIG：%+v", ds)
	}
	n.cp.mu.Lock()
	address := n.cp.hellos[0].DataAddress
	n.cp.mu.Unlock()
	if address != n.ip() {
		t.Errorf("数据面地址：%q", address)
	}
	n.sh("echo '1: DOWN' > /var/lib/yaihub/sys/class/infiniband/mlx5_0/ports/1/state")
	n.config(map[string]any{"count": 4, "topology": "pcie", "fabricManager": "failed"})
	eventually(t, 90*time.Second, "变化后重新上报", func() bool {
		read()
		return len(ds) == 4 && inv.FabricManager == "failed" && inv.Nics[0].Link == api.LinkDown
	})
}

// 设备故障：假设备插件注入的每一种都能判断出来，说明原因；故障不影响别的卡，撤掉后恢复。
func TestIntegrationDeviceFaults(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.config(map[string]any{"count": 6})
	n.start()
	n.config(map[string]any{"count": 6, "devices": map[string]any{
		"0": map[string]any{"xid": 79}, "1": map[string]any{"ecc": 2}, "2": map[string]any{"missing": true},
		"3": map[string]any{"eccCorrected": 101}, "4": map[string]any{"degraded": "PCIe 降速"},
	}})
	want := []struct {
		health api.DeviceHealth
		reason string
	}{{api.DeviceFaulty, "Xid 79"}, {api.DeviceFaulty, "不可纠正"}, {api.DeviceFaulty, "检测不到"}, {api.DeviceDegraded, "可纠正"}, {api.DeviceDegraded, "PCIe"}, {api.DeviceHealthy, ""}}
	all := func(ok func(i int, d api.Device) bool) func() bool {
		return func() bool {
			n.cp.mu.Lock()
			defer n.cp.mu.Unlock()
			var ds []api.Device
			_ = json.Unmarshal(n.cp.inv.DevicesJson, &ds)
			for i, d := range ds {
				if !ok(i, d) {
					return false
				}
			}
			return len(ds) == 6
		}
	}
	start := time.Now()
	eventually(t, 15*time.Second, "每种故障都上报", all(func(i int, d api.Device) bool {
		return d.Health == want[i].health && strings.Contains(d.HealthReason, want[i].reason)
	}))
	t.Logf("%s 后全部看到", time.Since(start).Round(100*time.Millisecond))
	n.config(map[string]any{"count": 6})
	eventually(t, 15*time.Second, "恢复", all(func(_ int, d api.Device) bool { return d.Health == api.DeviceHealthy }))
}

// 缓存清理：缓存盘真的写过 85% 才清理，降到 75% 以下就停；使用中、固定、热备的不动。
func TestIntegrationDiskWatermark(t *testing.T) {
	t.Parallel()
	n := startNode(t)
	n.sh("mkdir -p /var/lib/yaihub/models && mount -t tmpfs -o size=200m tmpfs /var/lib/yaihub/models")
	n.sh("mkdir -p /data/m && echo '{}' > /data/m/config.json && dd if=/dev/zero of=/data/m/model.safetensors bs=1M count=25 2>/dev/null")
	n.start()
	ref := func(name string) api.ModelRef {
		return api.ModelRef{Source: api.SourceImported, Id: "a/" + name, Revision: "v1"}
	}
	add := func(name string) string {
		id := wire.ModelID(ref(name))
		if r := n.cp.command(wire.CmdModelImport, wire.ImportArgs{Path: "/data/m", ModelID: id, Ref: ref(name)}, 60*time.Second); !r.Ok {
			t.Fatalf("导入 %s：%s", name, r.Message)
		}
		return id
	}
	used, pinned, standby := add("used"), add("pinned"), add("standby")
	d := n.desired("r1", 0, nil)
	d.SpecJson = toJSON(api.DeploymentSpec{Engine: "fake/v1", Model: ref("used")})
	n.cp.apply(func(m *pb.Manifest) {
		m.Members, m.PinnedModels, m.StandbyModels = []*pb.DesiredMember{d}, []string{pinned}, []string{standby}
		m.Models = []*pb.ModelTask{{ModelId: used, ModelJson: toJSON(ref("used")), Go: true}, {ModelId: standby, ModelJson: toJSON(ref("standby")), Go: true}}
	})
	n.waitState("r1", wire.MemberRunning, 40*time.Second)
	first, second := add("first"), add("second") // 125 MB，63%
	has := func(id string) bool { e, ok := n.cache(id); return ok && e.State == api.CacheComplete }
	time.Sleep(35 * time.Second) // 超过一个清理周期
	if !has(first) || !has(second) {
		t.Fatal("没到高水位就清理了")
	}
	third := add("third")
	fourth := add("fourth") // 175 MB，88%
	eventually(t, 60*time.Second, "清理最久未使用的", func() bool { return !has(first) })
	time.Sleep(3 * time.Second)
	use := n.sh("df -m /var/lib/yaihub/models | tail -1")
	t.Logf("清理后：%s", use)
	for name, id := range map[string]string{"使用中": used, "固定": pinned, "热备": standby, "最近用过": fourth, "较近用过": third} {
		if !has(id) {
			t.Errorf("%s的缓存被清理了（%s）", name, use)
		}
	}
	if has(second) { // 88% → 75% 恰好要删一个多一点
		t.Errorf("没有降到低水位：%s", use)
	}
	if !n.cp.hasEvent("CacheCleaned") {
		t.Error("清理没有产生事件")
	}
}

// 内部镜像仓库：需要登录、用企业 CA。改写后的镜像能拉取，等价命令显示实际地址；凭据不对时连通性检查和诊断都要说清楚。
func TestIntegrationRegistry(t *testing.T) {
	t.Parallel()
	n := startNode(t, "registry:2")
	const host = "127.0.0.1:5443"
	ca, err := pki.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	crt, err := ca.ServerCert([]string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := pki.EncodeKey(crt.PrivateKey.(crypto.Signer))
	if err != nil {
		t.Fatal(err)
	}
	var chain bytes.Buffer
	for _, b := range crt.Certificate {
		_ = pem.Encode(&chain, &pem.Block{Type: "CERTIFICATE", Bytes: b})
	}
	const password = "s3cret-registry"
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	n.put("/reg/tls.crt", chain.String())
	n.put("/reg/tls.key", string(key))
	n.put("/reg/htpasswd", "puller:"+string(hash)+"\n")
	n.put("/etc/docker/certs.d/"+host+"/ca.crt", string(ca.PEM))
	n.sh("docker run -d --name registry --network host -v /reg:/reg:ro -e REGISTRY_HTTP_ADDR=" + host + " -e REGISTRY_HTTP_TLS_CERTIFICATE=/reg/tls.crt -e REGISTRY_HTTP_TLS_KEY=/reg/tls.key -e REGISTRY_AUTH=htpasswd -e REGISTRY_AUTH_HTPASSWD_REALM=corp -e REGISTRY_AUTH_HTPASSWD_PATH=/reg/htpasswd registry:2")
	eventually(t, 20*time.Second, "推送镜像到内部仓库", func() bool {
		_, err := n.try("echo " + password + " | docker login -u puller --password-stdin " + host + " && docker tag " + engineImage + " " + host + "/mirror/acme/engine:v1 && docker push -q " + host + "/mirror/acme/engine:v1")
		return err == nil
	})
	n.sh("docker logout " + host + " && docker rmi " + host + "/mirror/acme/engine:v1")
	n.model()

	set := api.EnvSettings{CaSecret: "ca", ImageRewrites: []api.ImageRewrite{{From: "docker.io", To: host + "/mirror"}}}
	secret := func(pass string) map[string]*pb.SecretValue {
		return map[string]*pb.SecretValue{"ca": {Type: string(api.SecretCA), Value: string(ca.PEM)}, "reg": {Type: string(api.SecretRegistry), Registry: host, Username: "puller", Value: pass}}
	}
	n.cp.manifest.SettingsJson, n.cp.manifest.Secrets = toJSON(set), secret("wrong-password")
	n.start()
	check := func() api.CheckResult {
		t.Helper()
		r := n.cp.command(wire.CmdConnectivity, struct{}{}, 100*time.Second)
		var cs []api.CheckResult
		if err := json.Unmarshal(r.DataJson, &cs); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(cs, func(c api.CheckResult) bool { return c.Name == "镜像仓库" && c.Target == host })
		if i < 0 {
			t.Fatalf("没有检查内部仓库：%s", r.DataJson)
		}
		return cs[i]
	}
	if c := check(); c.Ok || !strings.Contains(c.Message, "凭据无效") || strings.Contains(c.Message, "wrong-password") {
		t.Errorf("凭据不对时：%+v", c)
	}
	d := n.desired("r1", 0, nil)
	d.Image, d.SettingsJson = "acme/engine:v1", toJSON(set)
	n.cp.apply(members(d))
	eventually(t, 60*time.Second, "说明拉不下来的原因", func() bool {
		m := n.cp.member("r1")
		return m != nil && len(m.DiagnosisJson) > 0
	})
	t.Logf("凭据不对时的诊断：%s", n.cp.member("r1").DiagnosisJson)
	n.cp.apply(func(m *pb.Manifest) { m.Members, m.Secrets = nil, secret(password) })
	if c := check(); !c.Ok || !strings.Contains(c.Message, "凭据有效") {
		t.Errorf("凭据正确时：%+v", c)
	}
	d.ReplicaId = "r2"
	n.cp.apply(members(d))
	s := n.waitState("r2", wire.MemberRunning, 90*time.Second)
	if !strings.Contains(s.Command, host+"/mirror/acme/engine:v1") {
		t.Errorf("等价命令没有显示实际地址：%s", s.Command)
	}
	if strings.Contains(s.Command, password) || strings.Contains(n.sh("docker logs agent 2>&1"), password) {
		t.Error("凭据泄漏")
	}
}

// 离线导入到共享目录：一台节点写入，另一台不用再导入就能启动。
func TestIntegrationSharedImport(t *testing.T) {
	t.Parallel()
	g := newGroup(t, 2, func(n *dindNode) { n.sh("mkdir -p /mnt/share") })
	a, b := g.nodes[0], g.nodes[1]
	ref := api.ModelRef{Source: api.SourceImported, Id: "my/shared", Revision: "v1"}
	id := wire.ModelID(ref)
	imp := func(dir string) *pb.CommandResult {
		return a.cp.command(wire.CmdModelImport, wire.ImportArgs{Path: "/data/tiny", ModelID: id, Ref: ref, SharedDir: dir}, 60*time.Second)
	}
	if r := imp("/mnt/share"); r.Ok || !strings.Contains(r.Message, "共享目录") {
		t.Fatalf("没有设置的目录不能写：%v", r)
	}
	set := toJSON(api.EnvSettings{SharedDirs: []string{"/mnt/share"}})
	for _, n := range g.nodes {
		n.cp.apply(func(m *pb.Manifest) { m.SettingsJson = set })
	}
	eventually(t, 10*time.Second, "设置生效", func() bool { return a.cp.appliedVersion() == a.cp.manifest.Version })
	if r := imp("/mnt/share"); !r.Ok {
		t.Fatal(r.Message)
	}
	if out := a.sh("find /var/lib/yaihub/models -name model.safetensors"); out != "" {
		t.Errorf("本地又存了一份：%s", out)
	}
	if e, ok := a.cache(id); !ok || e.State != api.CacheComplete {
		eventually(t, 10*time.Second, "写入的节点上报可用", func() bool { e, ok := a.cache(id); return ok && e.State == api.CacheComplete })
	}
	// 两台 dind 之间没有真正的共享存储，用复制代替 NFS。
	if out, err := func() (string, error) {
		tar, err := dockerTry(nil, "exec", a.name, "sh", "-c", "tar c -C /mnt/share . | base64")
		if err != nil {
			return tar, err
		}
		return dockerTry(strings.NewReader(tar), "exec", "-i", b.name, "sh", "-c", "base64 -d | tar x -C /mnt/share")
	}(); err != nil {
		t.Fatal(out)
	}
	d := b.desired("r1", 0, nil)
	d.SpecJson, d.SettingsJson = toJSON(api.DeploymentSpec{Engine: "fake/v1", Model: ref}), set
	b.cp.apply(members(d))
	b.waitState("r1", wire.MemberRunning, 40*time.Second)
	if got := b.inspect(b.only("r1"), `{{range .Mounts}}{{.Source}}:{{.RW}} {{end}}`); !strings.Contains(got, "/mnt/share/") || strings.Contains(got, ":true") {
		t.Errorf("应当只读挂载共享目录：%s", got)
	}
}

// 热备和适配器都走真实下载：没有副本的节点也把模型备好；副本等适配器下载完才启动。需要完整镜像。
func TestIntegrationStandbyAndAdapter(t *testing.T) {
	t.Parallel()
	h := newSlowHub(t, 4<<20, 4<<20)
	h.files["adapter_config.json"] = []byte("{}")
	n := startNode(t, fullImage)
	n.useFullImage()
	n.model()
	set := toJSON(api.EnvSettings{Huggingface: api.ModelSourceSettings{Endpoint: fmt.Sprintf("http://host.docker.internal:%d", h.port)}})
	n.cp.manifest.SettingsJson = set
	n.start()
	ref := func(name string) api.ModelRef {
		return api.ModelRef{Source: api.SourceHuggingFace, Id: "o/" + name, Revision: strings.Repeat("a", 40)}
	}
	standby, lora := wire.ModelID(ref("standby")), wire.ModelID(ref("lora"))
	n.cp.apply(func(m *pb.Manifest) {
		m.Models = []*pb.ModelTask{{ModelId: standby, ModelJson: toJSON(ref("standby")), SettingsJson: set, Go: true}}
		m.StandbyModels = []string{standby}
	})
	eventually(t, 60*time.Second, "热备下载完成", func() bool { e, ok := n.cache(standby); return ok && e.State == api.CacheComplete })
	if e, _ := n.cache(standby); e.Use != "standby" {
		t.Errorf("应标为热备：%+v", e)
	}
	d := n.desired("r1", 0, nil)
	d.SettingsJson = set
	d.SpecJson = toJSON(api.DeploymentSpec{Engine: "fake/v1", Model: api.ModelRef{Source: api.SourceLocal, Id: "/data/tiny"}, Adapters: []api.Adapter{{Name: "zh", Model: ref("lora")}}})
	n.cp.apply(func(m *pb.Manifest) {
		m.Members = []*pb.DesiredMember{d}
		m.Models = append(m.Models, &pb.ModelTask{ModelId: lora, ModelJson: toJSON(ref("lora")), SettingsJson: set, Go: true})
	})
	s := n.waitState("r1", wire.MemberRunning, 60*time.Second)
	// 缓存状态定期上报，可能还是旧的，所以比较时间：先下载完，再创建容器。
	created, err := time.Parse(time.RFC3339Nano, n.inspect(n.only("r1"), "{{.Created}}"))
	if err != nil {
		t.Fatal(err)
	}
	var done int64
	eventually(t, 10*time.Second, "适配器下载完成的事件", func() bool {
		n.cp.mu.Lock()
		defer n.cp.mu.Unlock()
		for _, e := range n.cp.events {
			if e.Reason == "ModelReady" && e.Object == "model/o/lora" {
				done = e.UnixMs
			}
		}
		return done != 0
	})
	if created.UnixMilli() < done {
		t.Errorf("适配器没有缓存完就启动了：%d 下载完，%d 创建容器", done, created.UnixMilli())
	}
	models := n.sh(fmt.Sprintf("wget -q -O - --header 'Authorization: Bearer %s' http://%s:%d/v1/models", s.EngineKey, s.Address, s.Port))
	if !strings.Contains(models, `"zh"`) {
		t.Errorf("引擎没有加载下载的适配器：%s", models)
	}
}

// 跨节点副本卡死：0 号成员报告卡死，两个成员都不自己停；控制面开始新一代后整组换新。
func TestIntegrationGroupStall(t *testing.T) {
	t.Parallel()
	g := newGroup(t, 2, func(*dindNode) {})
	a, b := g.nodes[0], g.nodes[1]
	g.apply(func(*pb.DesiredMember) {})
	g.launch()
	head, rest := a.only("big"), b.only("big")
	s := a.cp.member("big")
	a.sh("docker kill -s USR1 " + head)
	a.sh(fmt.Sprintf(`(wget -q -T 150 -O /dev/null --header 'Authorization: Bearer %s' --header 'Content-Type: application/json' --post-data '{"model":"chat","prompt":"hi","max_tokens":5}' http://%s:%d/v1/completions >/dev/null 2>&1 &)`, s.EngineKey, s.Address, s.Port))
	g.wait(0, wire.MemberStalled, 90*time.Second)
	if a.only("big") != head || b.only("big") != rest || b.cp.member("big").State != wire.MemberRunning {
		t.Fatal("节点代理不应自己停掉卡死的成员")
	}
	g.next(25616)
	g.launch()
	if a.only("big") == head || b.only("big") == rest {
		t.Error("整组重启后应当都是新容器")
	}
}

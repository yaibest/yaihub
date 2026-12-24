// SPDX-License-Identifier: Apache-2.0

package plugin_test

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/yaibest/yaihub/internal/plugin"
)

func TestNCCLEnv(t *testing.T) {
	gid := 3
	for name, c := range map[string]struct {
		in   *plugin.Comm
		want map[string]string
	}{
		"单节点":      {nil, nil},
		"以太网":      {&plugin.Comm{Interface: "bond0"}, map[string]string{"NCCL_SOCKET_IFNAME": "=bond0", "GLOO_SOCKET_IFNAME": "bond0", "NCCL_IB_DISABLE": "1"}},
		"自动选 RDMA": {&plugin.Comm{Interface: "eth0", RDMA: true}, map[string]string{"NCCL_SOCKET_IFNAME": "=eth0", "GLOO_SOCKET_IFNAME": "eth0", "NCCL_IB_DISABLE": "0"}},
		"指定 RDMA": {&plugin.Comm{Interface: "eth0", RDMA: true, RDMADevices: []string{"mlx5_0", "mlx5_1:1"}, GIDIndex: &gid},
			map[string]string{"NCCL_SOCKET_IFNAME": "=eth0", "GLOO_SOCKET_IFNAME": "eth0", "NCCL_IB_DISABLE": "0", "NCCL_IB_HCA": "=mlx5_0,mlx5_1:1", "NCCL_IB_GID_INDEX": "3"}},
	} {
		if got := plugin.NCCLEnv(c.in); !maps.Equal(got, c.want) {
			t.Errorf("%s：%v", name, got)
		}
	}
}

func TestRDMAFiles(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOST_SYS", root)
	if _, err := plugin.RDMAFiles(nil); err == nil {
		t.Error("没有 RDMA 设备应当报错")
	}
	for dir, dev := range map[string]string{"uverbs0": "mlx5_0", "uverbs1": "mlx5_1"} {
		p := filepath.Join(root, "class/infiniband_verbs", dir)
		if err := os.MkdirAll(p, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "ibdev"), []byte(dev+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if fs, err := plugin.RDMAFiles(nil); err != nil || len(fs) != 2 {
		t.Errorf("%v %v", fs, err)
	}
	if err := os.MkdirAll(filepath.Join(root, "class/misc/rdma_cm"), 0o750); err != nil {
		t.Fatal(err)
	}
	fs, err := plugin.RDMAFiles([]string{"mlx5_1:1"})
	if err != nil || len(fs) != 2 || fs[0].Host != "/dev/infiniband/rdma_cm" || fs[1].Host != "/dev/infiniband/uverbs1" {
		t.Errorf("%v %v", fs, err)
	}
	if _, err := plugin.RDMAFiles([]string{"mlx5_9"}); err == nil {
		t.Error("不存在的设备应当报错")
	}
}

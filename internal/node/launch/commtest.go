// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"
)

// CmdCommTest 是多机通信测试的指令，参数是 CommTestArgs，结果是 []CheckResult。
// 控制面把同一次测试的指令同时发给每个节点；只有 0 号节点的结果有内容，其他节点成功时返回空列表。
const CmdCommTest = "comm_test"

// CommTestName 是结果里这一项的名字。
const CommTestName = "多机通信"

// CommMount 是多机通信测试的文件在容器里的目录。
const CommMount = "/yaihub/comm"

// CommTestArgs 是发给一个节点的参数。里面有一次性的私钥，不要写进日志或数据库。
type CommTestArgs struct {
	Rank int `json:"rank"`
	// Hosts 是全部节点的数据面地址，按编号排列。
	Hosts   []string `json:"hosts"`
	Port    int      `json:"port"` // 在分布式端口区间内
	Devices []string `json:"devices"`
	Key     string   `json:"key"`    // OpenSSH 格式的私钥，只用于这一次测试
	Public  string   `json:"public"` // 对应的公钥
}

// CommTestNode 是参加测试的一个节点。
type CommTestNode struct {
	Address string
	Devices []string // 参加测试的加速卡
}

// PlanCommTest 生成每个节点的参数，顺序与 nodes 相同。每个节点用同样多的卡，取最少的那个。
// port 要在所有节点上空闲，并且落在分布式端口区间内。
func PlanCommTest(nodes []CommTestNode, port int) ([]CommTestArgs, error) {
	if len(nodes) < 2 {
		return nil, errors.New("多机通信测试至少需要两个节点")
	}
	n := len(nodes[0].Devices)
	var hosts []string
	for _, x := range nodes {
		n = min(n, len(x.Devices))
		if x.Address == "" || slices.Contains(hosts, x.Address) {
			return nil, fmt.Errorf("节点的数据面地址为空或重复：%q", x.Address)
		}
		hosts = append(hosts, x.Address)
	}
	if n == 0 {
		return nil, errors.New("有节点没有可用的加速卡")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	b, err := ssh.MarshalPrivateKey(priv, "yaihub-comm-test")
	if err != nil {
		return nil, err
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, err
	}
	var out []CommTestArgs
	for i, x := range nodes {
		out = append(out, CommTestArgs{Rank: i, Hosts: hosts, Port: port, Devices: slices.Clone(x.Devices[:n]), Key: string(pem.EncodeToMemory(b)), Public: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))})
	}
	return out, nil
}

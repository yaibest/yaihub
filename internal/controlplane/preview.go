// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"github.com/yaibest/yaihub/internal/node/launch"
	"github.com/yaibest/yaihub/internal/pb"
)

// previewCommand 渲染预计在某台节点上执行的等价命令和派生镜像的构建文件。
// 与节点代理用的是同一段渲染代码，所以看到的就是会执行的；只有端口、密钥和加速卡写法是示例值。
func (s *Server) previewCommand(rev *Revision, n *Node, devices []*Device, size int) (command, dockerfile string, err error) {
	env, _ := s.effective(n, &rev.Spec)
	m := &pb.DesiredMember{Deployment: rev.Deployment, Revision: int32(rev.Number), ReplicaId: "preview", ReplicaIndex: 1, Size: int32(size), Image: rev.Image, Start: true} //nolint:gosec // 修订号很小
	if m.Image == "" {
		m.Image = rev.Engine.Image
	}
	var memory []int64
	for _, d := range devices {
		m.Devices = append(m.Devices, d.UUID)
		memory = append(memory, d.Info.MemoryBytes)
	}
	if len(memory) == 0 && len(n.Devices) > 0 { // 暂时放不下时，用这台节点的卡估算
		memory = append(memory, n.Devices[0].Info.MemoryBytes)
	}
	return launch.Preview(m, &rev.Spec, &rev.Engine, &env, n.address(), memory...)
}

// SPDX-License-Identifier: Apache-2.0

package bench

import api "github.com/yaibest/yaihub/internal/apiv1"

// 控制面发给节点代理的指令。
const (
	Cmd     = "benchmark"      // 参数 Args：准备或运行一档，结果是 Result；Prepare 时只有 Target
	CmdStop = "benchmark_stop" // 参数 StopArgs：停掉这次压测正在运行的容器
)

// Args 是一次运行。每一档负载一条指令。
type Args struct {
	ID      string        `json:"id"`                // 压测标识
	Prepare bool          `json:"prepare,omitempty"` // 只检查网关、拉镜像、下载 tokenizer
	Targets []string      `json:"targets,omitempty"` // Prepare 时用：网关可能的地址，按优先顺序
	Job     Job           `json:"job"`
	Model   *api.ModelRef `json:"model,omitempty"` // tokenizer 的来源；空表示不需要
}

// StopArgs 指定一次压测。
type StopArgs struct {
	ID string `json:"id"`
}

# yaihub 设计文档

状态：**草案 v0.2**（2026-12-23）。已经过一次设计审查（[12](12-design-review.md)），审查结论和阶段调整已落实到各文档。

背景调研见 [research/platform-research.html](../../research/platform-research.html)。核心名词以根目录的 [CONTEXT.md](../../CONTEXT.md) 为准；难以回头的决定记在 [docs/adr](../adr/)。执行顺序和完成标准见 [执行计划](../plan/README.md)。

## 文档列表

| 文件 | 内容 |
|---|---|
| [01-product.md](01-product.md) | 定位、目标用户、设计原则、易用性和规模指标、分阶段范围（0、1a、1b、2、3） |
| [02-architecture.md](02-architecture.md) | 组件、容器清单与部署形态、状态同步、关键流程、故障处理、网络、安全、可观测 |
| [03-engines.md](03-engines.md) | 引擎版本格式（并行布局、跨节点、硬件兼容性）、派生镜像、内置引擎、失败诊断 |
| [04-scheduling.md](04-scheduling.md) | 资源模型、放置、端口、滚动更新、故障后重新调度、跨节点副本 |
| [05-gateway.md](05-gateway.md) | 网关进程与快照、接口白名单、负载均衡、超时、鉴权、限流、用量 |
| [06-audio.md](06-audio.md) | 语音识别、语音合成和实时语音会话 |
| [07-api.md](07-api.md) | 推理接口、管理接口、声明式 YAML、命令行 |
| [08-console.md](08-console.md) | 控制台页面和关键交互，附 [页面样板](prototype/console.shadcn.html) |
| [09-phase0-evaluation.md](09-phase0-evaluation.md) | 第 0 阶段：GPUStack 与 Xinference 实测清单和记录表 |
| [10-visual-design.md](10-visual-design.md) | 视觉规范（夜航·黑白）；变量文件 [tokens/tokens.css](tokens/tokens.css) |
| [11-benchmark-capacity.md](11-benchmark-capacity.md) | 压测与容量：业界方案、容量档案、线上余量、扩容建议 |
| [12-design-review.md](12-design-review.md) | 设计审查：遗漏点、企业级多卡部署差距、阶段调整（已采纳） |
| [13-node-agent.md](13-node-agent.md) | 节点侧：节点代理、生命周期、网络、环境配置、模型获取与缓存、启动、监控、节点操作 |
| [14-agent-runtime.md](14-agent-runtime.md) | 节点代理用 Go 加设备插件；镜像内置 Python 环境供下载器和插件调用；额外依赖用派生镜像 |
| [15-easy-deploy.md](15-easy-deploy.md) | 省事的部署：模型广场、推荐配置、参数表单和预设、复制部署、自动调优 |
| [16-modalities.md](16-modalities.md) | 图片、视频和语音模型：图片地址检查、看图对话、生成图片和视频 |

建议阅读顺序：01 → 02 → 页面原型 → 其余按需。

## 已决定

| 主题 | 决定 | 记录在 |
|---|---|---|
| 首页布局与视觉风格 | 方案 A；夜航·黑白，浅色和深色 | 08、10 |
| 阶段划分 | 0 → 1a 内网试用 → 1b 企业可用 → 2 旗舰模型与多租户 → 3 规模化 | 01 |
| 副本 | 由一个或多个成员组成，可跨节点；第 1 阶段只实现单成员，数据模型按多成员设计 | ADR 0005 |
| 节点代理 | Go 主进程加设备插件 | ADR 0004 |
| 下载器 | 节点代理镜像内置 Python 环境，Go 主进程作为子进程调用 | 14、ADR 0004 |
| 额外依赖 | 派生镜像，版本号必须写明；不在主机上建虚拟环境 | 14 |
| 模型来源 | 由用户选择；不内置模型仓库；局域网分发后续再定 | 13 |
| 默认 SLO | 对话：首 token p95 ≤ 800 ms、token 间隔 p95 ≤ 60 ms；语音和向量的阈值暂定 | 11 |
| 多租户 | 1b 阶段有角色和审计；第 2 阶段有项目和配额 | 01 |
| Docker socket | 接受，安装文档写明它等同于 root 权限 | 02 |
| 调用方填的名字 | 叫“服务”（Service），不叫路由或模型名 | CONTEXT.md |
| 项目名 | yaihub | 01 |
| 许可证 | Apache-2.0 | 01 |

## 仍需你决定

1. **规模指标的数字。** 01 号文档里的是初定值，第 0 阶段实测后修正。

## 待技术验证

第 0 阶段的七项已有结论，见 [docs/spikes](../spikes/)。下面是还没验证的：

| 项目 | 为什么要验证 | 什么时候做 |
|---|---|---|
| openGauss 是否支持 LISTEN/NOTIFY | 不支持时需要轮询兜底 | 第 2 阶段前 |
| 各引擎实时语音接口怎么选模型 | 网关要从 WebSocket 握手中识别服务名 | 第 2 阶段前 |
| 显存预算对各引擎是否生效 | vLLM 有 `--gpu-memory-utilization`，其他引擎不一定有对应参数 | 第 2 阶段前 |
| 克隆音色在多副本间是否一致 | 决定音色要不要由平台统一分发 | 第 2 阶段前 |
| 各引擎跨节点时哪些成员对外服务 | 不同引擎、不同并行方式不一样 | 第 2 阶段前 |

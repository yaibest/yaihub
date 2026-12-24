# 第 2 阶段：旗舰模型与多租户

目标：能部署一台机器放不下的模型；多个团队能共用一个集群。范围和顺序来自 [phase-2-3.md](phase-2-3.md)，本文把它细化成任务。

**本文待项目负责人确认。** 按“先实现、后确认”的要求，代码已先行推进；要改的地方见 [pending-decisions.md](pending-decisions.md)。

## 开始条件

- G1b 已通过。
- 有两台带高速网卡的 NVIDIA 机器，用于第 1 组的真机验收。

## 任务

“设计”一列指向必须遵守的设计文档。每个任务另外要满足 [完成定义](engineering.md#完成定义)。标“真机”的完成标准，没有硬件时不能算完成。

### A 跨节点副本

| 编号 | 任务 | 依赖 | 完成标准 | 设计 | 状态 |
|---|---|---|---|---|---|
| 2-A1 | 整组调度 | G1b | 一台放不下时，按 `pp`、`dp` 拆成多个成员，每个成员的卡数相同；全部成员放得下才放，否则写明缺什么；引擎版本没有 `multi_node` 时说明不支持；表驱动测试 | [04](../design/04-scheduling.md#跨节点副本) | 完成 |
| 2-A2 | 两步启动 | A1 | 所有成员“已准备”后才启动，0 号先起；`multi_node` 参数写进等价命令；由 `serve_from` 的成员对外服务 | [13](../design/13-node-agent.md#跨节点副本的启动) | 完成 |
| 2-A3 | 整组重启 | A2 | 任一成员启动失败、退出、卡死、所在节点失联，整组停止后重来；用假引擎在两个节点上验证 | [13](../design/13-node-agent.md#跨节点副本的启动)、[ADR 0005](../adr/0005-replica-members.md) | 完成 |
| 2-A4 | 多机通信配置 | A2 | 节点可以指定通信网卡和 RDMA 配置；成员之间的分布式端口互相放行、对外关闭；NCCL 环境变量由节点配置生成 | [13](../design/13-node-agent.md#3-网络) | 进行中 |
| 2-A5 | NUMA 绑核、故障域分散 | A1 | 副本绑定到所用卡所在的 NUMA 节点；可以按节点标签（机架、机房）分散副本，同一副本的成员尽量在同一个域里 | [04](../design/04-scheduling.md#放置) | 进行中 |
| 2-A6 | 大副本不饿死 | A1 | 部署有优先级；等待中的大副本可以预留正在释放的卡，小副本不能插队占用；预留有时限 | [12](../design/12-design-review.md#三第-2-阶段补的) | 完成 |
| 2-A7 | 多机通信验收与真机验收 | A4 | 真机：nccl-tests 多机带宽写进节点基线；U9 达标 | [13](../design/13-node-agent.md#验收可选加入生产资源池前建议必跑) | 进行中 |

### B 多租户

| 编号 | 任务 | 依赖 | 完成标准 | 设计 | 状态 |
|---|---|---|---|---|---|
| 2-B1 | OIDC 和 LDAP 登录 | G1b | 用标准的 OIDC 授权码加 PKCE 登录；LDAP 用绑定校验；用户组映射到角色和项目；本地管理员始终可以登录 | [07](../design/07-api.md) | 完成。OIDC（授权码、PKCE、state、nonce、一次性代码）：`TestOidcLogin`、命令行 `TestSSOLogin`；LDAP 绑定、空密码、过滤器转义、StartTLS：`TestLdapLogin`；用户组映射：`TestMapGroups` 和前两个测试；目录停掉时本地管理员仍能登录：`TestLdapLogin`；控制台：`phase2.test.tsx`。都是进程内的假身份系统，没有接过真实的 |
| 2-B2 | 项目与卡数配额 | G1b | 部署、服务、API 密钥、凭据属于项目；成员只能看到自己项目的对象；超过卡数配额的副本等待，并说明原因 | [12](../design/12-design-review.md#三第-2-阶段补的) | 完成。归属、隔离、移动：`TestProjectScope`、`TestEventStreamScope`；配额和等待原因：`TestQuotaWaits`、`TestQuotaRollingUpdate`、`TestQuotaSharedCard`、`TestQuotaLetsReplacementThrough`、`TestQuotaAndPoolsInCluster`；升级后归入 `default`：`TestMigrateFromPhase1` |
| 2-B3 | 资源池 | G1b | 节点属于一个资源池；项目可以限定使用哪些资源池；配置多一层“资源池”；池可以有自己的网关 | [13](../design/13-node-agent.md#4-环境配置) | 完成。节点归属和项目限定：`TestPoolLimitsNodes`、`TestQuotaAndPoolsInCluster`；配置多一层并显示来源：`TestQuotaAndPoolsInCluster`；池自己的网关：`TestPoolGateway`（真实网关代码，进程内运行） |
| 2-B4 | 限流 | B2 | 按每分钟请求数、每分钟 token 数、会话数限流，可以设在密钥和项目上；两个网关实例共享计数，误差不超过 10%；控制面停掉时按本地份额继续限流 | [05](../design/05-gateway.md#限流) | 完成。两个网关实测：每分钟 200 个请求放行 200–205，4,000 token 用掉 4,128–4,224；小上限 10 和会话上限 4 都不超；断开控制面后各放行一半（`TestSharedLimits`、`TestLimits*`）。未验证：token 上限在很高并发、很长输出时的误差 |
| 2-B5 | 告警推送与日志外送 | G1b | 事件可以推到企业微信、钉钉、飞书、邮件；事件和审计日志可以外送到 Loki、OTLP、syslog；失败会重试 | [02](../design/02-architecture.md#可观测) | 部分完成。消息格式：`TestRobotMessages`、`TestComposeIsBounded`；邮件：`TestSendMail`；失败重试：`TestChannelsDeliverAndRetry`；Loki、OTLP、syslog 断开后续传：`TestLogSinks`、`TestSyslogTLSAndFailure`。对方都是测试里的假服务；没有往真实的企业微信、钉钉、飞书群和 Loki 发过 |

### C 语音

| 编号 | 任务 | 依赖 | 完成标准 | 设计 | 状态 |
|---|---|---|---|---|---|
| 2-C1 | 共享一张卡 | G1b | 填显存预算即可；同卡预算之和不超过 95%；同卡副本依次启动；实际显存超出预算时告警；引擎不支持限制显存时要确认 | [04](../design/04-scheduling.md#共享一张卡) | 完成 |
| 2-C2 | 实时语音会话 | G1b | 按会话数选副本；部署可以设每副本会话上限，满了立即拒绝；滚动更新时已有会话不断，到时限先发关闭通知 | [06](../design/06-audio.md#会话第-2-阶段) | 完成。`TestSessionBalanceAndLimit`、`TestSessionsSurviveRollout`、`TestDrainSessions`。用的是假引擎；真实语音模型见 2-C5 |
| 2-C3 | 短期令牌 | C2 | 用 API 密钥换几分钟内有效的令牌，放进 WebSocket 地址；过期、篡改、换服务都被拒绝 | [05](../design/05-gateway.md#鉴权) | 完成。`TestClientSecrets`：过期、篡改、换服务、密钥停用都被拒绝；日志里没有查询串 |
| 2-C4 | 音色 | G1b | 上传、查看、删除音色；加密保存；网关按需注册到副本，副本重启后自动补上；记录谁上传、谁使用 | [06](../design/06-audio.md#音色) | 部分完成。`TestVoiceLifecycle`、`TestVoices`、`internal/objstore` 测试；S3 用 MinIO 测过。用的是假引擎，真实 vLLM-Omni 没有注册过音色 |
| 2-C5 | 真机验收 | C1–C4 | 真机：U7 达标；真实语音模型滚动更新时会话不断 | [06](../design/06-audio.md) | 搁置 |

### D 容量

| 编号 | 任务 | 依赖 | 完成标准 | 设计 | 状态 |
|---|---|---|---|---|---|
| 2-D1 | 压测任务 | G1b | 固定并发、固定请求率、自动找上限三种模式；合成负载和线上流量形状；每档给出 11 号文档表里的各列；可以取消；被测副本先从转发里摘出 | [11](../design/11-benchmark-capacity.md#1-压测任务第-2-阶段) | 完成 |
| 2-D2 | 容量档案与瓶颈判断 | D1 | 压测通过后生成档案；键变化时标为过期；给出瓶颈判断 | [11](../design/11-benchmark-capacity.md#2-容量档案第-2-阶段) | 完成 |
| 2-D3 | 余量与扩容建议 | D2 | 部署显示余量；给出需要几个副本、放在哪里 | [11](../design/11-benchmark-capacity.md#3-线上余量第-2-阶段主要差异点) | 完成 |
| 2-D4 | 按负载选副本 | G1b | 按排队数和待处理 token 数选副本；用假引擎证明长短请求混合时，P95 首 token 延迟优于轮询 | [05](../design/05-gateway.md#选副本) | 完成。`TestLeastLoadBeatsRoundRobin`（假引擎）：3% 长请求时 P95 首 token 由 342 降到 7.4 毫秒；另四种比例也都更好 |

### E 控制面高可用

| 编号 | 任务 | 依赖 | 完成标准 | 设计 | 状态 |
|---|---|---|---|---|---|
| 2-E1 | 选主与防脑裂 | G1b | 用 PostgreSQL 建议锁选主；下发的清单带防脑裂令牌，节点和网关拒绝旧主的指令；所有实例都能提供管理接口；停掉主实例 30 秒内接管 | [02](../design/02-architecture.md#控制面重启或切换) | 完成 |
| 2-E2 | 参考部署 | E1 | PostgreSQL 高可用的参考部署和切换演练步骤；音色支持 S3 兼容存储 | [02](../design/02-architecture.md#控制面重启或切换) | 进行中 |

### F Agent 生态

| 编号 | 任务 | 依赖 | 完成标准 | 设计 | 状态 |
|---|---|---|---|---|---|
| 2-F1 | Responses 与 Messages 接口 | G1b | 两个接口经网关可用，统计用量；带 `previous_response_id` 的请求回到原来的副本 | [05](../design/05-gateway.md#识别服务名)、[07](../design/07-api.md) | 部分完成。`TestResponsesSticky`、`TestMessages`、`TestCacheUsageAndSchemaUsage`，兼容测试。用的是假引擎；真实引擎的 Responses 历史没有测过 |
| 2-F2 | 模型配方 | G1b | 按模型推荐工具调用和推理解析参数，只预填、不拦截；配方是 `catalog/` 里的数据 | [12](../design/12-design-review.md#三第-2-阶段补的) | 完成 |
| 2-F3 | LoRA | G1b | 一个部署加载多个适配器，每个适配器可以作为服务的目标 | [12](../design/12-design-review.md#三第-2-阶段补的) | 部分完成。`TestLoRA`、`TestAdapters`：每个适配器可单独作为目标。用的是假引擎；没有在真实引擎上加载过适配器 |
| 2-F4 | 兼容测试 | F1 | OpenAI Agents SDK、Claude Code、Dify 各有一个可重复执行的测试 | [12](../design/12-design-review.md#三第-2-阶段补的) | 部分完成。`test/compat`：Agents SDK 0.29.0 和 Claude Code 2.1.355 通过；Dify 只测了官方插件 0.0.93 的模型代码，没有跑整套 Dify |

### G 其他

| 编号 | 任务 | 依赖 | 完成标准 | 设计 | 状态 |
|---|---|---|---|---|---|
| 2-G1 | MIG | G1b | 切片识别为设备，只能给单卡副本用；真机验证 | [04](../design/04-scheduling.md#资源模型) | 进行中 |
| 2-G2 | 冷启动优化 | G1b | 故障迁移要用的缓存不被清理；可以配置温备副本 | [12](../design/12-design-review.md#三第-2-阶段补的) | 完成 |
| 2-G3 | 节点代理灰度升级 | G1b | 选一批节点先升级，确认后再升级其余；失败时停下 | [13](../design/13-node-agent.md#自身升级) | 完成 |
| 2-G4 | arm64 与国产操作系统 | G1b | 两种架构的镜像；在麒麟、统信、openEuler 上通过接入前检查和冒烟测试 | [12](../design/12-design-review.md#三第-2-阶段补的) | 进行中 |

## G2 关口

| 条件 | 证据 | 结果 |
|---|---|---|
| U9 达标 | 2-A7 | |
| 两个项目共用集群时，配额和限流互不影响 | 2-B2、2-B4 的端到端测试 | |
| U7 达标；滚动升级时语音会话不断 | 2-C5 | |
| 多副本 P95 首 token 延迟优于轮询 | 2-D4 | |
| 停掉主控制面 30 秒内备用接管 | 2-E1 的故障注入 | |
| 兼容测试全部通过 | 2-F4 | |
| G1b 的条件仍然成立 | 回归 | |
| 项目负责人确认 | | |

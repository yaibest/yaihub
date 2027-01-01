# 验证记录

每个任务的完成标准是怎么验证的，还差什么。任务定义见各阶段文件。

**除了写明“真机”的，验证都在没有显卡的环境里做：假引擎、假设备插件、用容器模拟的节点。** 状态的含义：

- **完成**：完成标准逐条验证过。
- **进行中**：代码已写完，还有标准没验证，多数是要真机。
- **搁置**：没有条件做。

## 规模测试

200 个节点、1,600 张卡、1,000 个副本，全部模拟，与其他任务共用一台机器（`YAIHUB_SCALE=large`，`TestScale`）：

| 项目 | P50 | P99 | 上限 |
|---|---|---|---|
| `GET /deployments` | 28 毫秒 | 77 毫秒 | 300 毫秒 |
| `GET /nodes` | 25 毫秒 | 70 毫秒 | 300 毫秒 |
| `GET /overview` | 36 毫秒 | 129 毫秒 | 300 毫秒 |
| 一轮调和 | 159 毫秒 | 523 毫秒 | — |

## 第 0 阶段

| 编号 | 状态 | 怎么验证的 | 还差什么 |
|---|---|---|---|
| 0-01 | 搁置 | — | 需要 NVIDIA 机器 |
| 0-02 | 搁置 | — | 同上 |
| 0-03 | 搁置 | — | 同上 |
| 0-04 | 搁置 | — | 依赖 0-02、0-03 |
| S-01 | 进行中 | 逐项核对 go-nvml API，支持表见 `s01-go-nvml.md`；用官方模拟库测盘点、拓扑、健康、Xid、MIG；三台 GeForce 真机上与 `nvidia-smi` 一致 | 真实发生的 Xid；数据中心卡的 ECC、NVLink、MIG |
| S-02 | 进行中 | Docker 25.0.5、27.5.1、28.5.2、29.10.2 上用模拟 CDI 文件实测，容器只看到分配的设备；最低版本已写进 13 号文档 | 真实 NVIDIA CDI；`--gpus` 方式没有真卡可测 |
| S-03 | 完成 | 公开小模型实测两个源：`local_dir`、续传、Xet 开关、镜像站、sha256、代理、速度，数据见 `s03-downloader.md` | — |
| S-04 | 进行中 | vLLM、SGLang 在 5090 上真实启动；vLLM-Omni 在 5070 Ti 上真实启动，见 [报告](../spikes/s04-engines.md) | 30B 模型冷启动时间 |
| S-05 | 完成 | 流式和 WebSocket 的 p50、p99、资源占用都有正式记录，见 [报告](../spikes/s05-gateway-baseline.md) | — |
| S-06 | 进行中 | `dind:Check` 逐项去掉权限；`dind:Adopt`、`Lifecycle`、`Upgrade` 验证管理和接管；最少权限见报告 | 容器里读取真实 NVML；是否需要 `--pid host` |
| S-07 | 完成 | `dind:Firewall`：允许的来源能访问，其他来源不能；节点代理停止和重启后都有效；与 Docker 规则共存见报告 | — |

## 第 1a 阶段

| 编号 | 状态 | 怎么验证的 | 还差什么 |
|---|---|---|---|
| 1A-A1 | 完成 | `make build`；`tools/check-license.sh`；CI（`.github/workflows/ci.yml`）在每个 PR 和主干上运行，PR #1、#2 都是检查全过后合并 | — |
| 1A-A2 | 完成 | OpenAPI、proto 覆盖全部资源；`make check-generate`，CI 在每个 PR 上检查 | — |
| 1A-A3 | 进行中 | 每种模拟行为 → `TestEnvironment`、`TestFailures`、`TestFailTimesAndUntil`、`TestLifecycle`、`TestHangAndQueue`；参数和端口错误 → `TestUnknownArgument`、`TestPortInUse`；五类接口 → `TestEndpoints`、`TestRealtime`；指标名和日志标志 → `TestLifecycle` 按引擎目录逐个核对 | 依据是 vLLM v0.35.0 的 CPU 镜像和源码，没有和显卡版对过 |
| 1A-A4 | 完成 | 盘点、健康、指标、分配，任意数量和拓扑，注入 Xid、ECC、掉卡、超时、崩溃 → `TestFakePlugin` | — |
| 1A-A5 | 完成 | `make dev` 起停整套环境，端到端测试每次都用它；说明在 `docs/dev/README.md` | — |
| 1A-A6 | 完成 | `test/e2e`：起停环境、提交 YAML、发请求、注入故障；PR #2 合并后在主干自动运行并通过 | — |
| 1A-B1 | 完成 | `TestMigrateUpDownUp`；表结构见 `internal/store/migrations` | — |
| 1A-B2 | 完成 | `TestEndToEnd`、`TestOptimisticLock` | — |
| 1A-B3 | 完成 | `TestCLI`：先显示差异、确认后执行、重复提交无变化；`TestE2EFlow` | — |
| 1A-B4 | 完成 | `TestCLI`、`TestEveryCommand`；`TestCommandsAreTested` 保证每个命令都被执行过 | — |
| 1A-B5 | 完成 | 分支名和镜像标签解析成提交和摘要：`TestEndToEnd`、`TestModelDownloadStagger`；离线导入用给定版本号：`test/e2e/offline.sh` | — |
| 1A-B6 | 完成 | `TestEndToEnd`（首次登录强制改密、未登录 401）、`TestCLI` | — |
| 1A-B7 | 完成 | 集群测试里的 `noLeaks` 扫描接口、修订、事件；`TestE2ESecrets` 扫描真实容器和日志 | — |
| 1A-B8 | 完成 | 逐层合并的单元测试；镜像站设置由 `TestFaultDiskFull` 经真实下载走到 | 内部 CA 只有单元测试 |
| 1A-C1 | 完成 | 换证书、双向流 → `dind:Lifecycle`；续期后新证书可用、令牌错、指纹错 → `dind:Identity`；到期前触发续期 → `TestNeedRenew`；令牌过期、重复使用 → `TestJoinRules` | — |
| 1A-C2 | 进行中 | 表里每一类逐个断言，变化后重新上报 → `dind:Inventory`（硬件信息来自假的 `/sys`）；掉卡 15 秒内看到 → `TestFaultCardDrop`；设备合并 → `TestMergeDevices` | 真机上的网卡速率、RDMA、Fabric Manager；x86 的 CPU 型号 |
| 1A-C3 | 完成 | 创建、停止、标签 → `dind:Lifecycle`；`kill -9` 后接管、容器不重启 → `dind:Adopt`；纪元变化不误停 → `dind:Epoch` | — |
| 1A-C4 | 完成 | 断线期间容器照常运行、崩溃的副本自行恢复、断线时重启节点代理仍能管理 → `dind:Offline`；补报 → `dind:Metrics`；只留 1 小时 → `TestMetricsRing`。断线 30 分钟实跑一次（`YAIHUB_TEST_OFFLINE=30m`，共 1847 秒）：没崩溃的副本容器没换，重连后上报的状态和容器与节点上一致 | 补报只实测了断线 16 秒；30 分钟那次在重连前重启过节点代理，内存里的指标会丢，没有检查补报 |
| 1A-C5 | 完成 | 每个外部调用都按时返回：Docker 接了连接不回答、回答到一半停住、容器一直不退出，三种情况下全部 23 个调用 → `TestDockerTimeouts`，以后新加的调用没有测也会失败；控制面不回答时加入、续期、连接 → `TestControlPlaneTimeouts`。2026-12-29 查出升级收尾时改重启策略、改名两处没有时限，已补上；插件卡住后杀掉重启并产生事件 → `dind:Plugin`；杀掉下载器后续传、无残留 → `dind:Download`；下载器超过内存上限或没有进展时终止 → `TestHelperLimits`；插件内存上限 → `TestLimitMemory`（两项内存测试在 Linux 容器里跑）；主循环看门狗 → `TestWatchdog`；4 CPU、4 GiB 写在启动命令里 | — |
| 1A-C6 | 完成 | 坏镜像退回、接管后连不上控制面退回、正常升级，引擎启动时间不变 → `dind:Upgrade` | — |
| 1A-D1 | 完成 | 四个调用、超时、版本号写在 `plugin-api.md`；调用和卡死处理 → `TestFakePlugin`。第 2 阶段只加了字段 | — |
| 1A-D2 | 进行中 | 用 dgxa100、dgxh100、dgxh200 模拟库测 → `TestInventory`、`TestTopologyWithoutNVLink`、`TestHealth`、`TestXidEvents`、`TestXidEventsWithoutECC`、`TestMetricsAndAllocate`；5070 Ti、4090 D、4 × 5090 上与 `nvidia-smi` 一致，见 [S-01](../spikes/s01-go-nvml.md#真机结果) | 数据中心卡的 ECC、行重映射、NVLink、MIG |
| 1A-D3 | 完成 | CDI 见 S-02；没开 CDI 时退回按 UUID → `TestDriverRequestFallback`；5090 上容器只看到分配的卡，见 [S-02](../spikes/s02-device-injection.md#真机结果)；RTX 3090 + Docker 29 上，引擎容器按 CDI 注入（`nvidia.com/gpu=GPU-…`），能正常推理 | — |
| 1A-E1 | 完成 | 进度和阶段上报 → `dind:Lifecycle`、`Download`；下令前先备好镜像和模型 → `dind:Commands`、`MultiNode`；镜像、模型、检查、创建、就绪、加入的超时 → `TestPhaseTimeout`（测共用的计时函数）；加载和就绪的真实超时 → `dind:PhaseTimeout` | — |
| 1A-E2 | 完成 | 等价命令解析后与容器参数逐字段相等、无凭据、非特权、不自动重启、`/model` 只读 → `TestCommandMatchesContainer`；预览 → `TestPreview`；内置引擎默认都不带 `trust-remote-code` → `TestBuiltinCatalog`；策略拦截 → `TestPolicy` | — |
| 1A-E3 | 完成 | 8 个副本不冲突、跳过被占用的 20002 → `dind:Ports`；启动时撞端口自动换 → `dind:Crash`；分布式端口 → `TestDistPorts` | — |
| 1A-E4 | 完成 | 放行与拦截、重启后规则仍在、区间里有别的程序时不启用也不拦它 → `dind:Firewall`；引擎密钥 → `dind:Lifecycle`；真实网关能访问、绕过网关直连失败 → `TestE2EFlow` | — |
| 1A-E5 | 完成 | 各类失败用假引擎复现并归类 → `TestFailures`；规则和 200 行上限 → `TestDiagnose`；节点上重试、放弃、不重试 → `dind:Crash`；被强制结束 → `dind:Offline`；真机上的显存不足、参数错误、被强制结束见 [S-04](../spikes/s04-engines.md#真机上测到的) | `host_oom` 只检查退出码 |
| 1A-F1 | 完成 | 真实下载 Hugging Face 和 ModelScope → `dind:PublicSources`；按字节续传、进度、自定义源地址 → `dind:Download`；令牌走标准输入、授权失败、路径越界 → pytest 4 项 | — |
| 1A-F2 | 完成 | 两个副本用同一模型时只有一个下载进程 → `dind:Download`；控制面错开排队 → `TestModelDownloadStagger`；空间不够时说明 → `TestFaultDiskFull` | — |
| 1A-F3 | 完成 | 白名单、密码、限速、串接上游代理 → `TestProxy`；Xet 流量走代理是 S-03 实测 | — |
| 1A-F4 | 完成 | sha256 和 git 哈希 → `TestVerifyFile`；损坏的缓存不再使用 → `TestCache`；下载后标为完整、提示来自第三方镜像站 → `dind:Download` | — |
| 1A-F5 | 完成 | 缓存盘真的写到 88% 才清理，降到 75% 以下就停，先清最久未使用的，使用中、固定、热备的不动 → `dind:DiskWatermark`；无法确认时不删 → `TestCache`；镜像 → `TestImageCandidates`；使用中不能手动删 → `dind:Commands` | — |
| 1A-F6 | 完成 | 固定和热备的不清理 → `dind:DiskWatermark`；没有副本的节点真实下载热备缓存 → `dind:StandbyAndAdapter`；默认多备一台、数量可改、节点失联时迁到有缓存的那台并再补一台 → `TestStandbyCache` | — |
| 1A-F7 | 完成 | 导入、校验、直接部署 → `dind:Commands`；导入到共享目录，另一台不用再导入就能启动 → `dind:SharedImport`、`TestImportToSharedDir`；共享目录里的文件从不删除 → `TestImportedInSharedDir`；符号链接越界和重复版本被拒绝 → `TestImportSymlink` | 测试里用复制代替真实的 NFS |
| 1A-G1 | 完成 | `TestParseErrorsNameTheLine`、`TestBuiltinCatalog` | — |
| 1A-G2 | 完成 | `TestBuildArgs`、`TestEdges` | — |
| 1A-G3 | 完成 | 配置已写好，参数和指标名对过源码；内置的 vLLM、SGLang 在 5090（580 驱动）上部署并调用，vLLM 另测了两张卡；vLLM-Omni 在 5070 Ti 上部署、合成，见 [S-04](../spikes/s04-engines.md#真机上测到的) | — |
| 1A-G4 | 完成 | `TestDeriveImage`；`TestE2EDerivedImage`：真实构建、容器里能导入、第二个副本复用、失败归类、预览里可见 | apt 依赖没有真实构建过 |
| 1A-H1 | 完成 | `TestPlaceRules`，每条规则一个用例；平台外占用从上报到避开 → `TestOtherMemory` | — |
| 1A-H2 | 完成 | `TestWaitReason` | — |
| 1A-H3 | 完成 | `TestPlacePicksAdjacentCards`、`TestResolveLayout` | — |
| 1A-H4 | 完成 | `TestRollingUpdate*`、`TestSingleReplicaNeedsConfirmation`、`TestBrokenRevisionKeepsOldServing`；`TestE2EFlow` 更新期间请求零失败 | — |
| 1A-H5 | 完成 | `TestNodeLost*`、`TestDeviceFaultMovesReplica`、`TestStalledReplicaRestartsOnOtherCards`；故障注入 NodeLost、CardDrop、EngineHang | — |
| 1A-H6 | 完成 | `TestDrainNode`、`TestDrainAndMaintenance` | — |
| 1A-I1 | 完成 | 独立运行、订阅、落盘、重启后按快照转发 → `TestRunWithControlPlane`；数据库也停掉、网关重启、错误密钥得 401 → `TestFaultControlPlaneDown` | 端到端那条是现有套件，我这次没有重跑 |
| 1A-I2 | 完成 | 请求体、表单、查询参数 → `TestEndpoints`、`TestParseJSON`、`FuzzParseJSON`、`TestParseForm`、`TestWebSocket`；`/v1/models` 由网关回答 → `TestEndpoints`；`stream` 写成 `1`、`"true"` 时和引擎的认法一致 → `TestLooseStream` | — |
| 1A-I3 | 完成 | 没声明的路径和 `/flush_cache` 等管理接口都被拒绝，到引擎的请求为 0 → `TestAllowList` | — |
| 1A-I4 | 完成 | 权重 → `TestWeights`；最少在途 → `TestLeastInflight`；WebSocket 固定副本 → `TestWebSocket` | 第 2 阶段改为按负载选，见 2-D4 |
| 1A-I5 | 完成 | 被动摘除、10 秒后只放一个探测 → `TestEjectAndRetry`；主动 → `TestNotReady`；卡死 → `TestStalledReplicaRestartsOnOtherCards`、`TestFaultEngineHang`；失联后迁移 → `TestNodeLossMigratesReplicas` ；停掉节点后 13.4 秒标为失联，同一轮调和里就通知网关摘除 → `TestFaultNodeLost` | — |
| 1A-I6 | 完成 | 何时重试、最多 2 次 → `TestRetryLimits`、`TestRetryOtherDeployment`；两种时限 → `TestTimeouts`（用缩短的时限）；调用方断开后引擎立刻停 → `TestLeastInflight` | — |
| 1A-I7 | 完成 | 与直连逐字节比对 → `TestStreamIdentical`；去掉多出的用量块 → `TestSSEFilter`；不攒着发 → `TestStreamNotBuffered` | 比对的是假引擎的输出 |
| 1A-I8 | 完成 | 限定服务、过期、错误密钥 → `TestAuth`；转发带引擎密钥、去掉调用方密钥 → `TestEndpoints`；只存哈希、明文只返回一次 → `TestApiKeyShownOnce` | — |
| 1A-I9 | 完成 | 按密钥、服务、分钟汇总 → `TestEndToEnd`；断线重发不重复 → `TestRecorder`；几个网关同时上报不死锁，没收到确认的 30 秒后重发 → `TestUsageFromManyGateways`、`TestUnackedUsageIsResent`；按天分区、默认留 7 天 → `TestTrafficShapeRetention` | — |
| 1A-I10 | 完成 | 2,000 并发流式，三轮合计：每个 token 额外 p99 3.07 毫秒，首 token 1.72 毫秒，零错误，0.6 核、314 MiB；报告见 [S-05](../spikes/s05-gateway-baseline.md) | 三个进程在同一台机器上；单轮有一次首 token 5.18 毫秒 |
| 1A-J1 | 进行中 | 假设备插件注入每种故障各走一遍全流程：Xid、不可纠正的 ECC 迁走并等手动恢复，两种降级不迁走也不再放新副本 → `TestFaultDevices`；掉卡 → `TestFaultCardDrop`；插件卡死 → `TestFaultPluginHang`；ECC、行重映射、NVLink、PCIe、降频的判断 → `TestHealth`、`TestPcieGeneration`、`TestXidEvents`（模拟库） | 真机 |
| 1A-J2 | 完成 | 判定 → `TestStall`；假引擎卡死后上报，节点代理不擅自停 → `dind:Metrics`；摘除并重启 → `TestFaultEngineHang` | — |
| 1A-J3 | 完成 | 设备、节点、副本、引擎指标，令牌认证，标签，无密钥泄漏；平时 5 秒、压测期间 1 秒的间隔 → `dind:Metrics`；各档间隔不长于设计写的，循环也真的按它走 → `TestCollectIntervals`（2026-12-29 查出容器用量有时隔 20 秒才采，已改成 15 秒；主机跟加速卡一起每 5 秒采，加速卡健康每 10 秒查，都比设计的密）；换算 → `TestEngineValues`；真的 vLLM：平台从指标里读到的已生成 token 数，和引擎在每个回答里报的加起来一样 → `TestReal`；真机上加速卡的数值和 `nvidia-smi` 一致，见 [S-01](../spikes/s01-go-nvml.md#真机结果) | — |
| 1A-J4 | 完成 | `TestNearLimitAndWebhook`、`TestEventStreamScope` | — |
| 1A-K1 | 完成 | 登录：“登录”三条；导航：“在页面之间切换”；状态为图标加文字：看过截图；构建 `pnpm build`；嵌入 Go 程序：`go build ./...`。2026-12-24 换成 shadcn/ui（[ADR 0006](../adr/0006-console-on-shadcn-ui.md)）：分页、搜索、未保存拦截、两级菜单 → `lists.test.tsx`；浅色、深色、390px 宽、1280×560 看过截图；构建产物在控制面的 CSP 下没有违规 | 数据来自假控制面，没有接真实控制面看过 |
| 1A-K2 | 完成 | 方案 A：“在页面之间切换”、“密码不对时说明原因，登录后保存令牌”（检查待处理标题）；2026-12-24 按新样板重排，1690×865 下一屏看完 | — |
| 1A-K3 | 完成 | 分流、负载均衡方式：“服务：可以分流到 LoRA，并按引擎负载选副本”；调用代码：`lib.test.ts` | — |
| 1A-K4 | 完成 | `deployment.test.tsx`：7 个启动阶段、更新进度、五个标签页逐项断言；诊断卡片和一键重试在 `app.test.tsx` | 数据来自假控制面；日志的 WebSocket 是替身 |
| 1A-K5 | 完成 | “识别失败不拦截；算卡数；实时预览；直接填镜像”；密钥隐藏由服务端 `noLeaks` 检查 | — |
| 1A-K6 | 完成 | `models.test.tsx`：列表、缓存分布、下载任务、添加、导入、预热、固定、删除、文件清单和 sha256 | 数据来自假控制面 |
| 1A-K7 | 完成 | `nodes.test.tsx`：添加节点、盘点、每张卡、缓存、验收、连通性、生效配置及来源、失联倒计时 | 数据来自假控制面 |
| 1A-K8 | 完成 | “新增引擎版本复制上一版，只改镜像”；列表能打开 | — |
| 1A-K9 | 完成 | `playground.test.tsx`：对话、语音识别、语音合成、处理它的副本、旁边的代码；密钥的创建、吊销、最近使用；明文只显示一次在 `app.test.tsx` | 没有真正播放合成的音频 |
| 1A-L1 | 进行中 | 加速卡、注入容器、Fabric Manager（由插件报告）、端口、时间、磁盘、控制面、防火墙逐项造故障，都停止加入并给出修复办法；检查不留下防火墙规则；端口区间被占时换一段 → `dind:Check`、`TestSuggestPorts`、`TestJoinRules`；内核和 Docker 版本 → `TestPreflightVersions` | `memlock` 受限造不出来；Container Toolkit、Fabric Manager 的真实判断要真机 |
| 1A-L2 | 完成 | 各项结果齐全，网关反向访问节点 → `TestE2EConnectivity`；镜像仓库凭据有效、无效 → `dind:Registry`；真实模型源 → `dind:PublicSources` | — |
| 1A-L3 | 进行中 | 加速卡健康、磁盘、网络四项里的三项能运行 → `dind:Commands` | 单机 nccl-tests 在用例里是跳过的，要真机 |
| 1A-M1 | 完成 | `test/e2e/offline.sh` 用 `install.sh` 从零装好并打印地址和初始密码 | — |
| 1A-M2 | 完成 | [安装文档](../guide/install.md)；安装命令由 `offline.sh` 原样执行过；2026-12-27 在 x86 的 Ubuntu 24.04 + RTX 3090 上，只按 [快速开始](../guide/quickstart.md) 用发布的 v0.1.0-rc.1 从零装好：节点一次加入，11 项检查全过，部署 Qwen3-0.6B 后能调用；备份、升级也按文档做过 | ghcr.io 直连很慢（7 分半），文档已写镜像站的装法；由没用过的人来装，见 1A-N1 |
| 1A-M3 | 进行中 | `docs/guide` 五篇 | 示例里的真实模型没有在显卡上跑过 |
| 1A-M4 | 进行中 | README 已写 | 对比结论和 U1–U6 实测数据为空 |
| 1A-N1 | 进行中 | 步骤和 2026-12-24 的真机记录见 [易用性测试](../dev/usability-tests.md#记录) | 由没用过的人实测；真拔网线；只有新版引擎支持的模型 |
| 1A-N2 | 完成 | `make faults`：KillAgent、ControlPlaneDown、DiskFull、PluginHang、DockerRestart、CardDrop、EngineHang、NodeLost 全部通过；请求零失败，NodeLost 在 15.4 秒判定失联 | 用的是假引擎、假设备 |
| 1A-N3 | 进行中 | 三轮 17 分钟的试跑，见 [长稳测试](#长稳测试)；正式的 72 小时在 67 上跑 | 72 小时的结果；用的是假引擎、假设备 |
| 1A-N4 | 完成 | `TestScale`（规模超过 20 节点、160 卡、100 副本，见 1B-14） | — |
| 1A-N5 | 待开始 | — | 等项目负责人确认 |

## 第 1b 阶段

| 编号 | 状态 | 怎么验证的 | 还差什么 |
|---|---|---|---|
| 1B-01 | 完成 | 仓库、路径、远程代码、写错的策略会报错 → `TestPolicy`；策略是节点本地文件，协议里没有修改它的指令；启动前拒绝并说明 → `dind:Commands`；没有任何代码能开启特权模式，容器配置断言在 `launch_test.go`；引擎目录默认关闭、拒绝错误签名和改过的内容、确认后才生效 → `TestCatalogRefresh` | — |
| 1B-02 | 完成 | `noLeaks` 扫描接口、修订、事件、诊断；`TestE2ESecrets` 让引擎把凭据打进日志再扫描，并验证轮换后新副本用新值 | — |
| 1B-03 | 完成 | 网关内置 TLS、换证书不重启、换坏了用旧的、已有连接不断 → `TestTLSReload`<br>控制台和管理接口用企业证书、换证书不重启、节点仍按内部 CA 校验 → `TestCustomCertificate` | — |
| 1B-04 | 完成 | 见 verify-main；页面：“角色”两条<br>`TestPermissions` 逐个接口核对三种角色；密钥归属人、有效期由 `TestEndToEnd` 和网关测试覆盖 | — |
| 1B-05 | 完成 | 见 verify-main；导出：“导出 CSV 带令牌和筛选条件”<br>`TestPermissions` 逐个修改接口检查都有审计记录；`TestAuditIsAppendOnly` | — |
| 1B-06 | 完成 | 超限返回 429、`max_inflight_exceeded`、`Retry-After` → `TestMaxInflight`；断开控制面后平分 → `TestLimitsOffline` | 标准写的是“按实例数平分”。现在连着控制面时共享计数，断开后才平分 |
| 1B-07 | 完成 | `TestBackupRestore`、`TestCLI`、`TestE2EBackupRestore`（真实引擎不被误停） | — |
| 1B-08 | 完成 | 从需要登录、用私有 CA 的内部仓库实际拉取改写后的镜像，等价命令显示实际地址，凭据不泄漏 → `dind:Registry`；改写规则、凭证匹配 → `TestRewriteImage`、`TestRegistryAuth` | — |
| 1B-09 | 完成 | `test/e2e/offline.sh`：没有外网的机器，用安装包装好、导入模型、部署并调用，170 秒（U10） | 用的是假引擎；没在真机上做过 |
| 1B-10 | 完成 | 推送重试：`TestNearLimitAndWebhook`、`TestChannelsDeliverAndRetry`；日志轮转见 verify-main<br>webhook 重试：`TestNearLimitAndWebhook`、`TestChannelsDeliverAndRetry`；日志轮转写在 compose 和节点启动命令里 | — |
| 1B-11 | 进行中 | 策略见 [版本兼容](../dev/compatibility.md)；`TestMigrateFromPhase1` | 0.1.0 之前没有“上一版”，组合测试从 0.2.0 开始才有意义 |
| 1B-12 | 完成 | 四页能打开；审计日志服务端分页 → 服务端 `TestEndToEnd`、页面 `lists.test.tsx`；导出 CSV；按角色禁用：“角色”两条、`lib.test.ts` 权限表 | 用户的创建、停用没有页面测试，服务端有 |
| 1B-13 | 进行中 | `tools/scan.sh` 生成 SBOM 并扫描，见 [漏洞记录](../dev/vulnerabilities.md) | 发版已跑通一次（v0.1.0-rc.1），还没有正式版 |
| 1B-14 | 完成 | 见下方“规模测试” | 网关 p99 见 1A-I10 |
| 1B-15 | 进行中 | [威胁模型](../dev/threat-model.md)，五类风险各有测试或措施 | 等项目负责人评审 |
| 1B-16 | 待开始 | — | 等项目负责人确认 |

## 第 2 阶段

| 编号 | 状态 | 怎么验证的 | 还差什么 |
|---|---|---|---|
| 2-A1 | 完成 | `TestPlaceGroup`、`TestSpreadByLabel`、`TestWaitReason` | — |
| 2-A2 | 完成 | 全部准备好才启动、0 号先起、参数进等价命令 → `dind:MultiNode`、`TestMultiNodeAndBudget`、`TestGroupReplica`；每个成员都对外服务时各用各的引擎密钥 → `TestGroupServesFromAll`；两台真机上组队推理，见 [S-04](../spikes/s04-engines.md#跨两台机器流水线并行vllm) | — |
| 2-A3 | 完成 | 任一成员卡死后整组换新 → `dind:GroupStall`；成员失败只上报、不自行重启，下一代整组重来 → `dind:MultiNode`；断线时同样 → `dind:GroupOffline`；整组重启 → `TestGroupReplica`；节点失联 → `TestGroupMovesWhenNodeLost`；真机上杀引擎、停节点代理，见 [S-04](../spikes/s04-engines.md#跨两台机器流水线并行vllm) | — |
| 2-A4 | 进行中 | 网卡、RDMA、环境变量 → `TestCommConfig`、`TestNCCLEnv`、`TestRDMANics`、`TestRDMAFiles`；端口互放、对外关闭 → `dind:MultiNode` | 真实 RDMA 流量 |
| 2-A5 | 进行中 | `cpuset-cpus`、`cpuset-mems` → `TestCpuset`；按标签分散 → `TestSpreadByLabel` | 真实多 NUMA 机器 |
| 2-A6 | 完成 | `TestBigReplicaNotStarved`、`TestPriorityAndReservationLimit` | — |
| 2-A7 | 进行中 | 计划 → `TestPlanCommTest`；放行、运行、读带宽、清理、收回放行 → `dind:CommTest`；写基线 → `TestCommTest`；真实 Open MPI 与 sshd 在两个容器里手工跑通一次，`all_reduce_perf` 是假的 | 真机 nccl-tests 带宽；U9 |
| 2-B1 | 完成 | OIDC：`TestOidcLogin`、`TestSSOLogin`；LDAP：`TestLdapLogin`；映射：`TestMapGroups`；设置检查：`TestIdentitySettingsAreChecked`；页面：“单点登录”四条、“保存用户组映射”。真的服务（2026-12-29）：Keycloak 26.8.4 里从登录页走到拿到会话，密码不对、没有对应的组都进不来；OpenLDAP 2.6.15 用 LDAPS、StartTLS 登录，`memberOf` 和反向查组都对；Samba 的 AD 域控上大小写不同仍是同一个人、组套着组也认得出 → `TestLiveOIDC`、`TestLiveLDAP`、`TestLiveActiveDirectory`（`make services`，每晚也跑） | 没有接过微软的 AD 和企业微信、飞书这类登录 |
| 2-B2 | 完成 | 隔离：`TestProjectScope`、`TestEventStreamScope`；配额与原因：`TestQuotaWaits`、`TestQuotaRollingUpdate`、`TestQuotaSharedCard`、`TestQuotaLetsReplacementThrough`；升级：`TestMigrateFromPhase1`；页面：“项目”四条 | — |
| 2-B3 | 完成 | 限定资源池：`TestPoolLimitsNodes`；配置层级：`TestQuotaAndPoolsInCluster`；自己的网关：`TestPoolGateway` | — |
| 2-B4 | 完成 | 两个网关：每分钟 200 个放行 200–205；4,000 token 用掉 4,128–4,224；项目上限 60 放行 60–61，另一项目 160 个全过；小上限 10 放行 10；会话上限 4 放行 4；断开后各放行 50（上限 100）→ `TestSharedLimits`，另有 `TestLimits`、`TestLimitsOffline` | 高并发加长输出时，token 上限可能超出更多，没有测；各网关时钟要同步 |
| 2-B5 | 进行中 | 格式：`TestRobotMessages`、`TestComposeIsBounded`；邮件：`TestSendMail`；重试：`TestChannelsDeliverAndRetry`；外送：`TestLogSinks`、`TestSyslogTLSAndFailure`；页面：“推送渠道”“日志外送”。真的服务（2026-12-29）：Loki 3.7.11 停了再启动，攒着的 300 条一字不差地补齐，只跳过它拒收的那条太旧的，别的租户看不到；OpenTelemetry Collector 0.167.0 认得出级别和类型；syslog-ng 4.13.1 用 TLS、TCP 收到的一条不少。UDP 当时查出一口气发 300 条只收到 39 条，已改成每条间隔 2 毫秒，一般能收齐，设置页写明仍可能丢；邮件经 STARTTLS 和登录送到 Mailpit → `TestLiveLogSinks`、`TestLiveMail`（`make services`，每晚也跑） | 没有往真的企业微信、钉钉、飞书群发过 |
| 2-C1 | 完成 | 依次启动 → `dind:Shared`、`TestStartLock`；超预算告警 → `dind:Shared`、`TestOverBudget`；预算换算 → `TestMemoryFraction`；95% 上限 → `TestSharedCard`；不能限制显存时要确认 → `TestSharedNeedsConfirm`；5090 上按进程读显存、平台外占用与 `nvidia-smi` 一致，避开被占的卡，超预算有告警；vLLM 和 SGLang 同时跑在一张 5090 上，加压 40 秒 833 次全部成功，见 [S-04](../spikes/s04-engines.md#真机上测到的)；额外显存 → `TestMemoryOverhead`、`TestPreviewAndEnvChecks`，真机上 SGLang 不再超预算 | 只在 RTX 5090、小模型上测过；换模型或关掉图捕获时，SGLang 的额外显存可能要调 |
| 2-C2 | 完成 | 按会话数选、满了立即拒绝 → `TestSessionBalanceAndLimit`；滚动更新不断、到时限先通知 → `TestSessionsSurviveRollout`、`TestDrainSessions`；通知不打断消息 → `TestFrameBoundary` | 真实语音模型属于 2-C5 |
| 2-C3 | 完成 | 过期、篡改、换服务、换接口、停用密钥都被拒绝，日志没有令牌 → `TestClientSecrets` | 签发后不能单独作废一个令牌，只能停用密钥 |
| 2-C4 | 完成 | 上传、查看、删除、落盘是密文、副本重启后补上、谁上传谁使用 → `TestVoiceLifecycle`、`TestVoices`；S3 → 签名对过 AWS 公开的 3 个例子，用 MinIO 实测存、取、删、错误密钥；真实引擎见 2-I3 | 没有连过 AWS；不检查音频时长 |
| 2-C5 | 搁置 | — | 需要 NVIDIA 机器和真实语音模型 |
| 2-D1 | 完成 | 见文末“压测逐条” | 真卡；语音两个工具没有经过节点代理和网关跑过；没有内置对话数据集（设计提到，完成标准没有要求） |
| 2-D2 | 完成 | **生成档案**：`TestBenchmark`（端到端）、`TestBenchmarkAuto`（控制面）。**键变化时过期**：`TestConfigKey`（端口、密钥、代理、修订号不影响；参数、环境变量、镜像、引擎版本、模型版本、卡数影响）、`TestProfileExpires`、`TestBenchmarkAuto`（改 `--max-num-seqs` 后标为过期并写明原因）。**瓶颈判断**：`internal/bench` 的表驱动测试覆盖设计表的各行；端到端得出“显存和算力都没用满，却已经压不上去”，与假引擎限并发 4 一致。**回归对比**：`TestCompare`、`TestBenchmarkControls` | “显存满”“算力满”两种瓶颈只用构造的数据验证，没有真实引擎的数据 |
| 2-D3 | 完成 | **余量**：`TestHeadroom`（空闲 100%、一半 50%、超载 −50%、压测中的副本不算、没有档案时不显示）、`TestBenchmarkAuto`（部署上有余量）。**几个副本、放在哪里**：`TestAdvice`（含放不下、改安全系数、不占用资源）；端到端给出“再加 2 个副本，可以放在 node1 的卡 1；node2 的卡 1”。**趋势**：`TestDaysToLimit` | 7 天趋势只用构造的数据验证 |
| 2-D4 | 完成 | P95 首 token，轮询 / 按负载，毫秒：长请求 2% 252/7.9，3% 342/7.4，5% 201/3.8，10% 304/201，20% 174/102 → `TestLeastLoadBeatsRoundRobin`（自动测试只跑 3% 那组） | 假引擎的提示词处理是串行的，真实引擎的差距会不同 |
| 2-E1 | 完成 | 拒绝旧主指令 → `TestTerm`；换主 0.3–0.6 秒接上 → `TestFailover`（跑 5 次）；多地址加入 → `TestJoinServers`；30 秒内接管 → `TestHAFailover`<br>换地址约 0.7 秒；拒绝旧主，重启后仍拒绝；纪元变了重新记 → `TestServerFailover`、`TestNextServer`；快照带上全部控制面地址 → `TestSharedLimits`<br>`TestLeaderFailover`、`TestLeaderLosesDatabase`；`make ha`：杀掉主实例，约 1–2 秒接管，请求零失败，连跑 4 次通过 | 选主较慢时会等现有的重连退避，可能到 15 秒以上 |
| 2-E2 | 完成 | [高可用文档](../guide/ha.md)；`make ha` 演练数据库主备切换；S3：核对签名的假服务 → `TestFakeS3`；真的 MinIO（RELEASE.2025-04-22）和 RustFS 1.0.1 → `TestS3`（2026-12-28） | 没有在 AWS S3 和国内云厂商的对象存储上试过 |
| 2-F1 | 完成 | 真的 vLLM v0.35.0（CPU 版，Qwen3-0.6B，两个副本），用 OpenAI 和 Anthropic 的官方 SDK 经网关访问（2026-12-29）：Responses 和 Messages 的非流式、流式、工具调用、`count_tokens` 都对，接续对话 6 次都回到原来的副本，平台记的 token 和引擎报的一个不差 → `TestReal`（`make real`，每晚也跑）。当时查出 `count_tokens` 被估算成生成了内容、白占额度，已改成只算一个请求 → `TestMessages`；两个接口可用、统计用量 → `TestMessages`、`TestCacheUsageAndSchemaUsage`；回到原副本 → `TestResponsesSticky` 和 Agents SDK 实测 | vLLM 默认不保存历史，要设 `VLLM_ENABLE_RESPONSES_API_STORE=1`；取回、取消已存的回答不支持。`TestReal` 在 GitHub 的机器上跑了 20 次，有 1 次引擎在第一个请求时自己退出，没有留下原因；现在失败时会带上引擎和内核的日志 |
| 2-F2 | 完成 | **按模型推荐**：`internal/catalog` 的 `TestRecipes`（12 个仓库名）。**只预填、不拦截**：`TestRecipeSuggested`（识别结果带配方；部署用的仍是用户自己的参数，不同也能部署）。**配方是数据**：`catalog/recipes/llm.yaml` | 解析器名字只对照过 vLLM v0.35.0 和 SGLang v1.0.1 的源码，没有跑过这些模型 |
| 2-F3 | 完成 | 真的 vLLM v0.35.0（CPU 版）一个部署加载两个适配器，各有一个服务（2026-12-29）：权重全是 0 的那个，回答和原模型一字不差；另一个不一样 → `TestReal`。每个适配器只读挂载、缺一个就不启动、预览一致 → `TestAdapters`；缓存和本地两种来源、引擎列出两个适配器、使用中不能删（重启节点代理后也一样）、停用后能删 → `dind:Adapters`；作为服务目标 → `TestLoRA`<br>多个适配器、固定版本并下载、各自作为目标 → `TestLoRA`、`TestAdapters`<br>适配器走真实下载 → `dind:StandbyAndAdapter` | 适配器是测试时造的，没有用过别人训练好的 |
| 2-F4 | 完成 | `test/compat`：Agents SDK 0.29.0 共 9 项、Claude Code 2.1.355 共 2 项、Dify 官方插件 0.0.93 的模型代码共 7 项；一整套 Dify 1.21.0 从插件市场装 0.0.95，密钥不对时存不进去，聊天助手逐步返回并记下用量，Agent 调用工具后作答，共 7 项，从空的 Dify 开始跑了两遍（2026-12-29），全部通过 | 整套 Dify 只在 macOS 上跑过；镜像约 5 GB，不放进每晚的测试 |
| 2-G1 | 进行中 | 切片识别 → `TestMIG`（模拟库）；切片上报、整卡拒绝、只给单卡 → `dind:MIG`、`TestMIGMerge` | 真机，包括 `nvidia.com/gpu=MIG-<UUID>` 注入 |
| 2-G2 | 完成 | `TestWarmStandby`；热备缓存不清理由 `TestCache` 覆盖 | — |
| 2-G3 | 完成 | 沿用升级和退回 → `dind:Upgrade`；分批和确认 → `TestStagedUpgrade`<br>`TestStagedUpgrade`：第一批、确认、其余；`TestUpgradeStopsOnFailure`：失败后停下；升级期间 137 个请求零失败，引擎不重启；真机（RTX 3090）：从 v0.1.0-rc.1 升到开发版，vLLM 没有重启；依次重启控制面、升级节点代理、重建网关，期间 100 个请求只有重建网关时失败 1 个 | — |
| 2-G4 | 进行中 | arm64 镜像全程使用；amd64 镜像已构建，节点代理、下载器、NVIDIA 插件在模拟环境里能启动 | 没有在麒麟、统信、openEuler 上测过。x86 的 Ubuntu 24.04 已在真机上装过，见 1A-M2 |
| 2-H1 | 完成 | `easy.test.tsx`：从列表和旧修订复制、名字不重复、以权重 0 加进原来的服务；已缓存和导入的模型带着来源和版本进来。命令行 `deploy copy` → `commands_test.go` | — |
| 2-H2 | 完成 | `TestPreview`；真机：节点端口段从 23000 开始，预览给出 `--port=23000` | — |
| 2-H3 | 完成 | `TestParamArgs`、`TestCheckParams`；`easy.test.tsx`：双向同步、换引擎换参数名、换不过去的列出来、没有 `params` 的引擎只有文本框 | — |
| 2-H4 | 完成 | `TestPresets`（五个预设在两个引擎上的参数）；`easy.test.tsx`：换预设时保留用户自己改的；`TestRecommendDetails`：跳过的字段有说明 | — |
| 2-H5 | 完成 | `TestHubAndRecommend`、`TestFit`、`TestHubFit`；`easy.test.tsx`：筛选、粘贴地址、上游不通时仍能部署；真机：ModelScope 和 hf-mirror 都能搜，标注和两台机器剩余的显存一致 | — |
| 2-H6 | 完成 | 几种卡混用时不会放到放不下的卡上 → `TestRecommendMixedCards`（2026-12-28 发现并修好）；`TestKVBytes`、`TestWeightSize`、`TestRecommendTiers`、`TestHubAndRecommend`；真机：Qwen3-0.6B 给三档，Qwen3-8B 说明差多少并给出两个替代，GGUF 仓库仍能自定义部署。**显存误差**：4090 D 上用“均衡”档部署 Qwen3-0.6B，估算 5.0 GiB，空闲时 4.58 GiB，6 个 1.44 万 token 的请求压满时 4.66 GiB，高估约 7%；估算并发 1.1，引擎报 1.31 | 只测过一个小模型、共享一张卡；整卡和更大的模型在 2-H11 测 |
| 2-H7 | 完成 | `easy.test.tsx`：就绪后的三个入口，有请求后不再显示；启动阶段和下载进度沿用部署详情已有的测试；真机：显示拉镜像、加载等阶段和进度，约 6 分钟就绪，经网关调用成功 | — |
| 2-H8 | 完成 | `TestCustomPresets`：项目内共用，别的项目看不到也猜不出归属；YAML 和接口等价；改和删不影响部署；`TestEveryCommand`：`preset ls`、`preset rm`、按自己的预设推荐；`easy.test.tsx`：存、覆盖、删除，说明什么不存，换引擎能用 | — |
| 2-H9 | 完成 | `TestImportCommand`：9 种写法，认不出的参数不丢，密钥不出现在结果和说明里；`FuzzImportCommand`：200 多万次随机输入不崩溃；`TestImportCommandAPI`：结果能原样提交；`TestEveryCommand`：导出的 YAML 能直接 `apply`；`easy.test.tsx`：填好表单、列出要确认的事；收藏组织后首页显示它们的新模型 | — |
| 2-H10 | 完成 | 用户发起、最多 6 组、中断后收尾 → `TestTuning`、`TestTuningRejects`、`TestTuningInterrupted`、`TestConcludeTuning`、`TestTuneCandidates`；命令行 → `TestEveryCommand`；计划、对比、采用 → `easy.test.tsx`。真机（RTX 3090，Qwen3-8B）：<br>**默认的 6 组**：预计 51 分钟，实际 54 分钟；4 组有结果，2 组显存不足、自动换下一组；结论是现在的配置最好<br>**故意配差**（最大并发请求 1）：推荐 64，吞吐多 200%；点采用后生成新修订，副本数不变<br>两次结束后都没有留下临时部署和容器 | 第一次用时要下载 3.2 GB 的压测工具镜像，在 67 上花了约 30 分钟，计入上面的 54 分钟 |
| 2-H11 | 进行中 | 真机（RTX 3090）按推荐配置原样部署 12 个常见模型，11 个就绪，见文末“常用模型逐个” | bge 两个模型的显存高估 16% 和 20%，绝对值约 0.3 GiB，略超 15%；U11 要没用过的人来做 |
| 2-I1 | 完成 | 各种写法的地址、表单以外的全部请求、分片的实时消息 → `internal/gateway/media_test.go`，另有 15 秒模糊测试；设置域名 → `TestMediaDomains`。真机（vLLM 0.35.0）：内网、云主机元数据、公网、`file:` 地址都返回 400；加了域名后能用；从允许的域名跳转时，引擎没有跟过去 | 域名解析到内网地址时会放行，设计里写明了 |
| 2-I2 | 完成 | 识别能不能看图 → `TestVision`、`TestVisionOnService`；体验页选图、拖入、缩小，调用代码 → 控制台测试和浏览器实测，生成的 curl 真的跑过。真机：4090 D 上部署 Qwen3-VL-2B-Instruct-FP8，形状和颜色回答正确，并发 6 路 18 次全部成功。**显存**：用“均衡”档原样部署 Qwen3.5-0.8B，不限制图片大小，推荐 5.5 GiB，峰值 5.86 GiB，低估约 6%；12 张不同的 1600 万像素图片（每张 16384 token）、并发 4 路，全部答对 → `TestRecommendTiers` | Qwen3-VL-2B 那次限制了图片大小：默认大小约需 7 GiB，机器放不下，只看了启动日志。8B 没有测 |
| 2-I3 | 完成 | 真机（5070 Ti，和别人的程序共享一张卡，Qwen3-TTS-12Hz-0.6B）：<br>**整段**：wav、mp3 都正常返回<br>**流式**：首块 52–101 毫秒<br>**音色**：第一次使用时自动注册，副本重启后不用任何操作就能再用<br>**压测**：并发 1、2、4 共 60 个请求，0 出错，实时率中位数 0.36–0.37<br>**显存**：推荐至少 4.7 GiB，实际 4.4 GiB<br>过程中改了内置的 vLLM-Omni 配置，见 [S-04](../spikes/s04-engines.md#vllm-omni-v0340) → `TestOmniStageBudget`、`TestEngineStatsMissing`、`TestGatewayMetricsOptional`、`TestWeightSize`、`TestDiagnose` | 压测工具和副本在同一台机器，每档 20 秒，数字只作参考；没有人听过克隆的声音像不像；没有测整卡独占和其他语音模型 |
| 2-I4 | 完成 | 搜索、推荐、部署、限额、用量、压测的提示 → `TestImageGeneration`；估算 → `TestRecommendImage`、`TestWeightSize`；限额退回、两个网关共享、表单里的地址 → `TestImages`、`TestImageLimitShared`、`TestImageFormAddress`；重复的权重不下载 → `TestSelectFiles`；引擎配置和配方 → `TestImageEngine`；界面 → `playground.test.tsx`、`easy.test.tsx`、`phase2.test.tsx`。真机（RTX 3090，浏览器和 API）：<br>**FLUX.2-klein-4B**：按推荐部署，下载 14.9 GiB（跳过重复的 7.2 GiB），3 分半就绪；体验页文生图 2.6 秒，改图 5.3 秒，图片下载下来能打开；合并两张参考图成功；估算 19.9 GiB，实际 19.5 GiB<br>**Z-Image-Turbo**：一张卡放不下，在界面上按推荐部署，生成部分自动放到内存；估算 13.6 GiB，实际 14.5 GiB<br>**限额**：上限 5 张，要 3 张成功，再要 3 张返回 429，写错尺寸的不占名额，再要 2 张成功<br>**安全**：参考图写内网地址返回 400；对话接口不放行<br>**用量**：张数和请求对得上；界面给的 curl 和 Python 例子（OpenAI 官方客户端）能跑 | 经平台没有测多张卡、量化和 Hugging Face 来源 |
| 2-J1 | 完成 | 别人签的、签完改过的、没有发布时间的都拒绝 → `TestSignedCatalog`、`TestCatalogRefresh`；四类改了什么都列出来，确认后才生效，确认前又变了要重新看 → 同上、`TestCatalogImport`；只填公钥、用文件更新 → `TestCatalogImport`、`TestCatalogCommands`；重启后不会被安装包里的旧内容盖掉、旧目录不收、读不懂的提示升级、同名的自定义版本不动 → `TestCatalogImport`；诊断规则发到节点，读不懂时用自带的 → `TestCatalogImport`、`TestManifestRules`；官方配方用文件导入 → `TestImportUpstreamRecipes`；引擎页的提示、选文件、没填公钥时的说明 → `app.test.tsx`；看过桌面和手机宽度的截图。已有的部署不变：修订里存着引擎版本的快照，目录只改 `engine_versions` | 正式的签名私钥要项目负责人建，建好以前项目自己不发布目录 |
| 2-J2 | 完成 | 快照离线可用、每次更新全部取一遍、没变的不重复下载、清单骤减时不删、内容坏了或断网或格式变了时继续用上一次的并写明原因、能关掉、能改地址 → `TestUpstreamRecipes`、`TestFetch`、`TestFetchBroken`；识别、推荐、粘贴网页地址时假官网一次请求也没收到 → 同上；设置页显示份数、时间和失败原因 → `lists.test.tsx` | 每天自动更新用假官网测，没有对真的官网连着跑几天 |
| 2-J3 | 完成 | 拼出来的和官方那条一致：459 条里 445 条（97%）→ `TestComposeMatchesOfficial`，低于 95% 就失败；每一类怎么拆 → `TestSplitEveryKind`；全部官方配方乘以几种卡，对照表能还原出两边，该带的都带、不该带的都不带 → `TestEveryDifferenceIsListed`；拼不一致的不给“官方”档 → `TestOfficialTier`；要勾选信任、引擎版本设好的环境变量改不了、功能开关 → `TestRecommendFromOfficial`；模型说明里的命令 → `TestReadmeCommands`，另用 47 份真实的模型说明核对，写了启动命令的 28 份全部认得出；代码里没有引擎的参数名：分类规则都在 `catalog/engines` | 只算 NVIDIA 的卡，平台目前只支持它；其他厂商的卡约九成一致 |
| 2-J4 | 进行中 | 粘贴到搜索框、从命令导入都进推荐页，命令不写进地址；来源、对照表、功能、镜像、三个数、信任和确认 → `easy.test.tsx`；设置 → `lists.test.tsx`；`deploy run`、`--trust`、部署名和服务名沿用命令里的 → `TestEveryCommand`、`TestCommandLine`；看过桌面和手机宽度的截图；接真的控制面和模拟的 H200、3090，粘贴一条 8 张 H200 的命令，改副本数、勾选信任、点部署，两个副本开始启动 | U11 要没用过的人来做 |
| 2-J5 | 进行中 | 全部官方的跨节点命令都换算得了，机器数和总卡数不变；机器不够时按现有的卡算 → `TestOfficialAcrossNodes`；两台模拟节点按指定的机器数放置，各自对外服务，网关轮流发到两台，都不返回 401 → `TestGroupDataParallel` | 真机：两台机器上张量并行加流水线并行、数据并行各跑通一个 |
| 2-J6 | 完成 | 够新、太旧、专用标签、`nightly`、换了域名的同名镜像、命令里写的镜像，各种组合用不用、怎么提示 → `TestLaunchImage`；登记了够新的就用它 → `TestRecommendFromOfficial`；列出同一模型放得下的仓库，不重复、不列自己 → `TestSiblings`；两个按钮、点一下换过去 → `easy.test.tsx` | 没有在真机上用过官方专用标签的镜像 |
| 2-J7 | 进行中 | 下载量前 20 的新对话模型，20 个都有启动方式：16 个有官方配方，4 个用模型说明里的命令 → `make check-launch`（2026-12-28，用真的 Hugging Face 和官方配方网站）；官方推荐的命令 592 条全部认得出 → `TestOfficialCommandsImport`，每次提交都跑；60 份模型说明里的 127 段启动命令全部认得出 → `make check-launch`；当天官方改了 106 份配方，平台取到新的，快照也换成了新的，拼出来的仍有 97% 一致。“新”指一年内发布，“官方”指关注的人不少于 1000 的机构发布的原版 | 真机：24 GB 的卡上 5 个模型不改参数就绪、返回结构化的 `tool_calls`（CPU 版的 vLLM 上，Qwen3-0.6B 按配方的参数返回了，见 `TestReal`）；U12 计时 |
| 2-K1 | 完成 | 指标令牌能取服务发现列表，不能访问别的接口，错的令牌被拒绝 → `TestPrometheusDiscovery`；用同一个令牌取列表，再逐个抓到两个节点 → `TestE2EPrometheus`；真正的 Prometheus 原样用安装指南里的配置，只换了地址，两个节点都是 `up` | — |
| 2-K2 | 完成 | 合规的沿用、不合规的换新的 → `TestRequestID`；响应头、错误信息、网关日志、转给引擎的、记录里是同一个编号，每一种失败停在哪一步、哪个副本，记录里没有请求的内容 → `TestRequestLog`；实时会话 → `TestSessionLog`；引擎日志里也是同一个编号 → 假引擎的测试；另用真的 vLLM v0.35.0（CPU 版，Qwen3-0.6B）经网关核对：编号一致，日志里搜不到提示词；一把密钥刷错误、同时有很多慢请求时，别人失败的照样记下 → `TestLogCaps`；上报后马上按编号查得到，别的项目的人看不到，401 只有管理员看得到 → `TestRequestLogs`、`TestPermissions`；断开后补上、重复上报不重复、太旧的不要 → `TestSaveRequests`；7 天后清掉 → `TestPartitionRetention`；外送 → `TestLogSinks`；命令行 → `TestEveryCommand`；页面 → `phase2.test.tsx`，看过桌面和手机宽度的截图 | SGLang 没有这个开关，记在需求池 |
| 2-K3 | 完成 | 服务发现列出节点、网关、控制面，令牌不对的拒绝，指标都有 → `TestPrometheusDiscovery`；整套环境里用同一个令牌逐个抓到两个节点、网关、控制面 → `TestE2EPrometheus`；标签里没有密钥、最终用户、请求编号和写错的服务名，删掉的服务不留序列 → `TestMeters`；推不到网关、连接还好好的 → 自己重连，新密钥生效 → `TestGatewayRecoversFromSilence`，很久没消息、版本没收到、旧版控制面三种情况 → `TestReconnectWhenBehind`；按默认间隔最多 20 秒发现版本不对，30 秒发现没有消息；一直生成不出快照时超过 2 分钟记事件，配置没变时时间照样前移、不误报 → `TestSnapshotStale` | Prometheus 的告警规则在 2-K4 |
| 2-K4 | 完成 | 照安装指南里的配置起一个真的 Prometheus，导入规则：每条都能算，一切正常时不告警；三张看板的每条查询都能执行，用到的指标都抓得到 → `TestE2EMonitoring`，合并后由 CI 跑；看板用了代码里没有的指标就失败（试过改一个指标名）、每条规则都有说明和测试 → `test/monitoring`；规则的语法，和每条规则什么时候告警、什么时候不告警 → `make monitoring`，每次提交都跑；备份时间、证书到期时间 → `TestPrometheusDiscovery`、`TestCustomCertificate`、`TestCertificateExpiry`；三张看板在 Grafana 13.2.9 里导入，浅色和深色都看过 | 假设备插件不报每个副本占的显存，这一项要在真机上看 |
| 2-K5 | 完成 | 不能是管理员，没写明项目的、列了项目又选全部的都拒绝；只看得到自己的项目，选“全部”的看得到以后新建的；最多两个令牌，过期的不占名额；不能登录，不出现在用户列表和项目成员里，在项目页改成员影响不到它；不能用来推理；审计日志里是它的名字 → `TestServiceAccounts`；停用、改角色、删除对下一个请求就生效，开着的事件流也断开（去掉重查，测试会失败）→ 同上；每个接口用运维和只读的服务账号各试一遍，一个项目的和全部项目的都试 → `TestPermissions`；没有登录、只靠环境变量反复 `yaihub apply`，每次都有改动，中间连续换两次令牌，没有一次失败 → `TestCLI/流水线`；页面在浏览器里看过 | — |
| 2-K6 | 完成 | 备份到目录和对象存储，再恢复出一套新的控制面：部署、密钥能用、凭据解得开，别人的公钥、没有私钥都解不开 → `TestBackupRestoreElsewhere`、`TestEncrypt`；官方的 age 命令（v1.4.0）解得开，文件一个不少。真的 MinIO 和 RustFS → `TestS3`。到点、错过、改时间、换时区各什么时候做 → `TestBackupDue`；写不进去时一条事件、10 分钟后再试、好了再发一条 → `TestBackupFailure`；旧的只留设定的几份，别的平台的和别的文件不动 → `TestBackupRestoreElsewhere`；换主以后新主接着按时做，不重复 → `TestBackupFailover`；写错时怎么说、谁能改 → `TestBackupSettings`、`TestPermissions`。命令行的加密、解密、演练 → `TestCLI`。大的表分段写出，引号里的换行不切错 → `TestBackupRestore`；300 万行、1.6 GB 的用量备份 5 秒、恢复 9 秒，内存 56 MB。安装包真的走了一遍：装一套、存到 MinIO、按 [恢复演练](../guide/ha.md#恢复演练) 恢复到另一套，用原来的密码登录，凭据都在，推送和定时备份是关的（2026-12-28）。页面 → `backup.test.tsx`，看过桌面和手机宽度、浅色和深色的截图 | — |
| 2-K7 | 完成 | **默认关** → `TestAccessLog`、`TestTrace`、`tracing.test.tsx`。**没有提示词和回答**：成功、失败、密钥不对的各来一遍，日志和追踪里都找不到提示词、最终用户、密钥 → `TestAccessLog`、`TestTrace`；真的链路里也搜过。**一条完整的链路**（2026-12-28）：真的 Jaeger 2.23 加 vLLM 0.35.0 的 CPU 版，调用方、网关的每一步、引擎的 `llm_request` 在同一条追踪里，流式和非流式都是；没抽中的请求，引擎也没有记。**延迟**：每个请求都写日志、都追踪，2,000 并发三轮合计，额外 p99 首 token 1.58 毫秒、每个 token 2.06 毫秒，零错误，一条没丢，见 [S-05](../spikes/s05-gateway-baseline.md)。标准输出写不动时请求照常 → `TestAccessLogStuck`；收集器坏了、拒绝、积压满了、网关退出时 → `TestTraceCollectorDown`；抽样、写错的 `traceparent`、没有密钥的人写不进去 → `TestTraceSampling`；换副本重试、排队各有一段 → `TestTraceRetry`、`TestTraceQueue`；实时会话有，外部来源收不到编号 → `TestTraceSessionsAndExternal`。开关、凭据、写错时怎么说、检查能否连上 → `TestAccessLogAndTracing`。**设置页**（2026-12-29）：用假数据在浏览器里看过，电脑和手机宽度、深色和浅色都正常，写错地址、保存、检查能否连上都走过 | SGLang 的参数只对照过 v1.0.1 的源码 |
| 2-K8 | 进行中 | **签名**（2026-12-29）：在 GitHub 上演练了一遍发布流程，镜像、每种架构的镜像、离线包和物料清单都签了；用指南里的命令在另一台机器上核对通过；身份不对、文件改过、`SHA256SUMS` 改过、没签过的都拒绝。**物料清单**：直接从镜像里读，节点镜像列出 211 项，Go、Python、系统软件都在。**外部代码到不了真机**：别的分支、拉取请求、推送、别的工作流、复制出去的仓库都不放行 → `TestRunnerAllows`；没有别的工作流用真机 → `TestWorkflowsKeepOffRealMachine`；用真的运行器试过，写了 `if: always()`、伪造环境变量的作业一步都没执行，只返回失败的写法会被绕过，所以没用。**冒烟的步骤**：`make offline` 用假的卡和假引擎走完装好、加入、部署、调用、卸载，80 秒；中途杀掉，下一次能自己收拾；有别人装的 yaihub 时不测，也不碰 | 还没有在真机上跑过，四个真的引擎也没有用它测过；机器定了用 67，等它空出来，见 [每晚的真机测试](../dev/nightly.md)。正式版本还没有签过，下一次发布时签 |
| 2-L1 | 完成 | 每个接口用四种角色、项目管理员、服务账号各试一遍 → `TestPermissions`；使用者看不到部署、节点、事件和别人的密钥，服务里没有副本和部署，只看得到自己的用量和请求记录 → `TestUserRole`、`TestUserRequestsHideReplicas`；项目管理员只管得到自己的项目，不能改自己的标记、不能把别的项目的服务给密钥，服务账号当项目管理员也一样 → `TestProjectAdmin`；默认角色加默认项目，没设默认角色时不能登录，重新登录后项目管理员的标记和“停用”还在 → `TestDefaultProjectsAndMarks`；体验页的请求带着本人的签名，签名不对、过期、项目不对的拒绝，守项目的上限，管理员也不例外 → `TestPerson`、`TestPersonSession`；升级前体验页的用量照样查得到 → `TestOldPlaygroundRows`；页面 → `roles.test.tsx`，看过桌面和手机宽度的截图 | 没有用公司自己的 LDAP 登录过；真的 OpenLDAP 见 2-B1 |
| 2-L2 | 完成 | 使用者自己建密钥、马上能用、用量算在自己头上，满 5 把、服务不在项目里、有效期太长的都说清楚，只碰得到自己的，续期后密钥不变，关掉自助后已有的不受影响，项目管理员只能收紧 → `TestMyKeys`；两个网关上，停用、移出项目、在项目里停用、30 天没登录，个人密钥都在 0.3 秒左右失效，恢复或登录后接着能用；删除用户后永久吊销，用量还在；应用密钥始终可用 → `TestPersonalKeysFollowPeople`；LDAP 里删掉的、三种停用标记、换了用户组的跟着改，12 个人一下子都查不到时先不动、确认后才停，连不上时保持原样，12 小时核对一遍 → `TestDirectoryCheck`；真的 OpenLDAP 和 AD 域控（Samba）上改名、停用、删掉以后，核对一次都跟上 → `TestLiveLDAP`、`TestLiveActiveDirectory`；命令行 → `TestEveryCommand`；页面、到期前 7 天提醒和续期 → `mykeys.test.tsx`，看过桌面和手机宽度的截图。“2 分钟调通”：真的控制面和网关，用浏览器从登录走到第一个请求返回，机器用时不到 1 秒，人要做 6 步：登录、新建、起名、创建、复制、粘贴 | 演练用的是本地账号，没有请真的新同事计时；没有连过公司自己的目录 |
| 2-L3 | 完成 | 真的控制面和两个网关，同时发请求：额度 300，一共放行 392，按标准最多可以超出 204 个；按 token 算的也一样；控制面重新当选后已用量不变，一个请求都不再放行；数据库拒绝保存几秒，之后一个不少 → `TestQuotaOneLedger`。只断开一个网关：剩 80 个时两边各放行 40 个左右，控制面重新当选后还替它留着，回来以后账是对的；移除后剩下的归连着的网关；正常退出的不用留 → `TestQuotaAwayGateway`；网关断线期间重启也接着算 → `TestQuotaOffline`；每分钟的限流也按这条规则留 → `TestLimitsWithAwayGateway`。中途断开的、响应里没有 `usage` 的、失败的、平台拒绝的各怎么算 → `TestWhatCounts`；`background: true` 拒绝 → `TestResponsesBackground`。谁能定哪一层、单独给一个人定、体验页也停、别的项目不受影响、用到 80% 只有一条事件、密钥换了项目历史不变 → `TestQuotaPeopleAndProjects`；换时区重算 → `TestQuotaZone`；升级前的用量算进去、能退回旧版 → `TestQuotaMigration`。OpenAI 官方 SDK 用默认的重试次数，额度用完时只发一个请求 → `go run ./test/compat quota`（2026-12-28，openai 2.38.0）。命令行 → `TestEveryCommand`；页面 → `quota.test.tsx`，看过桌面和手机宽度、浅色和深色的截图 | 按成本的额度在 2-L5。实时语音拿不到 token 数，按 token 设的额度管不到它 |
| 2-L4 | 完成 | 请求头、`safety_identifier`、`user`、表单、`metadata.user_id`、实时会话，各种先后、空的、写错类型的、太长的、带控制字符的；不统计、原样记、只记哈希三种都试；请求头不转给引擎 → `TestEndUser`。一把密钥一天超过 1 万个的合成“其他”，几个事务同时写也不超 → `TestEndUserCap`。真的控制面加网关：按最终用户汇总，只记哈希的用原来的值查得到，别的项目的人看不到，使用者不能按部署看，表格导不全时说清楚 → `TestEndUserUsage`；满 90 天删掉 → `TestPartitionRetention`。各种响应里缓存命中、推理怎么取，写错的不会比总数多 → `TestTokenDetails`。真的 vLLM v0.35.0（CPU 版，Qwen3-0.6B）经网关核对：同样的长提示词发两次，聊天、Responses、Anthropic、补全四种接口，流式和非流式，第二次都是 417 个里命中 384 个；开着思考时 60 个输出里推理 59 个，关掉思考是 0。数据库的增长量测了，写在 [安装指南](../guide/install.md#磁盘)。命令行 → `TestEveryCommand`、`TestCommandLine`；页面 → `usage.test.tsx`，看过桌面和手机宽度、浅色和深色的截图 | SGLang 的参数只对照过源码，没有在真机上看过。vLLM 的 Anthropic 接口不给推理的数，这一列会偏少 |
| 2-L5 | 完成 | 真的控制面加网关：没填单价时用量里是 0、CSV 没有成本这一列；填了以后按当时的单价算；改价、去掉单价以后，以前的成本不变；按服务、按最终用户看是同一个数；换时区从用量表重算后账本不变 → `TestCosts`。缓存命中的单独算、图片按张、失败的是 0、按估算的 token 数算 → `TestCost`、`TestQuotaCost`。按成本设项目额度：以前花的也算，用完返回 429 并写明多少钱，没填单价的服务和别的项目照常，用到 80% 有事件；货币只换标签；单价和额度写错时拒绝；YAML 提交两次第二次没有变化 → `TestCosts`。命令行 → `TestEveryCommand`；页面，包括哪个服务都没填单价时哪里都不出现“成本” → `cost.test.tsx`，看过桌面和手机宽度、浅色和深色的截图 | 引擎不报 token 数的语音服务算不出成本，记在 [backlog](backlog.md) |
| 2-L6 | 完成 | 两台节点的整套环境，每 20 毫秒来一个请求（2026-12-28）：强行杀掉主部署的引擎，200 毫秒内转到备用；把主部署的机器从网络上断开，3.2 秒后转到备用；主部署就绪后 0.4 秒内回来；断开以后发出的请求一个都没失败，断开那一刻引擎正在处理的分别失败了 9 个和 1 个 → `TestFaultFallback`。每 10 毫秒一个请求时也一样 → `TestFallbackSpeed`。没有副本、连不上、返回 503、几个备用依次试、备用不支持这个接口、开始返回以后断掉不转、请求本身有错不转 → `TestFallback`；实时会话满了、接着上一次的 Responses、上传的音色 → `TestFallbackSessions`、`TestFallbackPrevious`、`TestFallbackVoice`；一直没有请求时怎么算结束 → `TestFallbackQuiet`。真的控制面加网关：响应头写着由谁处理；开始和结束各一个事件，换主也不重复；服务状态、总览的提醒；用量按部署分开；还当着备用的部署不能删，也不能和服务分到两个项目；写错时说明原因；YAML 提交两次第二次没有变化 → `TestFallbackState`。命令行 → `TestCLI`；页面 → `fallback.test.tsx`，看过桌面和手机宽度、浅色和深色的截图 | 断电用断网代替，没有真的拔过电；从网络上看两者一样 |
| 2-L7 | 完成 | 假的外部来源走 https，数连进来的连接，不只数请求（2026-12-28）。没放行服务的项目、没放行密钥的项目、体验页、压测、不支持的接口：一个连接都没有 → `TestExternalApproval`；没有请求时也不去连 → `TestExternalQuiet`。发出去的逐字比对：只换了模型名，去掉四个字段（写成转义的、大小写不同的也去掉），八种自定义请求头和网址参数都没有，流式补上用量选项，Responses 补上 `store: false` → `TestExternalRequest`。只支持 https、不跟随跳转、十二种状态码各怎么办、10 秒后自己恢复 → `TestExternalFails`。自己的部署满了：没写 `onOverload` 的，放在分流里和备用里都是 0 个请求，写了的收得到；部署坏了时不写也去 → `TestExternalOverload`。月上限用完就停，转给备用，按模型的单价算成本 → `TestExternalLimit`；代理和内部 CA 用全局设置里的，改了马上生效 → `TestExternalEgress`。只有数据目录、没有令牌或令牌不对时读不出来，升级前的明文能读并马上换掉 → `TestSnapshotSealed`。真的控制面加网关：写错时说明原因、谁能看谁能改、收回放行马上生效、还在用的不能删、删项目就收回、YAML 提交两次第二次没有变化、网关只拿到在用的 → `TestExternalProviders`；用量和成本记在它头上、网关的数据目录里搜不到凭据和地址、状态和事件、数据库和日志里没有凭据 → `TestExternalTraffic`。命令行 → `TestCLI`；服务、体验、我的密钥、用量四处都标明“会发到外部” → `external.test.tsx`，看过桌面和手机宽度、浅色和深色的截图 | 只和假的外部来源对过，没有连过真的云厂商：要有人提供账号。响应里的错误说明原样转给调用方，对方在里面写了什么管不到 |
| 2-L8 | 完成 | 各起一个官方镜像放在网关前面，用 OpenAI 官方 SDK 走对话、流式、工具调用（流式和非流式，带结果再问）、向量；最终用户写在 `user` 里和写在请求头里都试，停掉网关后数它记下的用量，8 个请求都分得出是谁 → `go run ./test/compat litellm`、`go run ./test/compat newapi`（2026-12-28，LiteLLM v1.115.1，new-api v1.0.0-rc.53）。配置和指南里写的一样，见 [接在 LiteLLM、new-api 后面](../guide/behind-gateway.md) | 要拉镜像，没有放进 CI；升级它们时手工再跑 |
| 2-M1 | 完成 | 假引擎能同时处理 100 个，来 400 个（2026-12-28）：不设上限时，400 个全部转给引擎，首 token p95 从 0.2 秒变成 1.3 秒；上限设成 100 时，处理 200 个、拒绝 200 个，同时处理的最多 100 个，首 token p95 还是 0.2 秒，拒绝的 p95 用 27 毫秒，带 `Retry-After` → `TestOverload`。真的控制面加两个网关，400 个调用方不停地发：同时处理的最多 100 个；断开一个网关以后也是 → `TestOverloadShared`。排满、调用方断开、改上限、不排队、去备用和别的部署、新副本接上、轮到时副本坏了、实时会话和压测不受限 → `TestQueue`、`TestQueueElsewhere`、`TestQueueReplicas`、`TestQueueRetry`、`TestQueueExempt`；排队不算“没有新内容” → `TestQueueIdle`。谁能改、写错时怎么说、改上限不产生新修订、YAML 提交两次第二次没有变化 → `TestOverloadSettings`；建议值，没有压到头的不给 → `TestInflightAdvice`；开始和结束各一个事件，被拒绝的不算错误、不占额度 → `TestOverloadEnds`、`TestOverloadShared`。整套环境里在跑着的部署上打开：副本没有重启，来 40 个处理 16 个、拒绝 24 个 → `TestE2EOverload`。没有打开时，网关多花的时间和改之前一样，首 token 中位数都多 2.4 毫秒；打开后多 2.7 毫秒（`test/perf/gateway`，2,000 个并发）。页面 → `overload.test.tsx`，看过桌面和手机宽度、浅色和深色的截图；命令行 → `TestEveryCommand`；告警规则 → `make monitoring` | 真机上还没试过建议值准不准，等 67 空出来 |
| 2-M2 | 完成 | 一把密钥排了 50 个，另一把只来 1 个，下一轮就轮到它；三级都排满、一直过载时，前 26 个里高 16 个、普通 8 个、低 2 个 → `TestQueueFair`。两个网关、其中一个排满：上限是 1、2、3、20 时，从另一个进来的 5 个请求都在 0.2 秒内处理完，那时前一个还排着几十到几百个，同时处理的从没超过上限 → `TestQueueTwoGateways`。“高”只有管理员能设，设好的项目管理员可以留着 → `TestOverloadSettings`；个人密钥的由项目管理员改，本人改不了 → `TestMyKeys`；页面和命令行同上 | — |
| 2-M3 | 进行中 | 20 段对话同时进行、每段 5 轮，两个假引擎：从第 2 轮起命中 85%–89%，默认的选法 65%–73%；换过副本的对话 0–4 段，默认 14–20 段（跑了 45 次，2026-12-28） → `TestPrefixTalk`。两个网关、平均每个副本 16 个请求，开头冷热差得很多：1 分钟里最忙的副本是平均的 1.21 倍 → `TestPrefixBalance`；三个人用两个副本，试 2,000 次都没有换过 → 同一个测试。各接口取哪一段、长文字截到 4,000 个字符、只加后面几轮时不变 → `TestPrefixKey`；几个网关算的一样，增减副本、改权重时只动相应的比例 → `TestPrefixStable`；副本坏了、满了、在排队时按固定的顺序去下一个，好了回来 → `TestPrefixElsewhere`。算一次开头，8 KB 的请求 6 微秒，200 KB 的 0.13 毫秒。设置传到网关、写错时怎么说、命中率只算最近 1 小时 → `TestRoutingSettings`；命令行 → `TestEveryCommand`；页面 → `phase2.test.tsx`，看过桌面和手机宽度、浅色和深色的截图 | 真机两个副本的命中占比，和首 token p95 比“按负载”低多少，等 67 空出来 |
| 2-M4 | 完成 | 每条规则按分钟推着时间走，不用真的等：负载翻倍后 60 秒内开始加，直接加到需要的个数；降下来满 15 分钟才减，一次 1 个，隔 5 分钟 → `TestAutoscale`。只有几个长请求时先停空闲的，有请求的排空到做完 → `TestAutoscaleLongRequests`；每 5 分钟起伏一次、连着 2 小时，只加不减 → `TestAutoscaleSwing`；卡不够时加到放得下的个数，不排队，别的部署照样放得下，腾出来以后自动加上 → `TestAutoscaleShort`；更新时不动，新修订起不来时按旧修订照常加减 → `TestAutoscaleRollout`；有网关断开、压测、调优、刚换主控制面时不减 → `TestAutoscaleBlind`；时间表到点生效，按设置的时区 → `TestAutoscaleSchedule`、`internal/cron`；几个部署分流时，排队的请求按权重算 → `TestQueuedByDeployment`。真的控制面、两个网关和假引擎（一分钟缩成一秒）：加到 3 个，断开一个网关时不减，重连后减到 1 个，一个 45 秒的长请求从头到尾没有被打断 → `TestAutoscaleLive`。每次加减的事件写着依据 → 以上各个测试。谁能改、写错时怎么说、不产生新修订、打开后不能手动改副本数、YAML 来回不变 → `TestAutoscaleSettings`、`TestCheckAutoscale`；命令行 → `TestEveryCommand`；页面 → `autoscale.test.tsx`，看过桌面和手机宽度、浅色和深色的截图（2026-12-28） | — |
| 2-M5 | 完成 | 停止后卡空出来，副本数、温备、自动扩缩都留着，改设置不会让它启动，启动后照原样恢复；重复停止或启动时说明原因 → `TestStopAndStart`。更新到一半时停，新旧副本都停；副本数是 0 的启动 1 个 → `TestStopWhileUpdating`。命令行 → `TestCLI`。详情页和列表的确认框、列出在用它的服务、“扩缩”不再接受 0 → `stop.test.tsx` | 都用假引擎测的，还没有在真机上停过 |

## 长稳测试

做法和通过的标准见 [长稳测试](../dev/soak.md)。在 67 上跑，用假引擎，不占显卡。

| 轮次 | 时长 | 结果 |
|---|---|---|
| 试跑 1，2026-12-28 | 17 分钟，20 次故障 | **没通过**，发现第一个问题 |
| 试跑 2，2026-12-28 | 17 分钟，20 次故障 | 通过，但看记录发现了第二个问题。之后把标准收紧：有的故障期间，一个请求都不能失败 |
| 试跑 3，2026-12-28 | 17 分钟，21 次故障 | 通过。3.2 万个请求；不该影响推理的 12 次故障，期间没有一个请求失败，也没有误判失联；不在故障期间的失败是 0 |
| 正式 | 72 小时 | 进行中 |

发现的两个问题都会影响线上，都已修好：

- **数据库重启后，网关再也收不到新配置**（PR #12）。控制面丢掉主实例身份时，网关的连接没有真正断开。网关看着还连着，但新密钥一直 401，副本列表也不再更新，直到网关或控制面重启。现在连接会马上断开重连。测试：`TestGatewayAfterReelection`。
- **控制面停住过，恢复后误判全部节点失联**（PR #13）。网关跟着摘掉全部副本，4 个请求报 503。现在给节点时间重连，见 [02](../design/02-architecture.md#故障处理)。测试：`TestControlPlaneStallKeepsServing`、`TestNodeLossTiming`、`TestFaultControlPlaneFrozen`。

## 压测逐条

| 完成标准 | 怎么验证的 |
|---|---|
| 自动找上限 | 端到端：并发 1 → 2 → 4 → 8 → 6 → 5 → 复测 4，安全容量是并发 4。假引擎同时只处理 4 个请求，结果相符。每秒 10.2 个请求，首 token P95 26 ms；并发 8 时吞吐不变，首 token P95 420 ms |
| 固定请求率 | 端到端：要求每秒 5 个，实测 5.15 个 |
| 固定并发 | `TestBenchmarkControls`；端到端 `TestBenchmarkCancel` 用这个模式启动 |
| 合成负载、线上流量形状 | 端到端各跑一次。流量形状用的是前一次压测期间网关记下的线上请求 |
| 每档的各列 | 端到端每档都有；`TestSummarize` 核对口径，`TestBenchmarkAuto` 核对没有空列 |
| 可以取消 | 端到端 `TestBenchmarkCancel`：真实容器运行中取消，120 毫秒停下，没有残留容器和文件，副本恢复 |
| 副本先摘出 | 端到端：两次压测期间 850 个线上请求，0 个失败。`TestBenchmarkAuto`：压测流量不进用量和流量形状，临时密钥结束后返回 401 |
| 中断 | `TestBenchmarkInterrupted`（副本重启）；`TestBenchmarkAfterRestore`（恢复备份或重启后，库里“进行中”的压测标为失败） |
| 权限 | `TestBenchmarkInterrupted`：别的项目的人看不到、不能操作 |

### 三个压测工具

| 工具 | 实际跑过什么 | 结果 |
|---|---|---|
| GuideLLM v0.9.0，官方镜像 | 对话：端到端；向量：直接对假引擎 | 对话见上；向量 143 个请求，0 出错 |
| vLLM v0.35.0，官方 CPU 镜像 | 识别、重排：直接对假引擎 | 各 30 个请求，0 出错，结果都用我们的代码解析并重算过 |
| vLLM-Omni v0.34.0，**不是官方镜像** | 合成：在 vLLM 镜像里装同版本的 Python 包，直接对假引擎 | 10 个请求，0 出错，已解析。2026-12-25 又用官方镜像压过真实模型，见 2-I3 |

## 常用模型逐个

2026-12-27 至 28 日，一张 RTX 3090（24 GiB），vLLM v0.35.0，从 ModelScope 下载。每个模型都用平台推荐的配置原样部署，调用一次，再压满。有“均衡”档的用“均衡”，没有的用“省资源”。

误差是估算占用减实际峰值，正数表示高估。并发按每个请求用满上下文算。

| 模型 | 结果 | 上下文 | 估算 / 峰值（GiB） | 误差 | 估算并发 / 引擎报的 |
|---|---|---|---|---|---|
| Qwen3-0.6B | 就绪 | 32K | 21.6 / 22.1 | −2% | 5.3 / 5.67 |
| Qwen3-8B | 就绪 | 32K | 21.6 / 21.6 | 0% | 1.0 / 1.11 |
| DeepSeek-R1-0528-Qwen3-8B | 就绪 | 32K | 21.6 / 21.6 | 0% | 1.0 / 1.09 |
| Qwen3-14B-AWQ | 就绪 | 32K | 21.6 / 21.3 | +1% | 2.1 / 2.05 |
| gemma-4-E4B-it | 就绪，能看图 | 32K | 22.75 / 21.9 | +4% | 不估算 / 7.31 |
| gpt-oss-20b | 就绪（改过平台后） | 32K | 21.6 / 21.7 | −1% | 不估算 / 7.41 |
| Qwen3-VL-8B-Instruct | 就绪，能看图（改过平台后） | 8K | 21.6 / 20.1 | +8% | 1.5 / 1.81 |
| whisper-large-v3-turbo | 就绪 | — | 4.0 / 4.0 | +1% | — |
| bge-m3 | 就绪（改过平台后） | — | 2.15 / 1.85 | **+16%** | — |
| bge-reranker-v2-m3 | 就绪（改过平台后） | — | 2.15 / 1.79 | **+20%** | — |
| Qwen3-Embedding-0.6B | 就绪（改过平台后） | 32K | 6.5 / 6.4 | +1% | — |
| Nanbeige4.3-3B | **起不来** | 32K | 21.6 / — | — | — |

整卡独占时引擎会用满约九成显存，所以这几行的误差小，主要看并发估得准不准。

- **gpt-oss-20b** 第一次误报放不下：`original/` 里是同一份权重，被算了两遍。已改。
- **Qwen3-VL-8B-Instruct** 第一次推荐 16K 上下文，差 0.2 GiB 起不来。看图的预留和共享时的余量都加大了，见设计 [15](../design/15-easy-deploy.md#怎么算)、[16](../design/16-modalities.md#其他)。
- **Nanbeige4.3-3B** 要执行仓库里的代码，默认不信任。现在下载之前就会提醒。
- **Qwen3-Embedding-0.6B** 第一次起不来：引擎要按最大长度 32K 预留 3.5 GiB KV 缓存，平台没有算。已改。
- **bge** 两个模型第一次估成 4.5 GiB：文件是 32 位，引擎按 16 位加载；而且是编码器结构，没有 KV 缓存。已改。剩下的差距主要是换算成比例时的余量，在小模型上显得大。

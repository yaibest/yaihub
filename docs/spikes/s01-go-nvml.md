# S-01 go-nvml 的覆盖范围

**结论：可以用。设计要用的调用，go-nvml 全部有。ADR 0004 成立。**
先核对了 API、用官方模拟库测过；2026-12-24 在三台 GeForce 机器上实测，见下面的“真机结果”。

日期：2026-12-23。版本：go-nvml v0.13.5-1。模拟库：自带的 dgxa100、dgxh100、dgxh200、dgxb200。

## 支持表

| 项目 | go-nvml 调用 | 结论 |
|---|---|---|
| UUID、型号、显存、PCI 地址 | `GetUUID`、`GetName`、`GetMemoryInfo_v2`、`GetPciInfo` | 支持 |
| 算力架构 | `GetCudaComputeCapability` | 支持 |
| 驱动和最高 CUDA 版本 | `SystemGetDriverVersion`、`SystemGetCudaDriverVersion_v2` | 支持 |
| PCIe 与 CPU 拓扑 | `GetTopologyCommonAncestor` | 支持 |
| NVLink 是否互通 | `GetP2PStatus`（NVLink）、`GetNvLinkState`、`GetNvLinkRemotePciInfo` | 支持 |
| NUMA 节点 | `GetNumaNodeId` | **不用**。它只对显存本身是 NUMA 节点的平台有效；改读主机 `/sys/bus/pci/devices/<地址>/numa_node` |
| MIG | `GetMigMode`、`GetMigDeviceHandleByIndex` | 支持，第 1 阶段只识别、不分配 |
| ECC 计数 | `GetTotalEccErrors`、`GetMemoryErrorCounter` | 支持 |
| 显存行重映射 | `GetRemappedRows` | 支持；A100 之前的卡返回“不支持”，插件按“没有这一项”处理 |
| 已用显存 | `GetMemoryInfo_v2` | 支持。**不用** `GetMemoryInfo`：它把驱动保留的约 500 MiB 也算作已用 |
| Xid 事件 | `EventSetCreate`、`GetSupportedEventTypes`、`RegisterEvents`、`EventSetWait` | 支持。只能注册这张卡支持的事件，否则整个注册失败；没有 ECC 的卡不能带 ECC 事件 |
| 降频原因 | `GetCurrentClocksEventReasons` | 支持 |
| 利用率、温度、功耗、频率 | 同名调用 | 支持 |
| Fabric Manager 状态 | `GetGpuFabricInfo` | 支持 |

没有需要 DCGM 或 Python 插件补的项。

## 做法

- 设备插件是独立进程。NVML 调用卡住时杀掉插件进程重启，节点代理不受影响。
- 每次调用的超时由节点代理控制：盘点 30 秒，健康和分配 10 秒，指标 5 秒。
- NVIDIA 插件要用 `CGO_ENABLED=1` 编译，运行时动态加载主机的 `libnvidia-ml.so.1`；没有驱动时返回明确的错误，不会崩溃。

## 真机结果

2026-12-24，只读运行插件，与同一时刻的 `nvidia-smi` 对比：

| 机器 | 驱动 | 结果 |
|---|---|---|
| 1 × RTX 5070 Ti | 580.95.05 | 一致 |
| 1 × RTX 4090 D | 580.105.08 | 一致 |
| 4 × RTX 5090，两个 CPU 插槽 | 580.95.05 | 一致，包括卡之间的连接和 NUMA 节点 |

- 对比了 UUID、型号、总显存、已用显存、温度、频率、PCI 地址、算力架构、驱动版本、降频原因、每个进程的显存。功耗是瞬时值，相差不到 1 瓦。
- 发现并修好两个问题：已用显存偏高约 500 MiB；没有 ECC 的卡收不到 Xid。修好后已用显存相差不到 1 MiB，三台都能注册 Xid 事件。

## 还没验证

真实发生的 Xid 事件；数据中心卡（ECC、行重映射、NVLink、MIG、Fabric Manager），包括 NVLink 断链时的返回。对应任务 1A-D2 的真机部分。

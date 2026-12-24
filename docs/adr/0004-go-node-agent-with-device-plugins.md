---
status: accepted
supersedes: ADR 0002 中“节点代理用 Python”的部分
---

# 节点代理用 Go 主进程，设备检测拆成插件进程

节点代理改用 Go 编写。主进程负责连接控制面、调和期望清单、管理容器、网络、指标、日志和模型下载。设备的盘点、健康检查和注入方式交给独立的**设备插件**进程，每次调用都设超时。NVIDIA 插件用 Go 内置，基于官方的 [go-nvml](https://github.com/NVIDIA/go-nvml)；其他厂商的插件可以用任何语言编写，包括用 Python 调用 [gpustack/runtime](https://github.com/gpustack/runtime)。设备注入容器优先采用 CDI 标准。

做这个改变有两个原因：

1. **稳定性。** 节点代理最大的风险是调用显卡驱动时崩溃或卡住，而这在显卡掉线时很常见。这类调用必须和主进程隔离，与用什么语言无关。
2. **当初的理由已经变弱。** 选 Python 是为了复用 gpustack/runtime 的国产卡检测，但第一版只做 NVIDIA，NVIDIA 有官方 Go 绑定，Docker SDK 也是 Go 写的。改成 Go 后，第一版整个项目只用一种语言。

详细分析见 [14 节点代理的实现方式](../design/14-agent-runtime.md)。

## Considered Options

- **全部 Python，单进程**（原方案）：一个模块出错就拖垮整个节点代理。
- **Python 主进程加工作子进程**：稳定性可以做好，但项目仍有两种语言，长期运行的内存增长和依赖链问题依然存在。

## Consequences

- 模型下载器**不用 Go 实现**：节点代理镜像内置一个 Python 环境，Go 主进程把下载器作为子进程调用，使用 Hugging Face 和 ModelScope 的官方 SDK（2026-12-23 确定，见 `docs/design/14-agent-runtime.md` 第 7 节）。排队、限速、校验、写清单仍由 Go 负责。以后用 Python 写的设备插件也运行在这个环境里，每个插件一个虚拟环境。
- 节点代理容器的资源上限调整为 4 个 CPU 核、4 GiB 内存（可配置），包括它调用的子进程。
- 接入国产卡就是写一个设备插件。插件接口要在第 1 阶段定稳定，即使第一版只有 NVIDIA 一个插件。
- go-nvml 覆盖健康检查所需的全部项目，已由 [S-01](../spikes/s01-go-nvml.md) 确认；真机上的数值待核对。

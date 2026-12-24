---
status: 部分被取代——“节点代理用 Python”已由 ADR 0004 取代；“控制面和网关用 Go”仍然有效
---

# 控制面和网关用 Go，节点代理用 Python

控制面要做成单文件部署，网关要承载大量流式响应和实时语音长连接，这两部分用 Go。节点代理要检测多家厂商的加速卡，每家的检测都要调用厂商 C 库；现成且覆盖 11 家厂商的实现 [gpustack/runtime](https://github.com/gpustack/runtime)（Apache-2.0）是 Python，用 Go 逐家重写的成本很高。所以节点代理用 Python，以容器镜像分发，节点上不需要安装 Python。两边通过 gRPC 接口定义隔开。

## Considered Options

- **全部用 Python**：贡献者多，可以复用的库也多，但网关的长连接性能和单文件部署都不如 Go。
- **全部用 Go**：只做 NVIDIA 时完全可行（NVIDIA 有官方 Go 绑定），但每支持一家国产卡都要自己写绑定。等到决定不做国产卡时，可以重新评估这条。

## Consequences

- 项目里有两种语言，CI 和贡献指南都要覆盖两套工具链。
- 依赖由竞争项目维护的 gpustack/runtime：要锁定版本，必要时 fork。
- 第一阶段第一周要先做技术验证：确认 gpustack/runtime 的接口能满足设备检测和容器启动的需要。

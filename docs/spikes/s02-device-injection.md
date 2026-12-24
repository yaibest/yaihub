# S-02 设备注入方式

**结论：默认用 CDI，最低要求 Docker 25。Docker 没开 CDI 时退回按 UUID 指定（等同 `--gpus device=<UUID>`）。**

日期：2026-12-23。环境：docker:dind 四个版本，设备用自己写的 CDI 文件模拟（没有真卡）。

| Docker | CDI | 实测 |
|---|---|---|
| 25.0.5 | 默认关闭。`daemon.json` 里写 `{"features":{"cdi":true}}` 并重启后可用 | 通过 |
| 27.5.1 | 同上 | 通过 |
| 28.5.2 | 默认开启 | 通过 |
| 29.10.2 | 默认开启 | 通过 |

- 四个版本里，容器都只看到分配给它的设备，看不到同一份 CDI 文件里的其他设备。

## 对设计的影响

- 设备插件的“分配”调用返回 CDI 设备名，例如 `nvidia.com/gpu=<UUID>`；同时返回设备请求，供没开 CDI 时使用。
- 接入前检查：Docker 低于 25 时拒绝；25–27 没开 CDI 时提示，不拒绝。
- NVIDIA 的 CDI 文件由 `nvidia-ctk cdi generate` 生成。

## 真机结果

日期：2026-12-24。环境：4 × RTX 5090，Docker 29.2.1，没有 CDI 文件，所以走按 UUID 指定的方式。

- 引擎容器里 `nvidia-smi -L` 只列出分配的那张卡，UUID 一致。
- 容器不是特权模式；CPU 和内存绑在这张卡所在的 NUMA 节点上。
- **这种方式会执行镜像自带的驱动检查**（`NVIDIA_REQUIRE_CUDA`），见 [S-04](s04-engines.md#驱动与-cuda-版本)。

## 还没验证

用真实的 NVIDIA CDI 文件时的完整流程，以及设备名写错会怎样报错。对应任务 1A-D3。

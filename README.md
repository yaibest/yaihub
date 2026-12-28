# yaihub

开源的大语言模型、语音识别、语音合成部署平台。把多台 GPU 机器组织起来，用推理引擎的**官方镜像**运行模型，通过统一的 OpenAI 兼容接口对外服务。

- **引擎出新版，当天就能用。** 平台不判断模型是否支持，引擎不打补丁；换个镜像标签就行。
- **控制面停了，推理不停。** 网关是独立进程，按本地快照继续转发和鉴权；节点代理失联时不动任何容器。
- **失败时直接告诉你原因。** 引擎日志自动归类，给出建议，能一键按建议重试。
- **看到的命令就是执行的命令。** 每个副本都能看到等价的 `docker run`。

> **状态：开发中，还没有正式验收；目前只有供试用的预发布版 `v0.1.0-rc.1`。** 全部逻辑用模拟的加速卡和引擎测试过；vLLM 和 SGLang 在 RTX 5090 等消费级显卡上用小模型跑通过，详见 [验证记录](docs/plan/verification.md)。

## 开始使用

| 我想 | 看 |
|---|---|
| 十分钟跑通第一个模型 | [快速开始](docs/guide/quickstart.md) |
| 正式安装、升级、备份、离线安装 | [安装与运维](docs/guide/install.md) |
| 运行多个控制面，坏一台不停 | [控制面高可用](docs/guide/ha.md) |
| 部署大语言模型 | [大语言模型](docs/guide/deploy-llm.md) |
| 部署语音识别、语音合成 | [语音模型](docs/guide/deploy-speech.md) |
| 前面放 LiteLLM、new-api，对外收费 | [接在 LiteLLM、new-api 后面](docs/guide/behind-gateway.md) |
| 生成和修改图片 | [图片生成模型](docs/guide/deploy-image.md) |
| 用平台还没内置的引擎或新版本 | [新增引擎版本](docs/guide/add-engine.md) |
| 副本起不来、请求报错 | [排查失败](docs/guide/troubleshoot.md) |

## 没有显卡也能试

需要 Docker、Go、Node.js 和 pnpm：

```bash
make images   # 构建镜像
make dev      # 起一套完整环境：控制面、网关、两个各有 4 张模拟加速卡的节点
make dev-down
```

开发说明见 [docs/dev](docs/dev/README.md)，设计见 [docs/design](docs/design/README.md)，计划见 [docs/plan](docs/plan/README.md)。

## 与同类项目的对比

还没有实测，暂不下结论。要在 NVIDIA 机器上按 [实测清单](docs/design/09-phase0-evaluation.md) 测过 GPUStack 和 Xinference 之后再补。

## 许可证

[Apache-2.0](LICENSE)

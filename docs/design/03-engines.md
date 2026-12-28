# 03 引擎与引擎版本

## 原则

- 引擎版本只是数据：一份 YAML 描述“用哪个镜像、需要什么硬件、怎么启动、怎么判断就绪、怎么读指标”。
- 平台不认识模型，只认识引擎版本。
- 内置引擎版本放在仓库的 `catalog/engines/` 目录里，随安装包分发，离线也能用。用户随时可以新增自己的引擎版本，或者在部署时直接改镜像标签。
- 目录不用等平台发版就能更新，见 [更新目录](#更新目录)。

## 引擎版本格式

```yaml
kind: EngineVersion
engine: vllm                       # 所属引擎
title: vLLM                        # 界面上的名字和说明（可选）
description: 通用大语言模型引擎
name: v0.35.0                      # 版本名，只是名字，平台不拿它比较大小
version: 0.35.0                    # 引擎的版本号（可选），只用来判断够不够新，能不能跑官方配方要求的模型
image: vllm/vllm-openai:v0.35.0    # 换版本通常只改这一行；创建修订时解析并固定为摘要
command: []                        # 覆盖镜像入口（可选），vllm 镜像入口已是 vllm serve

requires:                          # 硬件兼容性，调度时检查（示例值，按镜像实际情况填写）
  cuda: "13.0"                     # 能运行这个镜像的最低 CUDA 版本；节点驱动支持的最高 CUDA 版本不能低于它
  compute_capabilities: ["8.0", "8.9", "9.0"]

args:                              # 每个成员都有的参数
  - --model={{model_path}}
  - --served-model-name={{served_name}}
  - --host={{bind_addr}}
  - --port={{port}}
  - --api-key={{api_key}}
  - --enable-prompt-tokens-details # 用量里写上命中缓存的 token 数

layout_args:                       # 并行布局到参数的映射，只写布局里大于 1 或为真的项
  tp: --tensor-parallel-size={{tp}}
  pp: --pipeline-parallel-size={{pp}}
  dp: --data-parallel-size={{dp}}
  ep: --enable-expert-parallel

multi_node:                        # 跨节点成员的额外参数（第 2 阶段）
  all: ["--nnodes={{nnodes}}", "--node-rank={{node_rank}}", "--master-addr={{master_addr}}", "--master-port={{dist_port}}"]
  non_leader: [--headless]         # 非 0 号成员追加
  serve_from: leader               # 哪些成员对外提供推理接口：leader（0 号）或 all
  dp:                              # 只按数据并行拆到多台时，改用这一组（可选）
    all: ["--data-parallel-size-local={{local_dp}}", "--data-parallel-address={{master_addr}}", "--data-parallel-start-rank={{start_rank}}", "--data-parallel-rpc-port={{dist_port}}", --data-parallel-hybrid-lb]
    serve_from: all                # 每台机器各自对外服务

aliases:                           # 合并参数时视为同一个参数
  --tensor-parallel-size: [-tp]

params:                            # 控制台参数表单的字段（可选）；不写就只有文本框
  - key: context_length            # 换引擎和预设靠它对应，见下面的“参数表单”
    title: 上下文长度
    help: 单个请求最多多少 token
    flag: --max-model-len
    type: tokens                   # tokens、int、float、bool、enum、text
    suggest: [auto, "8192", "32768"]
    sized: true                    # 取值由卡决定：用官方命令部署时，由平台重新算，不照抄

import:                            # 怎样认出这个引擎的启动命令（可选）
  commands: [vllm serve]
  needs: []                      # 命令里有这些参数才像它；vllm-omni 的启动命令也是 vllm serve，靠 --omni 区分
  model: [--model]
  code_args: [--tool-parser-plugin, --middleware, --worker-cls]   # 会加载别的代码，要用户勾选信任；示例没有列全
  ignore_args: [--allowed-local-media-path]   # 官方命令里要去掉的参数
  ignore_env: [VLLM_USE_RUST_FRONTEND]        # 官方命令里要去掉的环境变量：会改变下面声明的指标和接口

remote_code_args: [--trust-remote-code]  # 部署打开 trustRemoteCode 时追加（可选）

memory_budget_args:                # 共享设备时追加的参数（可选）；不提供则不支持显存预算
  - --gpu-memory-utilization={{memory_fraction}}
memory_overhead: 2Gi               # 额外显存（可选）：上面的参数管不到的部分，换算前先从预算里减掉；部署可以改

cache_dirs: [/root/.cache/vllm/torch_compile_cache]  # 存放编译结果的目录（可选），重启时保留，见 13“编译缓存”
env: {}
shm_size: 16Gi

progress_markers:                  # 引擎日志里的标志，用于判断启动阶段（需按版本核对）
  loading_weights: "Loading weights"
  weights_loaded: "Model loading took"

ready:
  http: /health
  timeout: 10m                     # “就绪”阶段的超时；加载权重的超时按权重大小估算

warmup:                            # 就绪后先发一个请求再接流量（可选）
  path: /v1/chat/completions
  body: '{"model":"{{served_name}}","messages":[{"role":"user","content":"hi"}],"max_tokens":1}'

metrics:
  path: /metrics
  map:                             # 换算成平台统一指标，供负载均衡、卡死检测和控制台使用
    waiting: vllm:num_requests_waiting
    running: vllm:num_requests_running
    kv_usage: vllm:kv_cache_usage_perc
    ttft_seconds: vllm:time_to_first_token_seconds
    generated_tokens: vllm:generation_tokens_total   # 卡死检测用；名字需按版本核对

endpoints:                         # 网关只透传这里列出的推理接口，其他路径一律拒绝
  - chat
  - completions
  - embeddings
  - rerank
  - transcriptions
  - realtime
  - responses                      # 第 2 阶段
  - messages                       # Anthropic Messages，第 2 阶段
                                   # 图片引擎写 images：生成和编辑两个接口

devices: [nvidia]                  # 适用的设备厂商
architectures: [Qwen3ForCausalLM]  # 已知支持的模型架构（可选），只用于提示

adapters:                          # 怎样加载 LoRA 适配器（可选）；不写就不支持
  args: [--enable-lora, --lora-modules]             # 有适配器时加一次
  each: ["{{adapter_name}}={{adapter_path}}"]       # 每个适配器加一组，紧跟在 args 后面
  model: "{{adapter_name}}"                         # 请求里用哪个 model 值选中它

voices:                            # 引擎的音色接口（可选）；不写就不支持上传音色
  path: /v1/audio/voices           # GET 列表，POST 上传，DELETE <path>/<名字>
  list: uploaded_voices            # 列表响应里数组的字段名
  form: { name: name, audio: audio_sample, consent: consent, text: ref_text }
```

### CUDA 版本怎么填

`requires.cuda` 写**能运行的最低版本**，不是镜像里的版本。同一个 CUDA 大版本内，新镜像能在旧驱动上运行，所以内置的 CUDA 13.2、13.4 镜像都写 `13.0`，实测见 [S-04](../spikes/s04-engines.md#驱动与-cuda-版本)。

镜像自带的版本检查（`NVIDIA_REQUIRE_CUDA`）按镜像里的版本算，会误拦消费级显卡。写了 `requires.cuda` 就由平台检查，并给容器设 `NVIDIA_DISABLE_REQUIRE=1` 关掉镜像的检查；没写时保留镜像自己的检查。部署里可以覆盖这个环境变量。

### 占位符

| 占位符 | 含义 |
|---|---|
| `{{model_path}}` | 模型缓存挂进容器后的路径，固定为 `/model` |
| `{{served_name}}` | 副本对外的名字，固定为部署名；网关会把调用方的服务名改写成它 |
| `{{bind_addr}}` | 节点的数据面地址 |
| `{{port}}` | 节点代理分配的推理端口 |
| `{{api_key}}` | 节点代理为这个副本生成的随机引擎密钥，网关转发时带上 |
| `{{tp}}` `{{pp}}` `{{dp}}` | 并行布局里的张量、流水线、数据并行度 |
| `{{device_count}}` | 这个成员分到的设备数 |
| `{{nnodes}}` `{{node_rank}}` | 副本的成员数和本成员的编号 |
| `{{local_dp}}` `{{start_rank}}` | 按数据并行拆开时，本成员负责几份、从第几份开始 |
| `{{master_addr}}` `{{dist_port}}` | 0 号成员的地址和分配给这个副本的分布式通信端口 |
| `{{memory_fraction}}` | 显存预算减去额外显存，再除以设备总显存，保留两位小数 |
| `{{memory_fraction_free}}` | 显存预算减去额外显存，再除以启动前空闲的显存，保留两位小数；SGLang 的 `--mem-fraction-static` 这样算 |
| `{{adapter_name}}` `{{adapter_path}}` | 适配器名和它在容器里的目录，只能在 `adapters` 里用 |
| `{{env.NAME}}` | 部署里设置的环境变量 |

设备可见性和设备注入（按 UUID 分配，优先用 CDI 标准）由节点代理和设备插件处理，引擎版本里不用写。

### 部署里的参数怎么合并

最终参数 = 引擎版本的 `args` + 按并行布局生成的 `layout_args` + 跨节点时的 `multi_node` 参数 + 部署里填写的额外参数。

- 额外参数**原样透传，不做校验**。 唯一的例外是 `remote_code_args` 里的参数：直接写会被拒绝，必须用 `trustRemoteCode: true`，让这个决定看得见。
- 与平台生成的参数重复时，以部署为准。判断“重复”时会考虑 `aliases` 里声明的别名，例如 SGLang 的 `--tp-size` 和 `--tensor-parallel-size` 是同一个参数。
- 并行相关参数的名字会随引擎版本变化，由每个引擎版本自己维护映射，平台代码里不写死任何参数名。

### 参数表单

`import` 描述怎样认出这个引擎的启动命令，用于 [从命令导入](15-easy-deploy.md#从命令导入) 和 [官方配方](15-easy-deploy.md#6-官方配方和命令直接部署)；不写时只能按镜像名认。其中 `code_args`、`ignore_args`、`ignore_env` 只管从命令和官方配方带来的内容；用户自己写在 `args` 里的，照旧原样透传。

`params` 描述控制台表单里有哪些常用参数。表单只是 `args` 的另一种显示，存下来的仍是 `args`，设计见 [15](15-easy-deploy.md#4-参数表单和预设)。

| 字段 | 含义 |
|---|---|
| `key` | 用途的名字，同一引擎内不重复。平台认识的有 `context_length`、`max_concurrency`、`performance_mode`，推荐配置会用；其余随便起 |
| `title`、`help` | 界面上的名字和说明 |
| `flag` | 真实参数名，以 `-` 开头。缩写按 `aliases` 识别 |
| `type` | `tokens`、`int`、`float`、`bool`、`enum`、`text` |
| `options` | `enum` 的取值和名字 |
| `suggest` | 建议值，点一下填进去 |
| `min`、`max` | 建议范围，超出只提示 |
| `inverted` | 只用于 `bool`：参数的含义和 `key` 相反，例如用 `--disable-x` 表示 `x` |
| `portable` | 默认 `true`。含义和别的引擎不完全相同的写 `false`，换引擎时不带过去 |
| `sized` | 取值由卡决定的写 `true`，例如上下文长度、并发、单批 token 数、显存占比。`layout_args`、`memory_budget_args` 里的参数不用标，一律由平台算 |

### LoRA 适配器

部署用 `adapters: [{name, model}]` 列出适配器，`model` 的写法与主模型相同；服务的目标可以写 `adapter` 指定其中一个。控制面与节点代理的约定：

- **下发**：`DesiredMember.spec_json` 的 `adapters` 里是已固定版本的模型引用。
- **下载**：每个适配器在 `Manifest.models` 里有自己的任务，标识是 `wire.ModelID(model)`，与主模型走同一套下载。主模型和全部适配器都缓存完整后才能启动。
- **挂载**：适配器的缓存目录只读挂载到 `/adapters/<name>`（`catalog.AdapterMount`）；来源是 `local` 时直接挂载 `model.id` 这个节点路径。
- **参数**：`catalog.BuildArgs` 会加上，节点代理不用处理。
- **清理**：运行中的成员用到的适配器缓存不能删。适配器不做热备。

修改适配器会产生新修订并滚动更新；还有服务在用的适配器不能去掉。

## 额外依赖：派生镜像

部署可以声明额外的 Python 包和系统软件（版本号必须写明），平台在引擎镜像基础上构建派生镜像，按内容哈希命名、可复用。详见 [14 节点代理的实现方式](14-agent-runtime.md#5-给模型安装额外的包)。

```yaml
extras:
  pip: [transformers==4.57.1]
  apt: [ffmpeg]
```

## 内置引擎版本（第一阶段）

| 引擎 | 镜像示例 | 启动方式 | 主要接口 |
|---|---|---|---|
| vLLM | `vllm/vllm-openai:v0.35.0` | 镜像入口 `vllm serve`；跨节点用多进程方式（`--nnodes --node-rank --master-addr`，不需要 Ray） | 对话、补全、向量、重排、语音识别、实时语音 |
| SGLang | `lmsysorg/sglang:v1.0.1` | `python3 -m sglang.launch_server --model-path … --tp-size …`；跨节点用 `--nnodes --node-rank --dist-init-addr` | 对话、补全、向量 |
| vLLM-Omni | `vllm/vllm-omni:v0.34.0`（官方镜像，入口为空，要写 `command`） | `vllm serve … --omni` | 语音合成、全模态对话 |
| vLLM-Omni 图片生成 | 同上 | 同上，另写一份，原因见 [16](16-modalities.md#3-生成图片) | 生成、编辑图片 |
| 自定义 | 用户的镜像 | 用户填写 | 用户声明 |

- SGLang 的指标映射：`waiting: sglang:num_queue_reqs`、`running: sglang:num_running_reqs`、`kv_usage: sglang:token_usage`。
- 上面的 vLLM 和 SGLang 指标名、并行和跨节点参数名都已在源码中核对过；新增内置版本时要重新核对。
- vLLM-Omni 的语音合成分两个阶段，各用各的显存，所以显存预算写成按阶段的参数。**它的运行数、排队数和 token 数都不准，不映射**，原因见 [S-04](../spikes/s04-engines.md#vllm-omni-v0340)。
- 指标可以只映射一部分。没有 `running` 和 `generated_tokens` 就不做卡死检测；没有 `waiting` 和 `running`，网关按在途请求数选副本；控制台里显示“—”。
- vLLM 跨节点时 `--master-port` 默认 29501，数据并行默认 29500；同一台机器上有多个副本时必须用 `{{dist_port}}` 覆盖，否则会冲突。

## 更新目录

不用等平台发版，就能得到新的引擎版本、模型配方、诊断规则和压测工具。

| 内容 | 从哪里更新 | 怎么保证可信 |
|---|---|---|
| 引擎版本、内置的模型配方、诊断规则、压测工具 | 项目发布的目录，一个签名过的文件 | 验签，默认关闭；列出改了什么，管理员确认后才生效 |
| [官方配方](15-easy-deploy.md#从哪里取) | 引擎项目的网站，每天一次 | 不验签，所以只当作建议：每次部署都要人确认，也影响不了已有的部署 |

- 没有外网时，两种都能用 `yaihub catalog import <文件>` 或控制台导入。目录仍然要验签，所以要先在设置里填公钥。
- 已有的部署保存了自己的快照，更新目录不影响它们。
- 填了地址以后每天检查一次。有新内容时在引擎页提示，不自动生效，也不自动下载镜像。

目录文件是 `{payload, signature}`：`payload` 是一段 JSON 原文，写着发布时间 `released` 和各个文件的原文 `files`；`signature` 是对它的 Ed25519 签名。规则：

| 情况 | 怎么办 |
|---|---|
| 比现在用的旧 | 拒绝。旧目录的签名也是对的，不拒绝的话，别人能用它换回有问题的版本 |
| 有平台读不懂的内容 | 整份拒绝，提示先升级平台 |
| 有平台不认识的类别 | 跳过，写明跳过了什么 |
| 引擎版本 | 逐个新增或更新，不删除。已有同名的自定义版本时跳过 |
| 配方、诊断规则、压测工具 | 整类替换：顺序也有意义，不能只补几条。目录里没写的类别不动 |
| 平台升级或重启 | 安装包自带的和更新来的，哪个新用哪个。自带的时间写在 `catalog/RELEASED`，由 `make generate` 更新 |

诊断在节点上做，所以更新来的规则随清单发给节点。节点代理自带的更新，或读不懂清单里的规则时，用自带的。

[预设](15-easy-deploy.md)不在目录里：它决定平台自己怎么推荐，跟着程序走。

## 模型识别（只提示，不拦截）

创建部署时，控制面读取模型的 `config.json` 等元数据，得到：

- **类型**：对话、向量、重排、语音识别、语音合成。用于预选引擎和接口。
- **架构名**：例如 `Qwen3ForCausalLM`。如果所选引擎版本的注册表里找不到这个架构，显示提示“该版本可能不支持，仍可尝试启动”。
- **大小**：估算显存需求，用于预填并行布局和给出“可能显存不足”的提示。
- **注意力头数**：张量并行度不能整除注意力头数时（例如 3 张或 6 张卡），提示“大概率启动失败”。

以上都只是提示。识别失败（例如私有格式）也照样可以部署。

## 失败诊断

副本失败时，节点代理读取容器的日志，按规则归类，保存最多 200 行：最后一段，加上最早一处报错的前后文。引擎有多个进程时，根因在最早的报错里，后面多是其他进程跟着退出。

规则也是数据，放在 `catalog/diagnosis/`，更新办法见 [更新目录](#更新目录)。

| 归类 | 典型日志特征 | 给用户的建议 |
|---|---|---|
| 显存不足 | `CUDA out of memory`、`OutOfMemoryError` | 增加每副本设备数，或减小 `--max-model-len`；共享卡的部署改为调大显存预算 |
| 镜像拉取失败 | Docker 拉取错误、`manifest unknown` | 检查镜像名、标签、镜像地址改写规则、镜像仓库凭据 |
| 模型下载失败 | 401、403、`gated repo`、磁盘已满、校验不通过 | 配置访问令牌或镜像站、清理模型缓存、重新下载 |
| 派生镜像构建失败 | 找不到包、版本冲突、编译失败 | 检查额外依赖的版本号和安装源 |
| 架构不支持 | `not supported`、`Unrecognized model` | 换更新的引擎版本，或换引擎 |
| 驱动不匹配 | `driver version is insufficient` | 换与节点驱动匹配的镜像；调度时本应已发现，出现说明 `requires` 填得不对 |
| CUDA 无法初始化 | 系统未就绪类错误，常见于 NVSwitch 机器 | 检查 Fabric Manager 是否正常运行 |
| 分布式初始化失败 | NCCL 超时、连接被拒绝 | 检查多机通信网卡、RDMA 配置、成员之间的端口是否互通 |
| 设备故障 | 设备插件报告 Xid 错误、ECC 错误、掉卡 | 这张卡已被标记为故障，副本会换卡重启，需要管理员处理硬件 |
| 参数错误 | `unrecognized arguments`、`error: argument` | 显示出错的参数，提示检查额外参数 |
| 端口占用 | `address already in use` | 自动换端口重试，一般无需处理 |
| 工作进程意外退出 | `Worker proc … died unexpectedly`、`Subprocess … crashed`，日志里没有更具体的原因 | 检查主机内存是否不足，或有没有人结束了进程；反复出现时检查加速卡 |
| 被强制结束 | 退出码 137 或 143，日志里没有更具体的原因 | 检查有没有人手动停掉容器，或主机内存不足 |
| 启动超时 | 某个启动阶段超时 | 显示卡在哪个阶段；大模型可调大超时 |
| 未归类 | 以上都不匹配 | 显示最早和最后的报错，引导查看完整日志 |

**重试规则**：

- 一般失败：按 10 秒、30 秒、60 秒间隔自动重试 3 次，仍失败则停止，诊断结果保留在副本上。
- 设备故障：**不在同一组卡上重试**。故障卡被标记后，副本重新调度到健康的卡上。
- 卡死：优先换卡；没有别的空闲卡时，在原来的卡上重启，否则只有一台机器时永远起不来。卡有没有坏，由设备健康检查判断。
- 只有健康的卡才会在失败后释放回资源池。

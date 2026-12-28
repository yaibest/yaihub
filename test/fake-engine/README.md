# 假引擎

模拟 vLLM v0.35.0 的 HTTP 接口、启动日志和指标，不需要显卡。行为依据见 [S-04 报告](../../docs/spikes/s04-engines.md)。

- 参数与 `vllm serve` 相同；不认识的参数会像 vLLM 一样报错退出。
- 启动完成前，端口拒绝连接；完成后 `/health` 返回 200。
- `/metrics`、`/health` 和管理接口不需要密钥，`/v1` 下的接口需要。
- 引擎版本配置：[engine.yaml](engine.yaml)。镜像：[fake-engine.Dockerfile](../../deploy/images/fake-engine.Dockerfile)。
- 在 Go 测试里可以直接用 `engine.New(engine.Config{…})` 作为 `http.Handler`。

## 环境变量

| 变量 | 作用 | 默认值 |
|---|---|---|
| `FAKE_START_DELAY` | 加载权重的时间，例如 `30s` | 0 |
| `FAKE_LOAD_STEPS` | 加载过程打印几次进度 | 1 |
| `FAKE_FAIL` | 加载后按这种失败退出，见下 | — |
| `FAKE_FAIL_PORTS` | 只有分到这些端口（逗号分隔）时才失败，用于测试换端口重试 | — |
| `FAKE_FAIL_TIMES`、`FAKE_STATE_DIR` | 只失败前 N 次；次数记在后者指向的可写目录里 | — |
| `FAKE_TTFT` | 首个 token 的延迟 | `20ms` |
| `FAKE_TOKEN_INTERVAL` | 两个 token 的间隔，调大就是慢速流式输出 | `10ms` |
| `FAKE_TOKENS` | 默认生成多少个 token；请求的 `max_tokens` 更小时以请求为准 | 16 |
| `FAKE_MAX_RUNNING` | 同时运行的请求数，超出的排队 | 不限 |
| `FAKE_KV_USAGE`、`FAKE_PREEMPTIONS` | 上报的 KV 缓存使用率（0 到 1）、抢占次数 | 0 |
| `FAKE_HANG` | `1`：一开始就卡死，接受请求但不产出 token，`/health` 正常 | — |
| `FAKE_HANG_AFTER` | 处理 N 个请求后卡死 | — |
| `FAKE_STAMP` | `1`：流式的每个 token 写成 ` @<Unix 纳秒>`，用于测量转发延迟 | — |
| `FAKE_503` | `1`：推理接口一律返回 503 | — |
| `FAKE_PREFILL_PER_TOKEN` | 每个输入 token 的处理时间。提示词逐个处理，长提示词会挡住后面的请求 | 0 |
| `VLLM_ENABLE_RESPONSES_API_STORE` | `1`：保存 Responses 的历史，`previous_response_id` 才能用；与 vLLM 同名、同样默认关闭 | — |

`FAKE_FAIL` 的取值与 `catalog/diagnosis/default.yaml` 中来源为 container 的规则代码相同：`disk_full`、`port_in_use`、`driver_mismatch`、`cuda_init`、`oom`、`host_oom`、`bad_argument`、`remote_code`、`unsupported_arch`、`missing_package`、`dist_init`、`worker_died`、`killed`，另有 `unknown`（不匹配任何规则）。`host_oom` 会真的占满容器的内存上限；没有设上限时直接以 137 退出。

## 运行中切换

| 信号 | 作用 |
|---|---|
| `SIGUSR1` | 切换卡死，例如 `docker kill -s USR1 <容器>` |
| `SIGUSR2` | 切换 503 |

## 其他模拟

- **LoRA**：`--enable-lora --lora-modules 名字=路径 …`。路径不存在时报错退出；加载后每个名字都能当 `model` 用。
- **Responses 与 Messages**：`/v1/responses`、`/v1/messages`，流式和非流式都有用量。
- **缓存命中**：带 `--enable-prompt-tokens-details` 时，和以前的请求开头相同的部分算命中，写进用量。只在内存里记，重启后清空。
- **工具调用**：用户消息里写 `[[tool:名字 {"参数":1}]]`，引擎就调用这个工具；请求必须声明过它。
- **音色**：`/v1/audio/voices` 上传、列出、删除。音色只在内存里，重启后丢失，与真实引擎一样。

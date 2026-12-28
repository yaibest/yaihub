# 兼容测试

用真实的客户端访问网关，检查协议是否兼容。每条命令自己启动两个假引擎和一个网关，不需要控制面、数据库和显卡，也不读写你自己的客户端配置。

| 命令 | 测什么 | 需要 |
|---|---|---|
| `go run ./test/compat agents` | OpenAI Agents SDK 0.29.0：Responses 和对话接口的非流式、流式、工具调用；`previous_response_id` 回到原副本 | `uv`，首次运行要联网 |
| `go run ./test/compat quota` | OpenAI SDK 2.38.0，重试次数用默认值：额度用完时立刻报错，不重试 | `uv`，首次运行要联网 |
| `go run ./test/compat claude` | Claude Code：普通对话，读文件并复述（工具调用），两种传密钥的方式 | 已安装 `claude` |
| `go run ./test/compat litellm` | LiteLLM v1.115.1 在前面：对话、流式、工具调用、向量；每个请求都分得出最终用户 | Docker、`uv`，首次运行要联网。镜像约 600 MB |
| `go run ./test/compat newapi` | new-api v1.0.0-rc.53 在前面，测的一样 | Docker、`uv`，首次运行要联网 |
| `go run ./test/compat dify` | Dify 官方插件 OpenAI-API-compatible 0.0.93 的模型代码：凭据校验、非流式、流式、工具调用 | `uv`，要联网 |
| `go run ./test/compat serve 0.0.0.0:8000` | 只启动服务，手工用其他客户端测试 | |

假引擎收到 `[[tool:工具名 {"参数":"值"}]]` 时会调用这个工具，收到工具结果后会复述它。

## 在完整的 Dify 里测

`dify` 命令只覆盖插件的模型代码。下面是在完整的 Dify 里手工确认的步骤，**还没有运行过**：

1. 按 Dify 1.21.0 的官方文档启动：在它的 `docker` 目录执行 `cp .env.example .env && docker compose up -d`，打开 `http://localhost/install` 创建管理员。
2. 在本仓库运行 `go run ./test/compat serve 0.0.0.0:8000`，记下打印的服务名和密钥。
3. 在 Dify 的插件市场安装 **OpenAI-API-compatible**。
4. 在“设置 → 模型供应商”里添加模型：类型 LLM；模型名填服务名；API endpoint URL 填 `http://host.docker.internal:8000/v1`（Linux 上填主机的内网地址）；API Key 填密钥；Completion mode 选 Chat；Function calling 选 Tool Call。保存成功就说明凭据校验通过。
5. 新建聊天助手应用，选这个模型，发“你好”。应看到逐步出现的“词0 词1 …”。
6. 新建 Agent 应用，加上“当前时间”工具，在对话里按上面的格式让它调用这个工具（工具名以 Dify 界面显示的为准）。回复应以“工具结果：”开头。

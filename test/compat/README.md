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
| `go run ./test/compat dify-app` | 一整套 Dify 1.21.0：装插件、添加模型、聊天助手、Agent 调用工具 | 先启动 Dify，见 [下面](#在完整的-dify-里测) |
| `go run ./test/compat serve 0.0.0.0:8000` | 只启动服务，手工用其他客户端测试 | |

假引擎收到 `[[tool:工具名 {"参数":"值"}]]` 时会调用这个工具，收到工具结果后会复述它。

## 在完整的 Dify 里测

`dify` 命令只覆盖插件的模型代码。`dify-app` 在一整套 Dify 里走一遍：建管理员、从插件市场装 **OpenAI-API-compatible**、添加模型、建一个聊天助手和一个 Agent 应用，各聊一句。它只用 Dify 控制台自己的接口，和手工点一样。

先启动一套新的 Dify（1.21.0，镜像约 5 GB，要 4 GB 内存；只听本机地址）：

```bash
git clone --depth 1 --branch 1.21.0 https://github.com/langgenius/dify.git && cd dify/docker
cp .env.example .env
printf 'EXPOSE_NGINX_PORT=127.0.0.1:28280\nEXPOSE_NGINX_SSL_PORT=127.0.0.1:28643\n' >> .env
cat > docker-compose.override.yaml <<'EOF'
services:
  plugin_daemon: # 模型由它去调用。Linux 上要写明主机的地址；调试端口默认对外开放，改成只听本机
    extra_hosts: ["host.docker.internal:host-gateway"]
    ports: !override ["127.0.0.1:25003:5003"]
EOF
docker compose up -d
```

再回到本仓库：

```bash
DIFY_URL=http://127.0.0.1:28280 go run ./test/compat dify-app
```

每次都要一套没有建过管理员的 Dify。测完在 `dify/docker` 里执行 `docker compose down -v`，会连数据一起删掉。

用自己的 Dify 时，手工添加模型照这样填：类型 LLM；模型名填服务名；API endpoint URL 填网关地址加 `/v1`；API Key 填密钥；Completion mode 选 Chat；Function calling 选 Tool Call。

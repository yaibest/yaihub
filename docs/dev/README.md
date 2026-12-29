# 开发

规则见 [AGENTS.md](../../AGENTS.md) 和 [工程规范](../plan/engineering.md)。

## 准备

Go（版本见 `go.mod`）、Node.js 24、pnpm、uv、Docker、golangci-lint。

```bash
make tools      # 安装代码生成工具到 .bin
make build      # 编译全部程序
make test       # 单元测试和集成测试，会自动起一个测试用的 PostgreSQL
make lint
make generate   # 改了 api/openapi、api/proto 或 catalog 之后运行
```

## 整套环境

```bash
make images && make dev
```

控制台在 `https://127.0.0.1:28080`，网关在 `http://127.0.0.1:28000`。两个节点都是 docker:dind 容器，碰不到本机的 Docker。

- 先添加假引擎：控制台“引擎” → “新增版本”，粘贴 `test/fake-engine/engine.yaml`。
- 节点上有一个测试模型：来源 `local`，路径 `/data/models/demo`。
- 注入故障：改节点容器里的 `/var/lib/yaihub/fake.json`，字段见 `test/fake-device-plugin/main.go`；引擎的故障见 [假引擎](../../test/fake-engine/README.md)。

只开发控制台时，`cd web/console && pnpm dev:mock`，不需要后端。

## 测试

| 命令 | 内容 |
|---|---|
| `make test` | 控制面、网关、调度、引擎目录 |
| `go test -tags integration -timeout 30m -parallel 4 ./internal/node` | 真实的节点代理，在 dind 里 |
| `make e2e` | 整套系统，从 YAML 到推理请求 |
| `make faults` | 故障注入 |
| `make services` | 登录、告警邮件和日志外送接上真的服务：OpenLDAP、Samba 的 AD 域控、Keycloak、Loki、OpenTelemetry Collector、syslog-ng、Mailpit |
| `make real MODEL_DIR=<Qwen3-0.6B 的目录>` | 引擎换成 CPU 版的真 vLLM：用官方 SDK 测三种接口、工具调用、LoRA，核对用量。不用显卡 |
| `make offline` | 没有外网的机器里，用离线安装包装好、部署、调用、卸载 |
| 每晚的真机测试 | 见 [每晚的真机测试](nightly.md) |
| `make soak` | 72 小时长稳，见 [长稳测试](soak.md) |
| `YAIHUB_SCALE=large go test ./internal/controlplane -run Scale` | 模拟 200 个节点 |
| `test/perf/gateway` | 网关延迟，方法见 [S-05](../spikes/s05-gateway-baseline.md) |
| `tools/scan.sh` | 物料清单和漏洞扫描 |

没有 Docker 也想模拟很多节点时，用 `test/simnode/cmd`。加上 `--card "NVIDIA H200" --card-memory 141` 就当作这种卡，用来看推荐配置。

## 其他

- [设备插件接口](../design/plugin-api.md)
- [发布](release.md)
- [版本兼容](compatibility.md)
- [威胁模型](threat-model.md)
- [漏洞处理记录](vulnerabilities.md)
- [易用性测试步骤](usability-tests.md)

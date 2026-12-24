# 新增引擎版本

**引擎出了新版，不用等平台更新。** 有三种做法，从简单到完整。

## 只换镜像

参数没变时，直接在部署里写镜像，其余沿用已有的引擎版本：

```yaml
engine: vllm
engineVersion: v0.35.0
image: vllm/vllm-openai:v0.36.0
```

## 新增一个版本

控制台“引擎” → 选一个版本 → “新增版本”。会复制上一版的配置，通常只需要改 `image` 和 `name`。

也可以用 YAML，格式见 [引擎版本格式](../design/03-engines.md#引擎版本格式)：

```bash
./yaihub apply -f my-engine.yaml
```

## 接入平台没有内置的引擎

任何提供 HTTP 接口的镜像都可以。最少只要写这些：

```yaml
kind: EngineVersion
engine: my-engine
name: v1
image: registry.example.com/my-engine:v1
args: ["--model={{model_path}}", "--port={{port}}", "--host={{bind_addr}}"]
ready: { http: /health, timeout: 10m }
endpoints: [chat]
```

| 不写会怎样 | |
|---|---|
| `metrics` | 没有引擎指标，不能检测卡死，也没有“接近上限”提示 |
| `layout_args` | 多卡部署时要自己在 `args` 里写并行参数 |
| `{{api_key}}` | 引擎端口只靠主机防火墙保护，没有第二道密钥 |

引擎里的 Python 依赖不全时，用部署的 `extras` 补，平台会构建派生镜像。

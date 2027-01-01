# 07 接口

## 推理接口（网关，默认端口 8000）

配置了证书时是 HTTPS，否则是 HTTP；安装脚本的 `--cert`、`--key` 用来配置企业证书。

与 OpenAI 兼容，调用方用任意 OpenAI SDK，只改 `base_url` 和 API 密钥。

| 路径 | 用途 |
|---|---|
| `GET /v1/models` | 列出可访问的服务 |
| `POST /v1/chat/completions` | 对话 |
| `POST /v1/completions` | 补全 |
| `POST /v1/embeddings` | 向量 |
| `POST /v1/rerank` | 重排 |
| `POST /v1/audio/transcriptions` | 语音识别 |
| `POST /v1/audio/speech` | 语音合成 |
| `POST /v1/images/generations` | 按文字生成图片 |
| `POST /v1/images/edits` | 按文字和参考图修改图片，用表单提交 |
| `WS /v1/realtime` | 实时语音 |
| `POST /v1/realtime/client_secrets` | 用 API 密钥换短期令牌，给浏览器用 |
| `POST /v1/responses` | Responses 接口；接续对话的规则见 [05](05-gateway.md#识别服务名) |
| `POST /v1/messages` | Anthropic Messages 接口，另有 `/v1/messages/count_tokens`，它只算一个请求，不算 token |
| 其他路径 | 只有引擎版本在 `endpoints` 里声明过才透传；引擎的管理接口一律不透传 |

```bash
curl https://gateway:8000/v1/chat/completions \
  -H "Authorization: Bearer $YAIHUB_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model": "qwen4", "messages": [{"role": "user", "content": "你好"}]}'
```

## 管理接口（控制面，默认端口 8080，HTTPS）

REST 风格，路径前缀 `/api/v1`，控制台和命令行都只用这套接口。

| 资源 | 路径 | 主要操作 |
|---|---|---|
| 节点 | `/nodes` | 列表、详情、封锁、排空、维护、移除、连通性检查、验收 |
| 节点加入令牌 | `/node-tokens` | 创建（返回一次性加入命令） |
| 设备 | `/nodes/{name}/devices` | 列表、指标、健康状态、标记为故障或恢复 |
| 模型 | `/models` | 模型版本列表、缓存分布、下载任务、预热、固定、导入、删除 |
| 引擎 | `/engines` | 列表 |
| 引擎版本 | `/engines/{engine}/versions` | 增删改查 |
| 目录 | `/catalog`、`/engines/refresh` | 看是哪天的、有没有新内容；更新分两步：先返回改动和摘要，带上摘要再请求一次才生效。见 [更新目录](03-engines.md#更新目录) |
| 部署 | `/deployments` | 增删改查、停止、启动、扩缩、回滚 |
| 修订 | `/deployments/{name}/revisions` | 列表、对比 |
| 副本 | `/deployments/{name}/replicas` | 列表（含成员）、重启、日志（WebSocket）、诊断 |
| 服务 | `/services` | 增删改查、调整分流权重、备用目标、单价 |
| 音色 | `/voices` | 上传（表单）、列表、详情（含谁用过）、删除、下载音频（运维和管理员） |
| API 密钥 | `/api-keys` | 应用密钥：创建（指定归属人、有效期、可访问的服务）、修改、吊销、用量；个人密钥也列在里面。`/me/api-keys`：自己的个人密钥，新建、续期、吊销、定额度，什么角色都能用；`/me/usage`：自己还剩多少额度（第 2 阶段）。见 [17](17-distribution.md#3-自助密钥) |
| 凭据 | `/secrets` | 创建、更新、删除；值只写不读（1a 基本功能，1b 增加轮换） |
| 企业账号登录 | `/auth/methods`、`/auth/oidc/login`、`/auth/oidc/callback`、`/auth/oidc/exchange` | OIDC 授权码加 PKCE；LDAP 账号直接用 `/login`。见 [登录](#企业账号登录第-2-阶段) |
| 登录 | `/login`、`/me` | 安装时生成 `admin` 的初始密码，在日志里只打印一次，首次登录必须修改；登录后得到 24 小时有效的会话令牌，控制台和命令行通用；连续输错 5 次锁 1 分钟；忘记密码时在控制节点上运行 `yaihub reset-password` |
| 用户与角色 | `/users` | 管理员、运维、只读（1b）、使用者（第 2 阶段），见下表 |
| 服务账号 | `/service-accounts` | 增删改查；`/service-accounts/{name}/tokens` 建令牌（明文只返回一次）、吊销。只有管理员能用（第 2 阶段）。见 [19](19-observability.md#5-服务账号) |
| 项目 | `/projects` | 增删改查、成员、卡数配额、限额、额度、可用的资源池；`/projects/{name}/members/{user}` 加人、减人、停用、设为项目管理员，`/projects/{name}/self-service` 打开或关掉密钥自助，`/projects/{name}/person-quota` 定每个人的额度，这三个项目管理员也能用；`/projects/{name}/move` 把对象移进来（第 2 阶段）。见 [项目](#项目第-2-阶段) |
| 审计日志 | `/audit-logs` | 查询、导出（1b）。用 `limit` 和 `offset` 分页，符合条件的总数在响应头 `X-Total-Count` 里 |
| 资源池 | `/pools` | 增删改查、节点归属、池级配置（第 2 阶段） |
| 压测 | `/benchmarks` | 创建、查看报告、停止（第 2 阶段） |
| 自动调优 | `/tunings` | 先看计划（`dryRun`）、开始、停止、把一组参数用上（第 2 阶段） |
| 容量 | `/deployments/{name}/capacity`、`/capacity-profiles` | 余量、扩容建议、容量档案（第 2 阶段） |
| 模型配方 | `/recipes` | 按模型推荐的启动参数，只用来预填（第 2 阶段）。解析器的名字只对照过引擎源码 |
| 官方配方 | `/recipes/upstream` | 有多少份、什么时候更新的；`/refresh` 马上更新，`/import` 用文件整份换掉 |
| 外部来源 | `/external-providers` | 增删改查，只有管理员能写；放行哪些项目、月上限、单价（第 2 阶段）。见 [17](17-distribution.md#外部来源) |
| 网关 | `/gateways` | 连着的和断开的；移除不会再回来的（第 2 阶段）。见 [限流](05-gateway.md#限流) |
| 事件 | `/events` | 按对象和时间查询，支持订阅 |
| 用量 | `/usage` | 按密钥、服务、项目、使用人、部署、最终用户和时间汇总与导出；`groupBy` 选按什么分，总行数在响应头 `X-Total-Count` 里。导出一次最多 20 万行，超过时返回 400，不会悄悄少给 |
| 请求记录 | `/requests` | 失败的和慢的请求，按编号、服务、部署、密钥、使用人、时间查；没记下来的条数在 `omittedFailed`、`omittedSlow` 里。见 [19](19-observability.md#3-请求记录访问日志追踪)（第 2 阶段） |

角色能做什么：

| 角色 | 能做什么 |
|---|---|
| 使用者 | 看自己项目的服务，用体验页，看自己的用量和请求记录。别的一律没有权限 |
| 只读 | 使用者的全部，加上查看除审计日志和用户以外的全部内容，运行连通性检查 |
| 运维 | 只读的全部，加上部署、服务、模型、引擎版本的修改，节点的封锁、排空、维护、验收，标记设备 |
| 管理员 | 全部，包括添加、移除、升级节点，API 密钥、凭据、用户、设置、审计日志 |

**项目管理员**不是角色，是项目成员身上的标记：什么角色都能当，能管这个项目的成员和 API 密钥。细则见 [17](17-distribution.md#2-两种新的权限)。

修改操作返回完整的新对象；所有对象都带 `version` 字段，更新时用它做乐观锁，避免两个人同时改把对方的修改覆盖掉。版本对不上时返回 409 和代码 `stale`，重新加载即可；其他冲突（例如名字被占用）的代码是 `conflict`。

### 项目（第 2 阶段）

部署、服务、API 密钥、凭据、音色、压测各属于一个项目。

- **看得见什么。** 角色是全局的，项目成员关系决定能看到和修改哪些对象。管理员看到全部。看不到的对象一律返回 404；它占了名字时，只说“这个名字已被占用”。
- **共用的东西。** 节点、模型、引擎由全部项目共用。卡被看不到的项目占用时，只显示“其他项目在用”。运维可以封锁、排空任何节点，会影响别的项目的副本。
- **归属。** 创建时确定；不写时，只属于一个项目的人用自己的项目，其他人用 `default`。之后只有管理员能移动。
- **移动。** 一次移动在一个事务里完成，不重启副本。服务和它的部署、部署和它的凭据、音色和它限定的服务，必须在同一个项目里，所以要一起移。
- **密钥。** 不写服务，就是能访问自己项目的全部服务。只有管理员能让密钥访问别的项目的服务。
- **升级。** 已有的对象和用户都归入 `default`。

**卡数配额**只数正占着卡的副本，温备副本也算。超出时副本等待，并写明“已用 / 上限”；它不会预留卡。更新时，被替换的旧副本不重复计算，配额不够就先停后起。调小配额不会停掉运行中的副本。

### 企业账号登录（第 2 阶段）

- **OIDC**：授权码加 PKCE，检查 `state` 和 `nonce`。浏览器回来时地址里只有一次性代码，1 分钟内换成会话令牌。命令行 `yaihub login --sso` 用本机的回环地址接收。
- **LDAP**：先用查找账号找到用户，再用用户自己的密码绑定。只支持 `ldaps://`，或 `ldap://` 加强制 StartTLS；空密码直接拒绝。
- **用户组映射**：每次登录按映射更新角色和项目，多条匹配时取最高的角色。没有匹配时用默认角色和默认项目；默认角色为空就拒绝登录。手工加的成员关系不受影响；项目管理员的标记和“停用”分开存，也不受影响。
- **本地管理员始终可以登录**，至少保留一个启用的。企业账号不能接管同名的本地账号，也不能在 yaihub 里改密码和角色。
- 用户在公司那边被移出用户组后，已有的登录最多还能用 24 小时；要立即生效，请停用这个用户。

### 持续推送的格式

- **事件**：`GET /events?watch=true` 是 SSE。每条是 `id: <编号>` 加 `data: <一个 Event 的 JSON>`；先补发符合条件的旧事件，再推新的。每 15 秒有一行注释保活。
- **副本日志**：WebSocket，子协议 `yaihub`。每条消息是一个 `LogLine` 的 JSON；`[yaihub]` 开头的行是平台自己的提示。浏览器不能给 WebSocket 设请求头，会话令牌放在第二个子协议里。

### 指标的名字和单位

单位随 `MetricSeries.unit` 返回。查询范围超过 60 分钟时，数据是每分钟一个点。

| 对象 | 名字 | 单位 | 标签 |
|---|---|---|---|
| 部署 | `requests` | 次/秒 | |
| | `errors` | 次/分钟 | |
| | `ttft` | 毫秒 | `quantile` |
| | `kv_usage` | % | `replica` |
| | `waiting`、`running` | 个 | `replica` |
| | `tokens` | token/秒 | `replica` |
| 节点 | `cpu_percent`、`disk_used_percent` | % | |
| | `memory_bytes` | 字节 | |
| | `rx_bytes_per_second`、`tx_bytes_per_second` | 字节/秒 | |
| 加速卡 | `device_utilization` | % | `device`、`uuid` |
| | `device_memory_bytes` | 字节 | 同上 |
| | `device_temperature` | °C | 同上 |
| | `device_power_watts` | 瓦 | 同上 |

其他接口里的 `ttft*`、`latency*` 都是毫秒；`EngineStats.kvUsage` 是 0–1；`Device.utilization` 是 0–100。

## 声明式 YAML

控制台的每个操作都能用 YAML 表达。示例：

```yaml
kind: Deployment
name: qwen4-35b-a3b
model:
  source: huggingface          # huggingface | modelscope | local
  id: Qwen/Qwen4-35B-A3B
  revision: main               # 创建修订时解析成具体的提交哈希
engine: sglang
engineVersion: v1.0.1          # 也可以写 image: 直接指定镜像，其余沿用该引擎版本
replicas: 2
maxInflight: 48                # 可选：每个副本同时处理几个，超过的在网关排队
# autoscale: { min: 1, max: 6 } # 可选：自动扩缩，写了就不写 replicas
resources:
  layout: { tp: 2 }            # 并行布局；共享卡改写 memoryBudget: 8Gi
placement:
  nodeSelector: { zone: a }    # 可选
args:                          # 原样透传给引擎
  - --context-length=65536
extras:                        # 可选：额外依赖，平台据此构建派生镜像；必须写明版本号
  pip: [einops==0.8.1]
---
kind: Service
name: qwen4                    # 调用方在 model 字段里写这个
targets:
  - deployment: qwen4-35b-a3b
    weight: 100
```

## 命令行

```bash
yaihub login https://cp:8080
yaihub node add                       # 打印加入命令
yaihub node ls
yaihub node accept gpu-07             # 运行节点验收
yaihub node comm-test gpu-07 gpu-08    # 测试节点之间的通信带宽
yaihub model import ./DeepSeek-R1/ --name deepseek-ai/DeepSeek-R1   # 离线导入模型
yaihub backup -o backup.tar           # 备份数据库、CA、凭据、音色（1b）
yaihub restore backup.tar
yaihub backup key -o backup.key      # 生成加密备份用的密钥；backup、restore 加密时用
yaihub apply -f qwen4.yaml            # 创建或更新，返回差异
yaihub hub search qwen3               # 搜索模型仓库，标明放不放得下
yaihub deploy recommend Qwen/Qwen3-8B # 按现有机器给出几档配置，可以直接存成 YAML
yaihub deploy run -- vllm serve Qwen/Qwen3-8B   # 按现有机器安排一条启动命令，确认后直接部署
yaihub deploy copy 旧名 新名           # 复制一个部署的配置
yaihub deploy import -f run.sh        # 把 docker run、vllm serve 换成部署的 YAML
yaihub preset ls                      # 列出预设；用 apply 提交 kind: Preset 来新建
yaihub tune run qwen4-35b-a3b         # 自动调优：用临时部署依次试几组参数
yaihub catalog refresh                # 从远程目录更新引擎版本、配方、诊断规则、压测工具；没有外网时用 catalog import <文件>
yaihub deploy ls
yaihub deploy logs qwen4-35b-a3b -f   # 跟随全部副本的日志
yaihub deploy rollback qwen4-35b-a3b --to 3
yaihub service split qwen4 qwen4-35b-a3b=90 qwen4-35b-a3b-next=10
yaihub deploy limit qwen4-35b-a3b 48  # 每个副本同时处理几个，超过的在网关排队，见 18
```

`yaihub apply` 先显示将要发生的变化（新建、修改了哪些字段、是否会触发滚动更新），确认后才执行。

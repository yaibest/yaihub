# 部署大语言模型

## 不知道参数怎么填

让平台按现有机器剩余的显存推荐，控制台的“模型广场”和命令行都可以：

```bash
./yaihub hub search qwen3 --type chat                  # 标明现在放不放得下；--source huggingface 换来源
./yaihub deploy recommend Qwen/Qwen3-8B                # 列出几档配置和理由
./yaihub deploy recommend Qwen/Qwen3-8B --tier balanced > qwen.yaml   # 输出这一档的 YAML，可以改完再提交
./yaihub apply -f qwen.yaml
```

`--preset` 选用途：`general`（默认）、`low-latency`、`throughput`、`long-context`、`small-memory`。推荐是估算，没有压测过。

模型说明或 [vLLM 官方配方](https://recipes.vllm.ai) 里有启动命令时，直接拿来用：

```bash
./yaihub deploy run -- vllm serve Qwen/Qwen3-8B --reasoning-parser qwen3
```

- 命令里的卡数、上下文长度多半是给别的卡写的，平台按现有的卡重新算，并列出每一处不同，确认后才部署。
- 要指定卡数、机器数、副本数，写在 `--` 前面：`--devices 4 --nodes 2 --replicas 2`。
- `--source modelscope` 改为从 ModelScope 下载。
- 要运行模型仓库里的代码时会问一次；脚本里用 `--trust --yes`。
- 控制台里把命令粘贴到“模型广场”的搜索框，效果一样。

照着已有的部署再建一个：

```bash
./yaihub deploy copy qwen3-8b qwen3-8b-test
```

## 多张卡

写并行布局，平台自动算卡数，并选相邻的卡：

```yaml
kind: Deployment
name: qwen4-35b
model: { source: huggingface, id: Qwen/Qwen4-35B-A3B, revision: main }
engine: sglang
engineVersion: v1.0.1
replicas: 2
resources:
  layout: { tp: 2 }             # 每个副本 2 张卡
args:
  - --context-length=65536      # 原样传给引擎
```

| 字段 | 含义 |
|---|---|
| `tp` | 张量并行 |
| `pp` | 流水线并行 |
| `dp` | 数据并行 |
| `ep` | 专家并行，只影响引擎参数，不增加卡数 |

每副本卡数 = tp × pp × dp。`revision` 写分支名时，会固定到当时的提交；YAML 不变，之后就不会自动更新。

## 能看图的模型

部署方法一样。图片转成 base64 放进请求：

```bash
curl http://<网关地址>:8000/v1/chat/completions \
  -H "Authorization: Bearer $YAIHUB_KEY" -H "Content-Type: application/json" \
  -d @- <<EOF
{"model": "qwen3-vl", "messages": [{"role": "user", "content": [
  {"type": "image_url", "image_url": {"url": "data:image/jpeg;base64,$(base64 < photo.jpg | tr -d '\n')"}},
  {"type": "text", "text": "图里有什么？"}]}]}
EOF
```

直接写图片网址会返回 400 `media_url_not_allowed`：引擎会去下载这个地址，可能被用来访问内网。要用网址，请管理员在“系统设置 → 平台”里填允许的域名。自己写的引擎版本，还要让引擎不跟随跳转；vLLM 是设置环境变量 `VLLM_MEDIA_URL_ALLOW_REDIRECTS=0`。

**启动时报 KV 缓存不够**：引擎会按最大的图片预留显存。加大显存预算，或者限制图片大小，更大的图片会先缩小。Qwen3-VL 的写法：

```yaml
args:
  - '--mm-processor-kwargs={"size":{"longest_edge":4194304,"shortest_edge":65536}}'   # 约 400 万像素，占 4096 个 token
```

## 受限的模型

先把访问令牌存成凭据，再在“设置”里把它选为 Hugging Face 的令牌：

```bash
printf '%s' "$HF_TOKEN" | ./yaihub secret set hf-token --type token
```

## 扩缩、更新、回滚

```bash
./yaihub deploy scale qwen4-35b 3          # 不重启已有副本
./yaihub deploy stop qwen4-35b             # 停止，腾出加速卡，设置都保留
./yaihub deploy start qwen4-35b            # 照原来的设置启动
./yaihub apply -f qwen4.yaml               # 改参数或镜像：先显示差异，确认后滚动更新
./yaihub deploy rollback qwen4-35b --to 1
```

滚动更新先起新副本、就绪后再停旧副本。空闲卡不够时改为先停后起，会提前提示；只有一个副本时需要确认。

## 让平台自己加减副本

流量有高有低时，给一个上下限，平台看正在处理和排队的请求数来加减：

```bash
./yaihub deploy autoscale qwen4-35b --min 1 --max 4 --per-replica 32   # 每个副本适合同时处理 32 个
./yaihub deploy autoscale qwen4-35b --schedule "0 8 * * 1-5=3" --schedule "0 20 * * *=1"   # 上班前先加好
./yaihub deploy autoscale qwen4-35b                                    # 看现在的负载，和为什么没加
```

- 不够用时 1 分钟左右就加，但新副本要等模型加载完才能用。每天都有的高峰，用 `--schedule` 提前加。
- 连续 15 分钟用不完才减，一次减 1 个，先等手上的请求做完。
- 卡不够时加到放得下的个数，不影响别的部署。

`--per-replica` 不写时，用 `deploy limit` 设的上限；也没有，就用压测的结果。规则见 [设计](../design/18-traffic.md#4-自动扩缩)。

## 用流水线发布

把部署的 YAML 放进代码仓库，由发布流水线提交，不用任何人的账号。

1. 在“用户与角色 → 服务账号”里新建一个，角色选“运维”，选好它能管的项目，再建一个令牌。令牌只显示一次，存进流水线的机密变量。
2. 流水线里这样写：

   ```bash
   export YAIHUB_SERVER=https://<控制面地址>:8080
   export YAIHUB_CA_SHA256=<ca_sha256>        # 控制面启动日志里有；用企业证书时不写
   export YAIHUB_TOKEN=<令牌>                  # 从机密变量里取
   yaihub apply --yes -f qwen4.yaml           # 只想看差异时用 --dry-run
   ```

3. **到期前换令牌。** 先建第二个，换进流水线；等旧的那个“最近使用”不再变，再吊销它。中间不会失败。

## 两个部署分流

```bash
./yaihub service split qwen4 qwen4-35b=90 qwen4-35b-next=10
```

## 忙的时候不拖慢所有人

默认来多少请求都转给引擎，太多时每个人都变慢。给每个副本定一个上限，超过的在网关排队，排不下的马上返回 503，调用方过几秒再试：

```bash
./yaihub deploy limit qwen4-35b        # 看建议值。压测过才有
./yaihub deploy limit qwen4-35b 48     # 每个副本同时处理 48 个，不重启副本
```

- 批量任务单独建一把密钥，请求优先级选“低”，忙的时候让在线业务先走。
- 排多少、排多久，在服务的“调整分流 → 排队和超时”里改。规则见 [过载保护](../design/18-traffic.md#1-过载保护)。

## 多轮对话：让同一段对话回到同一个副本

有两个以上副本时，下一轮可能去了别的副本，前面的内容要重新算。选“按前缀”以后，开头相同的请求去同一个副本，调用方不用改：

```bash
./yaihub service routing qwen4 prefix   # 改选副本的方式，几秒生效，不重启副本
./yaihub service routing qwen4          # 过一阵再看缓存命中率
```

- 适合多轮对话、智能体、对同一篇长文档反复提问。每个请求的开头都不同时没有用。
- 引擎要开着前缀缓存，vLLM 和 SGLang 默认都开。
- 控制台在服务的“调整分流 → 负载均衡”里选，服务页显示最近 1 小时的缓存命中率。一直没有数时，改一次部署让副本重启：旧版本平台启动的引擎不报告命中数。规则见 [前缀亲和](../design/18-traffic.md#3-前缀亲和)。

## 自己的卡不够或坏了，用外部模型

云厂商的模型可以当备用，也可以单独做成一个服务。**请求内容会离开公司**，所以要管理员接进来，并逐个项目放行：

```bash
printf '%s' "$DASHSCOPE_KEY" | ./yaihub secret set dashscope-key --type token
./yaihub external set dashscope --url https://dashscope.aliyuncs.com/compatible-mode/v1 \
  --secret dashscope-key --models qwen4-max --limit tokens=50000000    # 一个月最多用这么多
./yaihub external allow dashscope search                               # 服务和密钥所在的项目都要放行
./yaihub service fallback qwen4 external/dashscope:qwen4-max           # 自己的部署都用不了时才发出去
```

- 控制台在“系统设置 → 外部来源”里做同样的事。
- 自己的部署只是忙不过来时不会发出去。愿意花这个钱，就加上 `--on-overload`。
- 单独做成一个服务，或按比例分一部分：`./yaihub service split big external/dashscope:qwen4-max=100`。
- 要经过代理才能上网的，先在“系统设置 → 环境配置”里填 HTTPS 代理。
- 发出去的内容里去掉了什么、对方出错时怎么办，见 [外部来源](../design/17-distribution.md#外部来源)。

## 本地模型

模型文件已经在节点上时，不复制，直接用。目录不是每台节点都有的话，用标签限定：

```yaml
model: { source: local, id: /data/models/my-model }
placement: { nodeSelector: { zone: a } }   # 只放到带这个标签的节点；标签在节点详情里设置
```

# 部署大语言模型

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

## 受限的模型

先把访问令牌存成凭据，再在“设置”里把它选为 Hugging Face 的令牌：

```bash
printf '%s' "$HF_TOKEN" | ./yaihub secret set hf-token --type token
```

## 扩缩、更新、回滚

```bash
./yaihub deploy scale qwen4-35b 3          # 不重启已有副本
./yaihub apply -f qwen4.yaml               # 改参数或镜像：先显示差异，确认后滚动更新
./yaihub deploy rollback qwen4-35b --to 1
```

滚动更新先起新副本、就绪后再停旧副本。空闲卡不够时改为先停后起，会提前提示；只有一个副本时需要确认。

## 两个部署分流

```bash
./yaihub service split qwen4 qwen4-35b=90 qwen4-35b-next=10
```

## 本地模型

模型文件已经在节点上时，不复制，直接用。目录不是每台节点都有的话，用标签限定：

```yaml
model: { source: local, id: /data/models/my-model }
placement: { nodeSelector: { zone: a } }   # 只放到带这个标签的节点；标签在节点详情里设置
```

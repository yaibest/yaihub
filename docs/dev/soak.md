# 长稳测试

整套系统连续运行 72 小时，一直有推理流量，每隔一段时间注入一种故障，看有没有泄漏、能不能每次都恢复。发版前跑一次（[1A-N3](../plan/phase-1a.md)）。

不需要显卡：节点代理和引擎都在 docker:dind 里，用假引擎和假设备插件，每个节点模拟 16 张卡。

## 跑一次

```bash
make images soak-images
make soak SOAK=15m YAIHUB_SOAK_EVERY=5s YAIHUB_SOAK_SAMPLE=15s   # 试跑，每种故障一次
make soak SOAK=72h
```

| 变量 | 默认 | 含义 |
|---|---|---|
| `YAIHUB_SOAK` | — | 总时长；不设就跳过 |
| `YAIHUB_SOAK_EVERY` | `20m` | 隔多久注入一次故障 |
| `YAIHUB_SOAK_SAMPLE` | `1m` | 隔多久记录一次资源占用 |
| `YAIHUB_SOAK_RATE` | `20` | 每秒几个请求 |
| `YAIHUB_SOAK_OUT` | 临时目录 | 记录文件，一行一条 JSON |
| `YAIHUB_SOAK_WATCH` | — | 顺带记录本机另外几个容器的内存，空格分隔，只读 |

放到别的机器上跑：

1. 三个镜像 `yaihub-server:soak`、`yaihub-node-dev:soak`、`yaihub-fake-engine:dev` 用 `docker save` 带过去。
2. 按原来的目录结构复制 `bin/linux-<架构>/soak/soak.test`、`test/e2e/` 的 `compose*.yaml` 和 `env.sh`、`test/fake-engine/engine.yaml`。
3. 设好 `make soak` 里的那几个变量，在 `test/e2e` 目录运行 `soak.test -test.run TestSoak -test.v -test.timeout 0`。

`compose.soak.yaml` 限制了每个容器的内存和 CPU，不会拖垮同一台机器上的其他业务。

## 流量

每秒 20 个请求：对话、流式对话、跨节点副本的对话、向量、Anthropic 接口，还有收到开头就断开的。另有 6 条实时语音会话，各持续 1–5 分钟，断了就重连。

## 故障

依次注入，一轮 13 种，72 小时大约 15 轮。

| 故障 | 推理不该受影响 |
|---|---|
| 结束一个引擎容器 | |
| 滚动更新 | 是 |
| 引擎卡死 | |
| 扩到 6 个再缩回 | 是 |
| 控制面停住 1 分钟 | 是 |
| 掉卡再恢复 | |
| node2 失联 150 秒，迁移，再回来 | |
| 设备插件卡住 | 是 |
| 杀掉 node2 的节点代理 | 是 |
| 数据库重启 | 是 |
| 流量突增 1 分钟，10 倍 | 是 |
| 重启 node2 | |
| 建了又删部署和密钥 | 是 |

## 通过的标准

- 每次故障之后完全恢复：几个部署都在运行、节点都在线、各种请求都能用；新密钥 15 秒内生效，删掉的密钥 15 秒内失效。
- “推理不该受影响”的故障期间，没有一个请求失败，也没有节点被判失联。
- 没有注入故障时，失败的请求不超过万分之一。
- 控制面、网关和 node1 的节点代理全程没有重启。
- 它们的存活堆、常驻内存、协程、句柄、线程没有持续增长：去掉开头十二分之一的预热，按时间分成四段，每段取中位数；一段比一段高，并且总共涨得超过允许值，才算持续增长。

程序用 `-tags soak` 构建，会在 6061 端口报告自己的资源占用，也能取 pprof；正式镜像没有这个功能。

## 看记录

```bash
jq -c 'select(.fault) | {time, fault, ok, seconds, failed}' soak.jsonl                     # 每次故障
jq -r 'select(.processes) | [.time, .processes.server.rss, .processes.gateway.rss] | @tsv' soak.jsonl   # 内存曲线
```

每次的结果写进 [验证记录](../plan/verification.md)。

# S-03 下载器

**结论：两个源都能用官方 SDK 下载，流量都走 `HTTPS_PROXY`，限速和白名单可以在本地代理做。断点续传要自己补一段。**

日期：2026-12-23。版本：huggingface_hub 2.8、hf-xet 1.8.2、ModelScope SDK 1.40.3。在 macOS 和 Linux 容器里，用公开的小模型实测。

| 项目 | Hugging Face | ModelScope |
|---|---|---|
| `local_dir` 下载 | 可以 | 可以 |
| 走 `HTTPS_PROXY` | 走，**包括 Xet 的流量** | 走 |
| 进程被杀后续传 | Xet 开：只能按文件续，半个文件重来，因为 `.incomplete` 文件名每次随机。Xet 关：由我们的辅助脚本按字节续 | 由辅助脚本按字节续 |
| 每个文件的 sha256 | 只有 LFS 文件有；小文件只有 git 哈希 | 全部有 |
| 实测速度 | 3–6 MB/s | 约 40 MB/s |

## 镜像站

`hf-mirror.com` 对元数据返回 308，转到 huggingface.co 或它的 CDN。所以白名单不能只写镜像站域名，还要放行跳转目标。**默认做法：配置了镜像站就关闭 Xet，用按字节续传；跳转目标加进默认白名单。**

## 定下来的做法

- 关掉 Xet 时，辅助脚本把文件写到 `<文件>.part`，断了从已有长度继续；下载完校验 sha256。没有 sha256 的小文件用 git 对象哈希核对。
- 默认排除重复的权重：有 safetensors 时不下 `.bin`、`.pth`、`.gguf`、`original/` 等（完整列表在 `internal/node/download.go`）。用户写了 `include` 时以用户写的为准。
- 令牌只从标准输入传给脚本，不进环境变量和命令行。
- 限速在本地转发代理做，对 Xet 同样有效，不需要替代方案。

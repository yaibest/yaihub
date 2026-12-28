# 发布

**推送 `v0.1.0` 这样的标签就会发布。** 流程在 `.github/workflows/release.yml`：两种架构各自构建，合并成一个镜像推到 ghcr，确认不登录也能拉，列出物料清单，打好离线安装包，签名并核对，再建 GitHub Release。

**改了发布流程，先演练。** 在 GitHub 的 Actions 里手动运行 `release`，可以选分支。构建、物料清单、离线包、签名、核对都做一遍，镜像只推到作业里的临时仓库，不发布。

## 只做一次的设置

1. 建组织 `yaibest`，在里面建公开仓库 `yaihub`（已建好）。
2. 组织 Settings → Packages → Package Creation，勾选 **Public**。没勾就没法公开镜像。
3. 第一次发布后，检查 `yaihub-server` 和 `yaihub-node` 两个包是不是公开的。GitHub 默认可能设为私有，这时发布流程会在“不登录也能拉”这一步报错。到包页面的 Package settings → Danger Zone → Change visibility 改成 Public，再重跑失败的任务。

**包改成公开后，不能再改回私有。**

4. 生成签目录用的私钥，在自己的机器上运行 `yaihub catalog pack --new-key --key catalog.key`。
   - 把 `catalog.key` 的内容存进仓库的 Settings → Secrets → Actions，名字是 `CATALOG_KEY`。另外找安全的地方备份一份：丢了就要让所有平台换公钥。
   - 把打印出来的公钥写进 [安装与运维](../guide/install.md#更新目录)。

## 每次发布

1. 确认 `main` 上的 CI 全部通过，昨晚的 `nightly` 也通过。
2. 运行 `make recipes-snapshot`，把官方配方的快照换成最新的；再运行 `make check-launch`，确认下载量前 20 的新模型至少 19 个有启动方式。没过先修再发。
3. 有不兼容的改动时，先更新 [版本兼容](compatibility.md)。
4. 把 `Makefile`、`deploy/compose/compose.yaml` 和 `docs/guide/quickstart.md` 里的版本号改成新版本；漏改时发布流程会报错。
5. 打标签并推送：

```bash
git tag v0.1.0 && git push origin v0.1.0
```

`v0.2.0-rc.1` 这样带短横线的是预发布，不更新 `latest`。

## 只更新目录

引擎出了新版本、加了配方或诊断规则，不用发版：

1. 改 `catalog/` 下的文件，运行 `make generate`，照常合并。
2. 在 GitHub 的 Actions 里手动运行 `catalog`。它把 `main` 上的目录签名后，放到名为 `catalog` 的 Release 里，地址不变。

用了旧平台不认识的字段时，旧平台会拒绝整份目录，提示先升级。

## 发布物

| 内容 | 位置 |
|---|---|
| 控制面和网关 | `ghcr.io/yaibest/yaihub-server:<版本>` |
| 节点代理 | `ghcr.io/yaibest/yaihub-node:<版本>` |
| 离线安装包，两种架构各一个，不含引擎镜像 | GitHub Release 的附件 |
| 命令行程序、compose 文件 | 同上 |
| 物料清单 `*.cdx.json` | 同上 |
| `SHA256SUMS` 和它的签名 `SHA256SUMS.sigstore.json`，以上附件都在里面 | 同上 |
| 签名过的目录 | `https://github.com/yaibest/yaihub/releases/download/catalog/catalog.json` |

镜像也签了名。怎么核对见 [安装指南](../guide/install.md#核对下载的东西)。假引擎和带假设备插件的节点镜像只在本机构建，不发布。

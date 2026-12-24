# 发布

**推送 `v0.1.0` 这样的标签就会发布。** 流程在 `.github/workflows/release.yml`：两种架构各自构建，合并成一个镜像推到 ghcr，确认不登录也能拉，再建 GitHub Release。

## 只做一次的设置

1. 建组织 `yaibest`，在里面建公开仓库 `yaihub`（已建好）。
2. 组织 Settings → Packages → Package Creation，勾选 **Public**。没勾就没法公开镜像。
3. 第一次发布后，检查 `yaihub-server` 和 `yaihub-node` 两个包是不是公开的。GitHub 默认可能设为私有，这时发布流程会在“不登录也能拉”这一步报错。到包页面的 Package settings → Danger Zone → Change visibility 改成 Public，再重跑失败的任务。

**包改成公开后，不能再改回私有。**

## 每次发布

1. 确认 `main` 上的 CI 全部通过。
2. 有不兼容的改动时，先更新 [版本兼容](compatibility.md)。
3. 把 `Makefile`、`deploy/compose/compose.yaml` 和 `docs/guide/quickstart.md` 里的版本号改成新版本；漏改时发布流程会报错。
4. 打标签并推送：

```bash
git tag v0.1.0 && git push origin v0.1.0
```

`v0.2.0-rc.1` 这样带短横线的是预发布，不更新 `latest`。

## 发布物

| 内容 | 位置 |
|---|---|
| 控制面和网关 | `ghcr.io/yaibest/yaihub-server:<版本>` |
| 节点代理 | `ghcr.io/yaibest/yaihub-node:<版本>` |
| 命令行程序、compose 文件、校验值 | GitHub Release 的附件 |

假引擎和带假设备插件的节点镜像只在本机构建，不发布。离线安装包体积大，按 [离线安装](../guide/install.md) 自己生成。

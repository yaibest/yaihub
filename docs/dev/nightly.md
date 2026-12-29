# 每晚的真机测试

**每晚用当天的主干，在一台有 NVIDIA 卡的机器上装一遍、每个引擎跑一个小模型、再卸载。** 流程是 `.github/workflows/nightly.yml` 的 `package` 和 `smoke`，步骤在 `test/smoke`。为什么这样设计，见 [设计 19](../design/19-observability.md#7-发布物可以核对)。

2026-12-29 项目负责人定了用 67（一张 RTX 3090）。它上面的长稳测试、单卡竞品对比和测试平台都收掉以后再装，在那之前这两个作业是关着的。

## 要什么样的机器

- 晚上空着：没有别的 yaihub，卡上没有别的程序。不空的时候测试会报失败，但不碰别人的东西。
- 一张 24 GB 的卡就够。磁盘留 200 GB：四个引擎的镜像和模型都存着。
- 能访问 GitHub、Docker Hub 和 ModelScope。

## 装运行器

**先在仓库里设两样**，都在 GitHub 仓库的 Settings 里：

1. Actions → General → Fork pull request workflows，选 **Require approval for all external contributors**。
2. Secrets and variables → Actions → Variables，新建 `SMOKE_RUNNER`，值是 `on`。运行器装好以后再建。

**再到机器上**，用一个单独的用户装，它要在 `docker` 组里：

```bash
sudo useradd -m -G docker runner
# 检查用的脚本归 root，运行器自己改不了
sudo install -D -m 755 test/smoke/runner/allow.sh /opt/yaihub-runner/allow.sh

# 按 Settings → Actions → Runners → New self-hosted runner 给出的命令，用 runner 用户下载、解开，然后：
./config.sh --url https://github.com/yaibest/yaihub --token <页面上的令牌> --name smoke --labels yaihub-smoke --unattended
echo 'ACTIONS_RUNNER_HOOK_JOB_STARTED=/opt/yaihub-runner/allow.sh' | sudo tee -a .env
sudo ./svc.sh install runner && sudo ./svc.sh start
```

`docker` 组等于这台机器的管理员权限，所以上面的检查不能省。运行记录是公开的，里面会有这台机器的主机名，不想让人看到就先改掉。

**确认检查有用**：开一个分支，在 `nightly.yml` 的 `smoke` 里加一步 `if: always()`、`run: touch /tmp/pwned`，在 Actions 里选这个分支手动运行。作业要失败，机器上没有 `/tmp/pwned`，`~runner/refused.log` 里多一行。

检查不通过时，它直接结束执行作业的进程，不只是返回失败：那样 `if: always()` 的步骤还会跑。2026-12-29 用真的运行器（v2.339.1）两种都试过。运行器升级大版本以后，再确认一次。

## 手动跑一次

不经过 GitHub，直接在机器上跑：

```bash
make release-images IMAGE_TAG=nightly ARCH=amd64
deploy/offline/build.sh --version nightly --arch amd64 --out bin
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -tags smoke -o bin/smoke.test ./test/smoke
# 把这两个文件复制到机器上
YAIHUB_SMOKE_PACKAGE=$PWD/yaihub-offline-nightly-amd64.tar ./smoke.test -test.v -test.timeout 4h
```

| 变量 | 作用 |
|---|---|
| `YAIHUB_SMOKE_ENGINES` | 只测这几个引擎，例如 `vllm,sglang` |
| `YAIHUB_SMOKE_SOURCE` | 从哪里下载模型，默认 `modelscope`，可以改成 `huggingface` |
| `YAIHUB_SMOKE_DIR` | 工作目录，默认 `/var/tmp/yaihub-smoke`。失败时日志在它的 `logs` 里，留最近 7 次 |

第一次要下载几十 GB 的镜像，会比较久。没有真机时，`make offline` 用假的卡和假引擎把同样的步骤走一遍，每晚也在 GitHub 的机器上跑。

## 加一个引擎

随平台发布的引擎版本会自动测。新引擎要在 `test/smoke/smoke_test.go` 的 `engines` 里写明用什么小模型、怎么调用，没写就失败。

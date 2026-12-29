# 离线安装

安装包在每个版本的 [Release](https://github.com/yaibest/yaihub/releases) 里，文件名是 `yaihub-offline-<版本>-<架构>.tar`。先在能上外网的机器上 [核对](https://github.com/yaibest/yaihub/blob/main/docs/guide/install.md#核对下载的东西)，再搬进内网。

安装包里有全部平台镜像、命令行程序和安装脚本，`monitoring/` 里是 Grafana 看板和 Prometheus 告警规则；内置引擎目录在程序里，不需要联网。

## 1. 控制节点

```bash
tar xf yaihub-offline-*.tar && cd yaihub-offline-*/
sha256sum -c SHA256SUMS
./install.sh --offline images/control.tar.gz --address <本机地址>
```

## 2. 每台 GPU 节点

把安装包里的 `images/` 复制过去：

```bash
docker load -i images/node.tar.gz
docker load -i vllm.tar      # 引擎镜像，每个十几 GB，不在安装包里：在外网机器上 docker pull、docker save，单独搬过来
```

再运行控制台“添加节点”给出的命令。有内部镜像仓库时，把镜像推进去，在“设置”里填镜像改写规则，就不需要逐台导入。

想把引擎镜像也打进安装包，就自己生成一份：在源码目录里 `make release-images VERSION=<版本> IMAGE_TAG=<版本>`，再运行 `deploy/offline/build.sh --version <版本> --engine vllm/vllm-openai:v0.35.0`，得到的包里多一个 `images/engines.tar`。

## 3. 模型

把模型目录复制到一台节点上，然后：

```bash
./yaihub login https://<控制节点>:8080
./yaihub model import /data/Qwen3-0.6B --node <节点名> --name Qwen/Qwen3-0.6B --revision v1
# 有共享存储时，加上 --shared-dir <目录> 只存一份，其他节点直接读取；目录要先写进“设置”的共享目录
```

之后像联网时一样部署，模型来源选“本地导入”。

## 4. 更新配方和目录

新模型怎么启动，以引擎官方的配方为准。安装包里带了一份，想要新的时，在能上外网的机器上运行：

```bash
./yaihub catalog download              # 得到 vllm-recipes.json.gz
```

拿到内网后导入：

```bash
./yaihub catalog import vllm-recipes.json.gz
```

项目发布的目录 `catalog.json`（引擎版本、诊断规则等）也用这条命令导入，要先在“系统设置 → 平台 → 远程目录”里填签名公钥。

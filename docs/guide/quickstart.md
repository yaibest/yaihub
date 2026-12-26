# 快速开始

在一台装好 NVIDIA 驱动、Docker 和 NVIDIA Container Toolkit 的 Linux 机器上，跑通第一个模型。正式使用时，控制节点和 GPU 节点可以分开，见 [安装与运维](install.md)。

## 1. 安装控制面

```bash
curl -fL https://github.com/yaibest/yaihub/releases/download/v0.1.0-rc.1/yaihub-compose-0.1.0-rc.1.tar.gz | tar xz
cd compose
./install.sh --address <本机地址>      # 国内拉镜像慢时，再加 --registry ghcr.nju.edu.cn
```

结束时会打印控制台地址、用户名和初始密码。浏览器打开控制台，登录后按提示改密码。浏览器提示证书不受信任是正常的：默认用平台自己签发的证书。

## 2. 加入节点

在控制台打开“节点”，点“添加节点”，把给出的命令复制到这台机器上执行。约一分钟内，节点会出现在列表里，并显示加速卡型号、显存和驱动版本。

没有出现时，看 `docker logs yaihub-node`：接入前检查没通过的项会写明怎么修。

## 3. 部署模型

**在控制台**：打开“部署”，点“新建部署”，搜索 `Qwen3-0.6B`，点“部署”。平台按现在剩余的显存给出几档配置，默认选“均衡”，再点一次“部署”即可。平台会同时建好同名的服务，下一步的 `model` 填这个服务名。

**用命令行**：把下面的内容存成 `qwen.yaml`：

```yaml
kind: Deployment
name: qwen3-0.6b
model: { source: huggingface, id: Qwen/Qwen3-0.6B }   # 国内可以改成 modelscope
engine: vllm
engineVersion: v0.35.0
replicas: 1
resources: { layout: { tp: 1 } }
---
kind: Service
name: qwen
targets: [{ deployment: qwen3-0.6b, weight: 100 }]
```

```bash
docker compose cp server:/yaihub ./yaihub
./yaihub login https://<本机地址>:8080     # 会显示 CA 指纹，与安装时打印的核对
./yaihub apply -f qwen.yaml
./yaihub deploy get qwen3-0.6b
```

首次启动要下载镜像和模型，进度显示在部署详情里。

## 4. 调用

```bash
./yaihub key create demo
curl http://<本机地址>:8000/v1/chat/completions \
  -H "Authorization: Bearer <上一步打印的密钥>" \
  -H "Content-Type: application/json" \
  -d '{"model": "qwen", "messages": [{"role": "user", "content": "你好"}]}'
```

`model` 写的是**服务名**（上面的 YAML 里是 `qwen`），不是模型名。OpenAI SDK 把 `base_url` 设成 `http://<本机地址>:8000/v1` 即可。

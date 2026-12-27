# 部署图片生成模型

## 最快的办法

1. 控制台“模型”页，类型选“图片生成”，搜 `FLUX.2-klein-4B`，点“部署”。
2. 部署就绪后，到“体验”页的“图片生成”，写提示词，点“生成”。

**一个副本独占一张卡**，不能和别的副本共享：这个引擎不能限制自己用多少显存。24 GB 的卡能放下 FLUX.2-klein-4B。

搜索结果里标着“可能不能直接部署”的，多半是给 ComfyUI 用的单个文件或 LoRA。要选 `diffusers` 格式的仓库，根目录里有 `model_index.json`。

## 用 YAML

```yaml
kind: Deployment
name: flux
model: { source: huggingface, id: black-forest-labs/FLUX.2-klein-4B }
engine: vllm-omni-image
engineVersion: v0.34.0
replicas: 1
resources: { layout: { tp: 1 } }
args:
  - '--default-sampling-params={"0":{"num_inference_steps":4}}'
---
kind: Service
name: image
targets: [{ deployment: flux, weight: 100 }]
```

## 调用

按文字生成：

```bash
curl http://<网关地址>:8000/v1/images/generations \
  -H "Authorization: Bearer $YAIHUB_KEY" -H "Content-Type: application/json" \
  -d '{"model": "image", "prompt": "雪地里的一只红狐狸", "size": "1024x1024"}' \
  | jq -r '.data[0].b64_json' | base64 -d > fox.png
```

修改图片。多张参考图时，每张写成 `-F 'image[]=@…'`：

```bash
curl http://<网关地址>:8000/v1/images/edits \
  -H "Authorization: Bearer $YAIHUB_KEY" \
  -F model=image -F image=@fox.png --form-string 'prompt=把狐狸改成蓝色' \
  | jq -r '.data[0].b64_json' | base64 -d > blue.png
```

- 图片用 base64 返回，不支持返回网址。平台不保存图片。
- 参考图要直接上传。填网址默认会被拒绝，原因和放开的办法见 [16](../design/16-modalities.md#图片从哪里来)。
- 尺寸会取成 16 的倍数。

## 太慢

- **先看步数。** 引擎对所有模型都默认 50 步，而蒸馏过的模型 4 到 9 步就够，差十倍时间。平台认识的模型会自动填好；不认识的，看模型主页建议多少步，写进上面的 `--default-sampling-params`，或在请求里带 `num_inference_steps`。
- 一个副本一次只处理一个请求，其他的排队。要更快就多开副本。

RTX 3090 上 FLUX.2-klein-4B 走 4 步：1024×1024 约 2.5 秒，2048×2048 约 13 秒，改一张 1024×1024 约 5 秒。Z-Image-Turbo 走 9 步、生成部分放在内存里：1024×1024 约 9 秒。

## 显存不够

推荐部署会自动处理。自己配时，在参数表单里选：

- **权重放到内存 → 生成部分逐层加载**：FLUX.2-klein-4B 从 19.5 GiB 降到 13.6 GiB，慢约一成，另占约 8 GB 内存。
- **量化生成部分 → FP8**：降到 17.6 GiB，速度不变，画质可能略有变化。

## 限制用量

在项目或 API 密钥上设“每分钟图片张数”。用量页有图片张数一列。

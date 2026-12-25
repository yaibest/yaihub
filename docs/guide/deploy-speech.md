# 部署语音模型

## 语音识别

```yaml
kind: Deployment
name: whisper
model: { source: huggingface, id: openai/whisper-large-v3-turbo }
engine: vllm
engineVersion: v0.35.0
replicas: 1
resources: { layout: { tp: 1 } }
extras:
  pip: [librosa==0.11.0, soundfile==0.13.1]   # 官方镜像不带音频依赖时才需要；会构建派生镜像
---
kind: Service
name: asr
targets: [{ deployment: whisper, weight: 100 }]
```

```bash
curl http://<网关地址>:8000/v1/audio/transcriptions \
  -H "Authorization: Bearer $YAIHUB_KEY" -F model=asr -F file=@meeting.wav
```

## 语音合成

```yaml
kind: Deployment
name: tts
model: { source: huggingface, id: Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice }
engine: vllm-omni
engineVersion: v0.34.0
replicas: 1
resources: { layout: { tp: 1 } }
---
kind: Service
name: tts
targets: [{ deployment: tts, weight: 100 }]
```

```bash
curl http://<网关地址>:8000/v1/audio/speech \
  -H "Authorization: Bearer $YAIHUB_KEY" -H "Content-Type: application/json" \
  -d '{"model": "tts", "input": "您好，请问有什么可以帮您？", "voice": "vivian"}' -o hello.wav
```

可用的 `voice` 由模型决定，见模型主页。控制台的“体验”页可以直接录音、试听。

和别的模型共享一张卡时，在 `resources` 里写 `memoryBudget`。0.6B 的模型至少要 4.5 GiB，最多同时合成 8 条。

### 用自己的声音

1. 部署能克隆声音的模型。**Qwen3-TTS 要选名字带 `Base` 的**，例如 `Qwen/Qwen3-TTS-12Hz-1.7B-Base`；`CustomVoice` 只有自带的音色，填别的会报错。
2. 在控制台“音色”页上传一段音频，写明授权依据。最好填上音频里说的文字。
3. 把音色名填进 `voice`。

引擎版本声明了 `voices` 才支持。

**副本重启后，前几次合成会慢**：第一次约 15 秒，第一次合成超过 4 秒的音频时可能停顿几十秒，之后正常。正式使用前先合成一段长的。

## 流式识别

`/v1/realtime` 的 WebSocket 由网关透传，建连时选副本，之后固定。引擎和模型要支持。

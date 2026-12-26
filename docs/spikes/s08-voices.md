# S-08 音色接口

日期：2026-12-23。对应任务：2-C4。

## 结论

- **vLLM-Omni v0.34.0 有完整的音色接口**，能列出、上传、删除，够用来做“按需注册”。
- **音色只存在容器里**，容器重建就没了，必须由平台重新注册。
- **没有访问控制**，任何能访问引擎的人都能列出和删除。所以这个接口不能经网关暴露。
- **真实引擎上已走通**（2026-12-25，Qwen3-TTS-12Hz-0.6B-Base）：第一次用某个音色时自动注册，15 毫秒完成；副本重启后再用，自动重新注册。
- **能不能克隆由模型决定**：Qwen3-TTS 只有 `Base` 能用上传的音色，`CustomVoice` 会返回 400。

## 从源码核对到的

来源：vllm-omni v0.34.0，`vllm_omni/entrypoints/openai/api_server.py` 和 `serving_speech.py`。

| 项目 | 行为 |
|---|---|
| 列表 | `GET /v1/audio/voices`，返回 `voices`（全部名字）和 `uploaded_voices`（上传的，含 `name`） |
| 上传 | `POST /v1/audio/voices`，表单字段 `audio_sample`、`consent`、`name` 必填，`ref_text`、`speaker_description` 可选；也可以用 `speaker_embedding` 代替音频 |
| 删除 | `DELETE /v1/audio/voices/{name}` |
| 音频 | 最大 10 MB，1–30 秒；wav、mp3、flac、ogg、aac、webm、mp4 |
| 名字 | 转成小写，不能含路径分隔符，不能和自带的重名 |
| 重复上传 | 覆盖；设了 `VLLM_OMNI_SPEAKER_REGISTRATION_POLICY=immutable` 时拒绝 |
| 数量 | 最多 1000 个（`SPEAKER_MAX_UPLOADED`） |
| 位置 | 容器里的 `~/.cache/vllm-omni/speakers`（`SPEAKER_SAMPLES_DIR`） |

## 对实现的影响

- 引擎里的名字用 `yh-<标识>`，全是小写，替换音色后标识会变，不受“覆盖还是拒绝”的影响。
- 接口路径和字段名写在引擎版本的 `voices` 里，不写进代码。
- 平台只检查格式和大小，**不检查时长**：超过 30 秒的音频上传时会成功，第一次使用时引擎才拒绝，错误会原样带回给调用方。

## 没有验证的

- 合成出的声音像不像本人：只确认有声音、时长合理，没有人听过。
- 引擎以多个进程运行时，注册后是否所有进程都立即可用。
- SGLang 和其他引擎的音色接口。目前只有 vLLM-Omni 声明了 `voices`。

## 存储

S3 实现只有上传、下载、删除，用第 4 版签名。用 AWS 文档公开的 3 个例子核对过签名，并对 MinIO（RELEASE.2025-04-22）实测过存取、删除和错误密钥被拒；没有对 AWS S3 本身测试。

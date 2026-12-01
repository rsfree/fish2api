# audio_url → 公开克隆声音 → 同步 TTS：判据

需求原文：北向接口加 `audio_url` 当作克隆音色；声音公开即可；先做同步接口；全部实现。

| # | 判据 | 检查命令 |
| --- | --- | --- |
| 1 | 找不到 `audio_url`/`consent` 时，原有 TTS 行为不变 | `go test ./...` 现有用例 |
| 2 | `audio_url` + `consent=true`：下载音频 → upload-url → PUT → preflight → 创建 public/fast 声音 → 用该 `voice_id` 合成 | `TestCloneVoiceFromAudioURL` |
| 3 | 同一 URL 第二次命中缓存，不重复建声音 | `TestCloneVoiceFromAudioURL` 计数 |
| 4 | 缺 `consent=true` 直接 400，不发起克隆 | `TestCloneVoiceRequiresConsent` |
| 5 | 私网/回环/非法 scheme 的 URL 被拒绝（SSRF） | `TestCloneVoiceRejectsPrivateURL` |
| 6 | 预检质量不通过 → 400，不创建声音 | `TestCloneVoiceQualityFailure` |
| 7 | 上游要求人工验证 → 400，不创建声音 | `TestCloneVoiceVerificationRequired` |
| 8 | 创建请求必须是 `visibility=public`、`train_mode=fast`、`confirm_voice_rights=true`、带 `cover_image` | `TestCloneVoiceFromAudioURL` 表单断言 |
| 9 | 编译与静态检查 | `go vet ./...` |

`uncovered`（本轮不做，显式记录）：
- 缓存持久化（重启后缓存丢失，会重复建声音）。
- `/api/tts` 官方 API-key 模式的 `audio_url`（官方 `references` 需 API 积分，当前 0）。
- 音频时长/质量的服务端预检细节（依赖上游 preflight）。

## 结果（2026-12-01）

| # | 结果 |
| --- | --- |
| 1–9 | PASS（`go test ./...`、`go test -race ./...`、`go vet ./...`） |
| 2 | PASS（`TestCloneVoiceFromAudioURL`，真实 Fish 也跑通：model `1f2bc7fd...`，21.5s） |
| 3 | PASS（同 URL 第二次不再建声音） |
| 4 | PASS（`TestPrepareCloneVoiceConsent400` 回 400） |
| 5 | PASS（私网/回环/file scheme 全拒） |
| 6–7 | PASS（质量失败/需验证都不创建） |
| 8 | PASS（public/fast/confirm_rights/cover_image 表单断言） |
| 同步入口 | PASS（`TestSpeechAudioURLSynchronous`：audio_url → 建声 → `/task` 用 m1 → 音频字节） |
| 真实同步 E2E | **ENV 阻塞**：本地 rod/Chrome 启页失败，recaptcha 502；克隆本身已成功并清理。生产 node-9 的 Chrome 可用，部署后再补一次真实同步 E2E。 |

## 追加：voice 字段兼容（2026-12-01 09:0x）

| 判据 | 结果 |
| --- | --- |
| `voice: "clone:<url>"` 直接走克隆，无需 audio_url/consent 字段 | PASS（`TestSpeechAudioURLSynchronous` 第二次请求） |
| `voice: "<url>"` 裸 URL 缺 consent 回 400 | PASS（`TestSpeechVoiceURLRequiresConsent`） |
| `voice` 普通名字/ID、default、逗号多说话人不受影响 | PASS（`TestVoiceFieldCloneParsing`） |
| 同 URL 的 audio_url 与 voice=clone 共用缓存，不重复建声 | PASS（creates=1） |

## 追加：默认放开裸 URL（CLONE_REQUIRE_CONSENT 开关）

| 判据 | 结果 |
| --- | --- |
| 默认 `voice: "<url>"` 直接克隆，不需要 consent | PASS（`TestSpeechAudioURLSynchronous` 第三次请求） |
| `CLONE_REQUIRE_CONSENT=1` 时裸 URL 缺 consent 回 400 | PASS（`TestSpeechVoiceURLRequiresConsent`） |
| 严格模式下 `clone:<url>` 仍可免 consent | PASS（原有 `voice=clone` 用例 + 严格模式解析） |
| 同 URL 三种写法共用缓存，不重复建声 | PASS（creates=1） |

## 追加：克隆 voice id 可见

| 判据 | 结果 |
| --- | --- |
| 同步 TTS 响应头 `X-Clone-Voice-Id` 等于上游 model id | PASS（audio_url、voice=clone、裸 voice 三种请求均断言 m1） |
| CORS `Access-Control-Expose-Headers` 包含该头 | PASS |

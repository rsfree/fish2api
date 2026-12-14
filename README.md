# fish2api

fish2api 是一个用 Docker 部署的 Fish Audio 网关。它把 [fish.audio](https://fish.audio) 网页版的语音合成、图像/视频生成封装成 API，走账号的**订阅套餐 credits**（网页上用的那份额度），不花 API 积分。管理员在面板里放 Fish 账号的网页 token，给 new-api、酒馆、脚本各发一把使用者 key；对外提供 OpenAI 兼容接口，可以直接当 new-api 的一个渠道用。

项目重点是“能用网页额度、好接入、好管理”：网页合成每次要求的人机验证由服务自动处理，多账号轮询、结果缓存、请求记录、运行日志、在线改设置都在面板里。

## 功能

- 管理面板：`/`，仪表盘、请求记录、运行日志、账号、API Keys、设置，外加语音合成、图像/视频、生成历史三个试用页；深浅色、手机可用
- 两级密钥：`ACCESS_KEY` 是管理员密钥，什么都能做；面板发的使用者 key（`sk-fish-…`）只能合成和查询，有名字、能停用
- 网页合成：`POST /api/web/tts`，扣订阅套餐 credits；网页要求的 reCAPTCHA Enterprise 由容器里的无头 Chromium 自动取，不用人管
- OpenAI 兼容：`/v1/audio/speech`（语音）、`/v1/images/generations`（文生图）、`/v1/models`
- 异步生图：`POST /async/v1/images/generations`（同 body，回 202 + 任务号）、`GET /async/v1/images/generations/{group_id}`（轮询），形状是原生任务的透传，不做二次包装
- Fish 官方接口同款：`/compat/v1/audio/speech`、`/model`，原来直连 `api.fish.audio` 的插件换个地址和 key 就能用；允许浏览器跨域调用
- 图像/视频：`POST /api/web/media`，封装网页「图像与视频」工具；视频要 plus 套餐
- 网页工具：`/api/web/stt`（语音转文字）、`/api/web/audio-separation`（音轨拆分）、`/api/web/voice-changer`（变声器）、`/api/web/sound-effects`（音效）、`/api/web/music`（音乐生成）、`/api/web/voice-design`（声音设计
- 官方 API 模式：`POST /api/tts`，用 Fish 官方 API key，扣 API 积分；没 key 时 `model: s3-pro-free` / `s2.1-pro-free` 自动走账号网页 token 直调官方免费档
- 多账号：可用账号间轮询；**被上游限流时按模型冷却**（生图被限流不影响这个号做 TTS，也不影响别的生图模型）；额度用完的账号自动跳过、余额恢复后放回；会员号按上游 `entitlements` 不限生图张数；面板每行可「解冻」，清冷却/计数/风控限额/额度标记；每 10 分钟向上游验证 token，失效的提前踢掉；邮箱密码 / GitHub / Google 登录的账号都能自动续期（密码登录在无头 Chrome 里完成）
- 远程登录：面板里点「远程登录」，登录页实时投到浏览器画布上，人在画面里直接输账号密码 / 过验证码，成功后自动抓 token 保存（密码自动登录被风控拦时的兜底）
- 结果缓存：同文字 + 同声音 + 同参数直接回放，不扣额度、秒回
- 请求记录：每次合成谁调的、用了哪个账号、成没成功、花了多久，都能在面板查和汇总；每条带**类型标签**（文生图 / 图生图 / 文生视频 / 图生视频 / 语音合成 / 克隆合成）和**IP 出入口**（入站来源 + 转发链，出站出口 ID + 公网 IP + 代理线路 + 探测时间，缓存命中写明「未出站」），缓存里还在的音频能回放
- 在线设置：缓存、冷却、验证间隔、人机验证等，在面板改完保存马上生效
- 持久化：账号、设置、key、请求记录都在 `/data`

Fish 的网页 token 等同账号登录态，拿到 token 就能用这个账号的额度。公网部署一定要设 `ACCESS_KEY`；这是非官方自动化，请只用于自己的账号、控制频率，账号风险自担。

## 目录结构

```text
.
├─ main.go              # 接口、鉴权、网页合成、OpenAI 语音接口、启动
├─ accounts.go          # 账号库、token 验证、自动续期
├─ recaptcha.go         # 网页合成要的人机验证（无头 Chromium 自动取）
├─ media.go             # 图像/视频生成、OpenAI 文生图接口
├─ apikeys.go           # 使用者 key 和鉴权
├─ admin.go             # 面板设置、请求记录、运行日志
├─ cache.go             # 结果缓存
├─ login.go             # 浏览器登录（旧本地模式用）
├─ index.html           # 管理面板（编译时打进程序）
├─ Dockerfile           # 镜像：Go 程序 + 官方 Chrome（登录要过 reCAPTCHA，需要 WebGL）
├─ docker-compose.yml   # Docker Compose 部署
└─ client_test.py       # 命令行自测脚本
```

## 环境变量

标 ✎ 的也能在面板「设置」里改，保存马上生效，面板里的值比环境变量优先（存在 `/data/config.json`；在面板里清空 = 退回环境变量或默认值）。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ACCESS_KEY` ✎ | 无 | 管理员密钥。设了之后 `/api/*`、`/v1/*` 都要带密钥，公网部署必设。 |
| `HOST` / `PORT` | 镜像里 `0.0.0.0` / `8765` | 监听地址。 |
| `ACCOUNTS_FILE` | 镜像里 `/data/accounts.json` | 账号库路径；`config.json`、`requests.jsonl` 放在同一个目录。 |
| `DISABLE_LOGIN` | 镜像里 `1` | 服务器模式：容器没有显示器，关掉**弹窗**登录。邮箱密码的无头自动登录不受影响（它不需要显示器）。 |
| `TOKEN_VERIFY_INTERVAL_SECONDS` ✎ | `600` | 多久向上游验证一次 token 还能用。 |
| `TOKEN_CHECK_INTERVAL_SECONDS` | `60` | 后台巡检周期。 |
| `ACCOUNT_COOLDOWN_SECONDS` ✎ | `30` | **按模型**冷却的基础时长：某个模型的请求被上游 429/5xx 拒绝后，只冷却那一个模型（同一账号的其他模型、TTS、生图、克隆照常可用）；连续失败按 2 倍指数退避，本地封顶 `ACCOUNT_COOLDOWN_MAX_SECONDS`，并优先遵守上游的 `Retry-After`。 |
| `ACCOUNT_COOLDOWN_MAX_SECONDS` ✎ | `300` | 按模型指数退避的封顶（秒）。一次 429 不该让账号在高峰期缺席十几分钟；上游给了更长的 `Retry-After` 时仍以上游为准。 |
| `ACCOUNT_MAX_CONCURRENCY` | `0` | 每个账号同时在途的上游请求数；`0` = 不限（默认）。要恢复旧的反封控节奏就设成 `1`。 |
| `ACCOUNT_MIN_INTERVAL_MS` | `0` | 同一账号两次上游请求的最小间隔（毫秒）；`0` = 不间隔（默认）。旧默认是 `1200`。 |
| `ACCOUNT_JITTER_PCT` | `30` | 请求间隔的抖动百分比（仅当间隔 > 0 时生效；`1200ms` → `840~1560ms`）。 |
| `ACCOUNT_QUEUE_TIMEOUT_SECONDS` | `25` | 排队超过这么久直接回 `429` + `Retry-After`，不再无限等；不限并发时不会触发。 |
| `ACCOUNT_STICKY` | `1` | `0` = 关闭账号粘性，退回纯轮询；默认同一调用方在 10 分钟内固定用同一个号。 |
| `EGRESS_PAUSE_SECONDS` | `60` | 上游返回 Cloudflare 挑战页后，全局暂停出站多久。 |
| `CACHE_MAX_MB` ✎ | `256` | 结果缓存总量上限（MB），`0` 关闭缓存。 |
| `CACHE_MAX_ITEM_MB` ✎ | `16` | 单条音频超过这个大小就不缓存。 |
| `CACHE_TTL_SECONDS` ✎ | `86400` | 一条缓存最多留多久，`0` 不过期。 |
| `RECAPTCHA_TTL_SECONDS` ✎ | `100` | 一次人机验证复用多久（官方有效期约 120 秒）。 |
| `RECAPTCHA_KEEPWARM` ✎ | `0` | `1` = 快到期就自动换新，合成永远不用等验证；代价是更频繁地请求 Google。 |
| `REQUEST_LOG_MAX` ✎ | `5000` | 请求记录保留条数，`0` 不再记录。 |
| `REQUEST_LOG_TEXT` ✎ | `1` | `0` = 请求记录只记字数，不记文字内容（默认记前 200 字）。 |
| `REQUEST_LOG_LINE` ✎ | `1` | `1` = 每条请求在「运行日志」留一行：`[图生图] media 200 1.8s 入站=… 出站=出口(公网IP) 账号=… 模型=…`；多跳反代标 `(xff N 跳)`，出站分「出口(IP) / 出口(IP 未探到) / 未出站(缓存) / 直连」四种。`0` = 关掉（高频部署不想刷屏时）。 |
| `MAX_REQUEST_BODY_MB` ✎ | `64` | 单次请求体上限（MiB）。参考图走 base64 会膨胀 4/3，图生图常见 30–50MB；**要 ≥ nginx 的 `client_max_body_size`**，超限回 `413`。 |
| `FISH_API_KEY` ✎ | 无 | 官方 API key，`/api/tts` 用。 |
| `FISH_WEB_TOKEN` ✎ | 无 | 兜底网页 token：账号库里没有可用账号时用它。 |
| `MEDIA_SIGN_SECRET` | 从 `ACCESS_KEY` 派生 | 图片/视频签名下载链接用的密钥，一般不用设。 |
| `RECAPTCHA_ALLOW_DOWNLOAD` | `0` | `1` = 找不到浏览器时让 rod 自己下载无头内核；正式镜像自带 Chrome，不需要。 |
| `LOGIN_NO_SANDBOX` | `0` | `1` = 给浏览器加 `--no-sandbox`。容器里以 root 运行会自动加；受限的本地环境（Chrome 沙箱被拦，表现为页面一建就 EOF）可手动打开。 |
| `LOGIN_DEBUG` | `0` | `1` = 登录时打印指纹快照、`/user/token` 请求的 recaptcha 长度与响应码，排查评分问题用。 |
| `EGRESS_FILE` | 与 `accounts.json` 同目录的 `egress.json` | 出口池配置。账号绑定出口后，HTTP、reCAPTCHA、登录浏览器、结果下载全部走该出口；出口不可用即离线，不回落直连。 |
| `EGRESS_PROBE_INTERVAL_SECONDS` | `900` | 多久探测一次每个出口的真实 IP；供应商把“静态 IP”换了就摘掉对应账号。 |
| `RECAPTCHA_POOL_MAX` | `6` | 最多常驻几个身份的收割浏览器；超出后回收最久未用的，下次请求冷启动重建。 |
| `IMAGE_DAILY_LIMIT` ✎ | `3` | 免费号的兜底每日生图张数。实际上限以上游 `entitlements` 的 `dailyImage.limit` 为准；会员（plus/pro）该值为 `null`，不限。用完的号只在生图轮询里跳过，合成（TTS）不受影响。 |
| `MEMBER_IMAGE_DAILY_LIMIT` ✎ | `0` | 会员号（plus/pro）的每日生图上限；`0` = 不限（与上游 `dailyImage.limit=null` 一致）。想给会员号加一道软上限就填正数。账号行也可手动把某个号标成 free/plus/pro，覆盖上游识别结果。 |

旧的本地模式（在电脑上直接跑、弹窗登录、把 token 推给服务器）已不再维护，相关变量 `PUSH_URL` / `PUSH_KEY`、`LOGIN_HEADLESS`、`LOGIN_TIMEOUT_SECONDS`、`LOGIN_INTERACTIVE_TIMEOUT_SECONDS`、`RECAPTCHA_HEADED`、`TOKEN_REFRESH_MARGIN_SECONDS` 只在那种模式下有用。

## 账号出口与身份隔离

默认所有账号共用本机出口。公网部署、或者号池不止一两个号时，建议一账号一出口：

- **出口**：一个固定 IP，账号绑定后不再更换。HTTP、reCAPTCHA 收割、登录浏览器、带 token 的结果下载都走它；出口不可用就让账号离线，**不会回落直连**（回落等于把账号送回已被标记的 IP）。
- **身份**：绑定出口时按账号名确定性地生成一套设备外壳（平台、UA、client hints、视口、时区、语言、WebGL、硬件参数），并把 `browser-profile/<账号>` 当成本体。外壳生成后固定；迁移时**必须连 profile 一起搬**，不能在新机器上重新生成。
- **不复用**：一个出口只能绑一个账号；两个账号共用一个 IP，等于替上游建立账号关联。

Chromium 不支持带认证的代理，所以 `Egress.Proxy` 必须是本机回环上的无认证 shim，认证放在 shim 的下游：

```bash
# ips-2 这类“单机多 IP”的机器：每 IP 一个 gost listener（8089 是带认证的），
# 再在回环起一个无认证 shim 给本进程用。
gost -L http://127.0.0.1:28080 -F http://user:pass@142.4.122.11:1089
```

容器必须能访问这个回环 shim：用 `network_mode: host`，或者把 shim 跑在同一个容器的 loopback 上。bridge 网络里的 `127.0.0.1` 不是宿主的回环。

`egress.json`（0600，与 `accounts.json` 同目录）示例：

```json
{
  "egresses": [
    {"id": "us-ca-01", "proxy": "http://127.0.0.1:28080", "exit_ip": "142.4.122.11",
     "region": "us-ca", "timezone": "America/Los_Angeles", "locale": "en-US",
     "enabled": true, "healthy": true}
  ]
}
```

管理接口（管理员密钥）：

```bash
curl -X POST $BASE/api/egress -H "Authorization: Bearer $ACCESS_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"id":"us-ca-01","proxy":"http://127.0.0.1:28080","exit_ip":"142.4.122.11","region":"us-ca"}'

curl -X POST $BASE/api/accounts/fish1/bind -H "Authorization: Bearer $ACCESS_KEY" \
  -H 'Content-Type: application/json' -d '{"egress_id":"us-ca-01"}'

curl -X POST $BASE/api/egress/us-ca-01/probe -H "Authorization: Bearer $ACCESS_KEY"
```

迁移老账号的顺序（P0 实测有效）：**拷 `browser-profile/<账号>` → 绑出口 → 在新出口做一次登录 → TTS 验证 → 才切流量**。冷 profile + 新 IP 登录会被 reCAPTCHA 拒；暖 profile + 新 IP 登录 200、TTS 200。

## 部署（Docker Compose）

```bash
git clone https://github.com/ShirahaTobisa/fish2api.git
cd fish2api
echo "ACCESS_KEY=$(openssl rand -hex 24)" > .env
docker compose up -d --build
```

- 镜像 = Go 程序 + 官方 Google Chrome（Debian slim 底座，未压缩约 1.5GB）：Chrome 既用来取网页合成要的人机验证，也用来按邮箱密码自动登录。不用 Alpine 的 chromium 是因为它在无头环境里拿不到 WebGL，密码登录会被 reCAPTCHA 判死。
- 容器只监听 `127.0.0.1:8765`，交给反代做 HTTPS。反代也跑在 Docker 里的话，在同目录建 `docker-compose.override.yml` 把 `fish2api` 加进反代所在的网络（这个文件不进仓库），反代就能按容器名访问 `fish2api:8765`；
- 数据都在 `./data`，升级时拉新代码再 `docker compose up -d --build`，数据不受影响。

Caddy 示例：

```text
tts.example.com {
    reverse_proxy 127.0.0.1:8765
}
```

部署后自测（`200` 且文件以 `ID3` 开头就是全通）：

```bash
curl -X POST https://tts.example.com/api/web/tts \
  -H "Authorization: Bearer $ACCESS_KEY" -H "Content-Type: application/json" \
  -d '{"text":"server test"}' --output test.mp3
```

如果返回 `400 "reCAPTCHA verification failed"`，说明 Google 不给这个机房 IP 的无头浏览器打高分，换一台服务器试，或改用官方 API 模式。

## 首次使用流程

1. 打开域名，输入 `.env` 里的 `ACCESS_KEY`。想换成好记的，在「设置」里改，保存马上生效。
2. 「账号」→「+ 添加账号」，填邮箱 + 密码保存即可：服务会在无头 Chromium 里按真人节奏填表登录，拿到 token（这一步用了几十秒是正常的）。也可以点「更新 token」：把弹窗里的书签按钮拖到书签栏，用你平时的浏览器登录 fish.audio，在它的页面上点一下书签，token 就自动发过来。
3. 「API Keys」→「+ 发放新 Key」，写上给谁用（比如 new-api、酒馆）。
4. 「语音合成」里试一句，「请求记录」里能看到这一条。
5. 按下面「接入 new-api」把它加成渠道。

## 账号与 token

- 网页 token 是不透明的会话串（UUID），没有过期时间，只能靠向上游 `/user/self` 验证（401 = 失效）。服务每 10 分钟验证一次，失效的会被标成 `login_failed`、不再参与轮询，拿到新 token 后恢复。
- 合成时上游回 401：设了续期方式的账号会先重新登录、再重放这次请求；不行就丢掉这个 token（存盘），这次请求返回 401，下一次请求换别的账号。
- **远程登录（兜底）**：「账号」页点「远程登录」，登录页会实时投到画面上，直接在里面输账号密码 / 过验证码即可；服务端在浏览器上下文里等 token 出现就保存。适合密码自动登录被风控拦、或账号要过二次验证的情况。
- **自动续期**：token 失效后按账号的「续期方式」重新登录。
  - **邮箱密码**（`provider` 留空、填了密码）：无头 Chromium 按真人节奏填表并提交，服务器上也能用，不需要显示器，也不需要先拷配置目录。
  - **GitHub / Google**（`provider` 设成 github / google）：服务用无头浏览器重走一遍 OAuth。服务器上没法弹窗，要先在电脑上用这个账号登录一次，把配置目录 `browser-profile/<账号名>` 拷到服务器的 `/data/browser-profile/` 下；里面的登录态一般能撑几个月。
- **生图额度**：以上游 `GET /tools/image-video/entitlements` 的 `dailyImage` 为准，每小时同步一次。免费号 `limit=3`；会员（plus/pro）`limit=null`，**不限每日张数**，本地不会再用 3 张去卡它。上游回 `FREE_IMAGE_DAILY_LIMIT_REACHED` 时把该号当天记满并换号重试。**日界固定 UTC（北京 08:00）**，与风控限额同一把尺子——不能用容器 `TZ` 算，容器时区是给浏览器指纹用的（跟随出口 IP 所在国），拿它当日界会让额度重置时间随出口漂移。
- **风控日限额**：上游回 `RISK_DAILY_LIMIT`（zero-pay 会员、IP 聚集等会命中，与每日张数无关）时，只停该号的生图到 UTC 次日 0 点（北京 08:00），不占免费额度、不影响合成；面板显示「风控限额」，可手动「解冻」强试。
- **上游限流按模型隔离**：合成与生图两条路径在 429/5xx 后**只冷却出事的那一个模型**（键是 `tts:<backend>` / `image:<模型>` / `video:<模型>`），冷却时长以 `ACCOUNT_COOLDOWN_SECONDS` 为基数、连续失败指数退避、本地封顶 `ACCOUNT_COOLDOWN_MAX_SECONDS`，优先遵守 `Retry-After`。语义是「这个号不能生 nano-banana」而不是「这个号废了」——同一账号的 TTS、其他生图模型、声音克隆都照常参与轮询；成功也只清自己那一档。402 仍按额度用完摘除。冷却只影响轮询，`X-Account` 指定的请求不受影响。面板账号页逐条显示「生图 nano-banana 冷却 45秒」这类维度冷却，并支持「解冻」一次清零。
- **账号级冷却**保留给"号本身不能用"的场合（`Penalize` 不带维度），会停掉所有能力；日常 429/5xx 不走它，避免"不能生图"连带停掉 TTS。取舍：如果上游其实是按账号限流（所有模型一起 429），每个模型会各自撞一次才发现，代价是被限流的模型数那么多个请求；换来的是模型之间互不牵连。
- **日配额不算限流**：上游回 `FREE_IMAGE_DAILY_LIMIT_REACHED` / `RISK_DAILY_LIMIT` 时只把该号当天生图记满并换号，**不进冷却**（当天不会恢复，冷却只会连带停掉它的合成）。一次请求内最多换 2 个号再返回。
- **空池如实报因**：选不到号时，错误文案会把每个阻塞原因和数量都列出来（`当前阻塞:13 个被人工隔离、1 个当天生图额度用完`），主因按「最需要人手动处理」排序：隔离 > 出口 > 当天额度 > 通用（未登录/余额）。三种主因的状态码分别是 `429`（隔离、额度）、`503`（出口）。这条是为了避免把「13 个号被隔离」误报成「额度用完」——两者该做的事完全不同。
- **请求节奏**：默认不做事先限速——`ACCOUNT_MAX_CONCURRENCY=0`（不限并发）、`ACCOUNT_MIN_INTERVAL_MS=0`（不排间隔）。线上瓶颈是上游日配额而非瞬时并发，事先限速只会压吞吐；被真正限流时由冷却兜底。要恢复旧的反封控节奏，把这两个变量设回 `1` / `1200` 即可。上游回 Cloudflare 挑战页时仍会全局暂停出站 `EGRESS_PAUSE_SECONDS`，避免把挑战升级成封禁。
- **选账号**：`/api/web/*` 带 `X-Account: <账号名>`（或 `?account=`）用指定账号；不带就在可用账号间轮询，**按账号权重做平滑加权轮询（SWRR）**，默认全平权（同一调用方 10 分钟内固定用同一个号）；再不行用请求头 `X-Fish-Web-Token` 或 `FISH_WEB_TOKEN`；都没有返回 401。权重是账号字段 `weight`（1~100，默认 1），改它用 `PATCH /api/accounts/{name}`。

## 鉴权

三种传法都认：`Authorization: Bearer <key>`、`X-Api-Key: <key>`、`?key=<key>`。

| 密钥 | 能做什么 |
| --- | --- |
| `ACCESS_KEY`（管理员） | 所有接口，登录面板也用它 |
| 使用者 key（`sk-fish-…`） | 只能调合成和查询：`/v1/*`、`/compat/*`、`/api/tts`、`/api/models`、`/api/voices*`、`/api/web/*`（含图像/视频）；碰账号、key、设置、记录这些管理接口返回 `403`；停用的 key 返回 `401` |

`/`、`/health` 和公开声音库 `/model` 不要密钥。没设 `ACCESS_KEY` 时不拦任何请求（只适合内网），带了 key 的请求照样按 key 名记进请求记录。

浏览器里的插件可以直接跨域调用：所有接口都带 `Access-Control-Allow-Origin: *`，预检请求直接放行。鉴权靠请求头里的 key，不用 cookie，所以别的网站拿不到你的 key 也调不了。

## 语音合成

### 网页合成（扣订阅套餐 credits）

```text
POST /api/web/tts
```

```bash
curl -X POST https://tts.example.com/api/web/tts \
  -H "Authorization: Bearer sk-fish-xxxx" \
  -H "Content-Type: application/json" \
  -H "X-Account: acc1" \
  -d '{
    "text": "你好，[停顿]这是 <whisper>悄悄话</whisper> 测试。",
    "voice_id": "dd43b30d04d9446a94ebe41f301229b5",
    "backend": "drama-3",
    "format": "mp3",
    "prosody": {"speed": 1.0, "pitch": 1.0, "volume": 0, "normalize_loudness": true},
    "latency": "normal",
    "normalize": true
  }' --output out.mp3
```

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `text` | 必填 | 要念的文字，可以带网页同款标签（见下）。 |
| `voice_id` | 账号默认声音 | Fish 的 32 位声音 ID；给数组 = 多人对话。不填时用账号默认声音，这种请求不缓存。 |
| `backend` | `drama-3` | 模型：`s3-pro`（最新推荐）、`drama-3`（网页默认，擅长表演）、`s2.1-pro`、`s2-pro`、`s1`。 |
| `format` | `mp3` | `mp3`、`wav`、`opus`、`pcm`。 |
| `prosody` | `speed 1.0`、`pitch 1.0`、`volume 0`、`normalize_loudness true` | 语速、音调、音量（dB）、响度均衡；给几个改几个，其余用默认。 |
| `latency` | 不传 | 延迟模式，原样交给 Fish（官方取值 `normal`、`balanced`、`low`）。 |
| `normalize` | 不传 | 是否先规范化文字（数字、符号读法）。 |
| `sampler` | 不传 | 采样参数，原样交给 Fish 网页接口，本服务不解析。 |
| `group_id` | 空 | 网页的分组字段，一般不用。 |
| `extra` | 不传 | 兜底：对象里的键原样并进发给 Fish 的请求顶层。 |

返回音频流；响应头 `X-Task-Id` 是 Fish 的任务号，`X-Cache: HIT / MISS` 表示有没有命中缓存（没指定声音时没有这个头）。出错时返回 JSON：`{"detail": "原因", "error": {"message": "原因"}}`。

**文字标签**：文字原样交给 Fish，网页上能用的写法这里都能用，比如 `[停顿]`、`[笑着说]`、`[叹气]`、`[语气加重]`、`<whisper>悄悄话</whisper>`、`<strong>重读</strong>`；S2 系列模型也认句首用方括号写的英文语气描述。

**计费**：上游按本次生成内容的 UTF-8 字节扣套餐 credits，1 字节 = 1 credit —— 1 个汉字 3 credits、1 个英文字符 1 credit；网页模型（`s3-pro`、`drama-3`、`s2.1-pro`、`s2-pro`、`s1`）同价（2026-12-01 实测网页四模型 100 汉字扣 300、500 英文字符扣 500；2026-12-15 实测 `s3-pro` 同价、free 号可用，扣费有数秒延迟）。面板「语音合成」页会按当前文本实时预估，命中结果缓存不计费；控制标签可能不计入实际扣费，以账号余额变化为准。`GET /api/models` 里的 `credits_per_byte` 是同一口径。

**声音从哪找**：`GET /api/voices?title=名字&language=zh&page_size=20` 搜公开声音库（参数原样转给 Fish 的 `/model`），返回里的 `_id` 就是 `voice_id`；面板「语音合成」页能直接搜和试听。

### OpenAI 兼容语音

```text
POST /v1/audio/speech
```

```json
{
  "model": "drama-3",
  "input": "你好 [停顿] 世界",
  "voice": "丁真",
  "response_format": "mp3",
  "speed": 1.0,
  "metadata": {"prosody": {"pitch": 1.1, "volume": 3}, "latency": "balanced"}
}
```

| 字段 | 说明 |
| --- | --- |
| `model` | `drama-3`、`s2.1-pro`、`s2-pro`、`s1`；`tts-1`、`tts-1-hd`、`gpt-4o-mini-tts` 都当 `drama-3`；带 `fish-` 前缀也行。不填用 `drama-3`。 |
| `input` | 要念的文字，同上可以带标签。 |
| `voice` | Fish 的 32 位声音 ID，或直接写声音名字：按名字搜，标题里得包含这个名字，否则报错并提示最接近的那个，免得悄悄用错声音扣额度。多人对话用逗号隔开几个声音。 |
| `response_format` | `mp3`（默认）、`wav`、`opus`、`pcm`。 |
| `speed` | 语速。 |
| `metadata` | Fish 自己的参数，和网页合成同名：`prosody`、`latency`、`normalize`、`sampler`、`group_id`、`extra`。直接调本服务时放顶层、或像官方那样放 `provider.options["fish-audio"]` 也行；**经 new-api 转发时只有 `metadata` 会原样保留**。 |

OpenAI 的 `instructions` 字段 Fish 没有对应功能，会被忽略；要控制语气请在文字里写标签。

### audio_url 克隆音色（网页额度）

`/v1/audio/speech`、`/compat/v1/audio/speech`、`/api/web/tts` 都接受两个额外字段：

```json
{
  "model": "s2.1-pro",
  "input": "你好，这是克隆音色测试。",
  "audio_url": "https://example.com/reference.mp3",
  "consent": true
}
```

- 服务端下载 `audio_url`（10–210s、≤50MB），在当前账号下创建一个 **public / fast** 声音，再用它的 `voice_id` 合成。第一次约 20–40s；同一 URL 24h 内存缓存，重启后丢失。
- 也兼容只暴露 `voice` 字段的客户端：
  - **默认**：`"voice": "https://example.com/ref.mp3"` 直接按 URL 克隆，不需要额外字段；
  - `"voice": "clone:https://example.com/ref.mp3"`：显式声明授权，严格模式下用这个；
  - 普通声音名/ID、`default`、逗号分隔多说话人不受影响；`audio_url` 优先于 `voice`。
- 公开部署建议设 `CLONE_REQUIRE_CONSENT=1`：此时裸 URL 必须配 `consent=true`，或用 `clone:` 前缀。默认关闭是为了兼容只传 `voice` 的客户端。
- **风险**：创建 public 声音时上游会要求勾“我有权分享此声音”，网关会替调用方勾选。默认放开意味着调用方传任意 URL 都会以你的账号发布公开声音；滥用可能导致账号被投诉/封禁，公开服务请开启严格模式。
- 克隆出的 voice id 通过响应头 `X-Clone-Voice-Id` 返回；`curl -D -` 可直接看到。服务端请求记录里也会记成 `clone:<id>`。同一 URL 24h 内命中缓存时是同一个 id，服务重启后会重新克隆（新 id）。
- SSRF 防护：只允许 http/https，拒绝私网/回环/CGNAT/链路本地，不走代理，最多 5 次重定向。
- `/api/tts`（API key 模式）收到 `audio_url` 回 400；该模式要用官方 `references`（需 API 积分）。
- 经 new-api 转发时字段要放 `metadata`：`{"metadata":{"audio_url":"...","consent":true}}`。

### 语音转文字（`/api/web/stt`）

openai 风格的 `/v1/audio/transcriptions` 还没写，但网页 `stt` 任务已封装成 `POST /api/web/stt`（走订阅套餐 credits，不需要 API 积分）：

```json
{"audio": "https://example.com/a.mp3", "wait": 30}
```

- `audio`：`http(s)` URL、`data:audio/mpeg;base64,…` 或裸 base64；单文件上限受 `MAX_REQUEST_BODY_MB`（默认 64MiB）约束（base64 体积 = 原文件 ×4/3）。
- 可选：`file_name`、`content_type`、`duration_sec`、`tag_audio_events`（默认 false）、`num_speakers`（1..16 或 null）、`enable_voice_separation`、`wait`（秒；0 立即回 `{task_id,status,poll}`，>0 等到终态回 `{task_id,status,task}`）。
- 任务结果：`GET /api/web/stt/{task_id}?wait=30` 返回上游任务 JSON，并在 finished 时多挂 `stt_result`（speakers / segments / words）。任务自动问回下单账号，也可用 `X-Account` / `?account=` 指定。
- 计费（2026-12-15 实测）：4.36s 音频按 1 分钟计 **218 credits**（2026-12-01 时是 187，上游已上调）。

**Fish 网页端有一个正式的 `stt` 任务，扣订阅套餐 credits，不需要 API 积分**。它既不是官网 demo 的 `/task/instant`，也不是官方 API 的 `/v1/asr`。

2026-12-01 实测链路（fish1，3.75s 音频）；2026-12-15 复核改用网页现在走的分片上传：

1. `POST https://api.fish.audio/task/multipart-upload`，`purpose: "stt_input"` → `{object_key, upload_id, part_size, parts:[{part_number, upload_url}]}`；`PUT` 每片字节 → `POST /task/multipart-upload/complete {object_key, upload_id}`。
2. `POST https://api.fish.audio/task`：

```json
{
  "type": "stt",
  "uploaded_object_key": "stt_input/<uid>/<uuid>/x.wav",
  "file_name": "x.wav",
  "file_size": 124054,
  "content_type": "audio/wav",
  "duration_sec": 3.748688,
  "tag_audio_events": false,
  "num_speakers": null,
  "enable_voice_separation": true
}
```

4. `GET /task/{id}` 轮询；`finished` 后 `credit_count` 是扣费，`result` 指向 `stt_output/{id}/manifest.json`（公开可读）。
5. 取结果：
   - `GET /task/{id}/stt-result` → `{source_window:{duration_sec}, result:{speakers, segments:[{id,start,end,speaker,text,words:[{word,start,end,...}]}]}}`
   - `POST /task/{id}/stt-export` `{format:"json"|"srt"|"vtt", include_tags, include_speaker, punctuation, split_mode, max_tokens, word_level_timestamps}` → `{url}`；json/srt/vtt 由上游直接渲染，下载即用。

实测：3.75s → `estimated_credit_count: 187`、`billable_minutes: 1`、实际扣 187；**2026-12-15 复核 4.36s → 218 credits（218 credits/分钟，不足 1 分钟按 1 分钟，上游已调价）**。网页端限制（前端代码）：单文件 ≤1 GiB、≤600 分钟，支持音频/视频。`num_speakers` 取 1–16 或 null；`tag_audio_events` 默认 true；`enable_voice_separation` 控制人声分离。

**成本对比**：按 Plus 年付（$132/年，250k credits/月）折算，187 credits ≈ $0.0082/分钟（$0.49/小时）；Plus 月付约 $0.67/小时，Pro 年付约 $0.42/小时。官方 `/v1/asr` 是 **$0.36/小时**，所以网页 `stt` 按现金成本比 API **贵 1.2–1.9 倍**；短音频还有 1 分钟起步价，3.75s 的网页成本约是 API 的 22–30 倍。它只适合「订阅额度已经付了、不想再充 API 积分」的场景；正式/走量 ASR 仍应走官方 API。

作为对照，官方 API 的 `/v1/asr` 走的是另一个钱包（API 积分，$0.36/小时），当前 13 个号 API 余额为 0，直接 402；网页 `stt` 任务不受这个限制。

官网 `/speech-to-text/` 页面上的 demo 仍走 `/task/instant`（SSE，会顺带跑 TTS 和对齐；前端限录音 60s、上传 120s），只适合演示，不要拿它冒充正式转写。

### 其他网页工具（真测链路封装）

以下端点都走订阅套餐 credits、不需要 API key；音频输入统一用 JSON 字段 `audio`（URL / data URI / 裸 base64）。创建任务 `wait=0` 立即回 `{task_id,status,poll}`，`wait=N` 同步等到终态回 `{task_id,status,task}`；`GET .../{task_id}` 自动问回下单账号（`?wait=秒` 长轮询，默认 5 秒，上限 5 分钟）。

| 工具 | 端点 | 关键字段 | 计费（2026-12-15 实测） |
| --- | --- | --- | --- |
| 音轨拆分 | `POST /api/web/audio-separation` · `GET /api/web/audio-separation/{task_id}` | `audio`（必填）、`type`（默认 `Vocals`；可选 `Drums`/`Bass`/`Piano`/`Guitar`/`Wind`/`Strings`/`Percussion`/`Keys`/`SAM Audio`）、`sam_audio_prompt`、`wait` | 218 credits/分钟（4.36s 扣 218，约 36s 完成）；结果多挂 `audio_separation_result`（target / residual） |
| 变声器 | `POST /api/web/voice-changer` · `GET /api/web/voice-changer/{task_id}` | `audio`（必填）、`voice_id`（参考音色 ID）或 `ref_audio`（参考音频载体，二选一）、`noise_scale`（0..1，默认 0.5）、`wait` | 218 credits/分钟（4.36s 扣 218，约 4s 完成）；结果多挂 `voice_changer_result`（output_audio_url 等） |
| 音效 | `POST /api/web/sound-effects/price` · `POST /api/web/sound-effects` · `GET /api/web/sound-effects/{task_id}` | `prompt`（必填）、`duration` 1..60 秒（默认 10）、`steps` 25..50（默认 25）、`guidance` 1..20（默认 5）、`wait` | **5000 credits/次（固定）**，约 20s；异步回 `credits_estimated`/`billing_method`，完成后任务的 `result` 是 wav 地址 |
| 音乐生成 | `POST /api/web/music` · `GET /api/web/music/{music_id}` | `prompt`（必填）、`lyrics`、`duration` 30..600 秒（默认 30）、`bpm` 0..300、`key_scale`、`time_signature`、`inference_steps` 1..200、`guidance_scale` 0..15、`add_to_bank`、`wait` | **5000 credits/次**（30s 实测扣 5000，约 10s）；上游只回 200，网关从历史里找出新任务号，`file_url` 在任务项里 |
| Voice Design | `GET /api/web/voice-design/config` · `POST /api/web/voice-design` · `GET /api/web/voice-design/batches` · `POST /api/web/voice-design/voices` | 设计：`prompt`（必填）、`preview_text`、`language`（默认 en）；保存音色：`sample_id`、`name` 等（原样透传上游） | 当前 `free_promo: true`：实测 free 号 **0 credits** 返回 2 个 samples；保存音色走 `/voice-design/voices` |

示例：

```bash
# 语音转文字（同步等结果）
curl -X POST http://127.0.0.1:39423/api/web/stt \
  -H "Authorization: Bearer sk-fish-…" -H "Content-Type: application/json" \
  -d '{"audio":"https://example.com/a.mp3","wait":60}'

# 音效：先看价，再下单
curl -X POST http://127.0.0.1:39423/api/web/sound-effects/price \
  -H "Authorization: Bearer sk-fish-…" -H "Content-Type: application/json" \
  -d '{"prompt":"a soft wooden click sound"}'
curl -X POST http://127.0.0.1:39423/api/web/music \
  -H "Authorization: Bearer sk-fish-…" -H "Content-Type: application/json" \
  -d '{"prompt":"a calm soft piano melody","duration":30,"wait":120}'
```

注意：这些工具与 TTS 共用套餐 credits；音效/音乐单次 5000 credits，免费号 8000/月只够一次。免费号当前另被上游 `RISK_DAILY_LIMIT (complete_payment)` 拦在生图（见上文图像/视频）。

### Fish 官方兼容接口（插件用）

```text
POST /compat/v1/audio/speech
```

和 Fish 官方的 `https://api.fish.audio/compat/v1/audio/speech` 同一个路径、同一种请求体。原来直连官方的插件，把地址 `https://api.fish.audio` 换成本服务的地址、key 换成「API Keys」里发的使用者 key，就改走网页额度：

```json
{
  "model": "fish-audio/s2.1-pro",
  "input": "[开心] 你好呀",
  "voice": "dd43b30d04d9446a94ebe41f301229b5",
  "response_format": "mp3",
  "provider": {"options": {"fish-audio": {"prosody": {"volume": 2}, "latency": "balanced"}}}
}
```

- `model` 认官方写法 `fish-audio/…`；官方的免费档（如 `fish-audio/s2.1-pro-free`）在网页上没有，换成同名的网页模型（`s2.1-pro`），扣订阅额度；也认 `drama-3` 这类网页模型名。
- `voice` 是 Fish 声音 ID，留空或写 `default` 用账号默认声音；也能写声音名字、用逗号写多个，规则同上。
- `response_format` 不写时和官方一样给 `pcm`。
- Fish 参数放 `provider.options["fish-audio"]`，照办的有 `prosody`、`latency`、`normalize`（同网页合成）；优先级和官方一样：`provider.options` 高于 `metadata`，高于顶层。
- **参考音频克隆（`references`）暂不支持**，收到会回 `400`；官方 API 的 `temperature`、`top_p`、`chunk_length`、`sample_rate` 和 `X-Fish-*` 请求头网页这条路没有，忽略。

声音库也是官方同款路径，插件搜声音、查声音走同一个地址就行（公开，不要密钥）：

```text
GET /model?title=名字&language=zh&page_size=20
GET /model/{声音ID}
```

查「我自己的声音」（`self=true`）、建声音、删声音这些要官方 API key 的操作本服务不支持；插件要用这几项，还得填官方地址和官方 key。

### 官方 API 模式（扣 API 积分）

```text
POST /api/tts
```

用 Fish 官方 API key：请求头 `X-Fish-Key`，或设置里的 `FISH_API_KEY`。字段：`text`（必填）、`voice_id`、`model`（默认 `s2.1-pro`）、`format`（`mp3`）、`prosody`（`speed`、`volume`）、`temperature`（`0.7`）、`top_p`（`0.7`）、`normalize`（`true`）、`latency`（`normal`）、`chunk_length`（`300`）、`mp3_bitrate`（`128`）、`sample_rate`、`language`、`features`、`extra`。

**免费通道（无需 API key）**：`model` 填 `s3-pro-free` 或 `s2.1-pro-free`、且请求没带 `X-Fish-Key` / 没配 `FISH_API_KEY` 时，直接用账号库里的网页 token 调官方 `POST /v1/tts`（2026-12-15 实测：免费档 200 且不扣 API 积分、也不扣套餐 credits）。成功响应头 `X-Fish-Channel: api-free`；如果上游不再接受网页 token 或免费档失效，自动回退到网页 `/task` 的同名 backend（`s3-pro` / `s2.1-pro`，正常扣套餐 credits），响应头 `X-Fish-Channel: web-task-fallback`。仍可用 `X-Account` / `?account=` 指定账号。这是未文档化行为的兼容通道，上游可能随时调整。

## 图像 / 视频

上游是网页的「图像与视频」工具，不需要人机验证，扣订阅套餐 credits。免费套餐每天 3 张图，视频要 plus 套餐。账号能用哪些模型：`GET /api/web/media/models`；资格和每日余量：`GET /api/web/media/entitlements`。

### OpenAI 兼容文生图

```text
POST /v1/images/generations
```

```json
{
  "model": "fish-nano-banana",
  "prompt": "一只橘猫趴在窗台上晒太阳",
  "n": 1,
  "size": "1792x1024",
  "response_format": "url",
  "extra_fields": {"image_size": "2K"}
}
```

| 字段 | 说明 |
| --- | --- |
| `model` | Fish 的图像模型，`GET /v1/models` 列出的 `fish-…` 那些（如 `fish-nano-banana`、`fish-seedream-5-0`、`fish-gpt-image-2`）；前缀可带可不带，不填用 `nano-banana`。 |
| `prompt` | 画面描述。 |
| `n` | 张数，默认 `1`，上限 `8`（按各模型档位表的 `max_count`）。 |
| `size` | 换成最接近的比例：`1:1`、`16:9`、`9:16`、`4:3`、`3:4`、`3:2`、`2:3`；不给或认不出用 `1:1`。 |
| `quality` | `high` 或 `hd` 时用 2K，其他用 1K；模型没有该档位时自动吸附到最近的合法档。 |
| `response_format` | `url`（默认）或 `b64_json`。 |
| `extra_fields` | Fish 档位：`aspect_ratio`、`image_size`（`1K`/`2K`/`4K` 档位，或 `1088x608` 像素串）、`params`（其他档位键）。优先于上面的 `size` / `quality`；**不认识的键直接 400**，不会静默丢弃。直接调本服务时放顶层也行；**经 new-api 转发时只有 `extra_fields` 会原样保留**。 |
| `image` | 参考图，`string` 或 `string[]`。三种载体：`http(s)` URL、`data:image/png;base64,…`、裸 base64。多图**保序**，最多 8 张、单张 20 MiB。带 `image` 自动走上游 `edit` 变体（无图仍 `t2i`）。 |
| `mask` | **不支持**（上游没有 mask 语义），带非空值直接 400，不会静默丢弃。 |

图生图 / 多图生图与文生图是**同一个端点**，只靠 `image` 区分：

```json
{"model": "fish-seedream-5-0", "prompt": "把背景换成纯蓝", "image": ["https://example.com/a.png"]}
{"model": "fish-seedream-5-0", "prompt": "把两张图的人物放同一张", "image": ["data:image/png;base64,…", "iVBORw0KGgo…"]}
```

参考图先用 `/task/upload-url`（`purpose=media_ref_image`）传成上游 `object_key`，再以
`refImages:[{id,role:"ref",objectKey}]` 随计价和下单一起发；`objectKey` 与账号绑定，
**换号会自动重传**。载体字节按 mime 嗅探校验，非图片直接 400。

> 上游各模型族的 edit 入参不同，网关**按参数族**决定是否补 `params.reference_assets`
> （`[{objectKey,type:"image"}]`，同时把 prompt 同步进 params）：`seedream` 系是唯一
> **不能带**的族，只认顶层 `refImages`，多给这个键会被上游入队校验拒绝；其余族
> （`nano-banana*` / `gemini-*` / `gpt-image*` / `minimax-*`）缺了它会 `enqueue_failed`
> （Gemini 的报错是 `Invalid input.reference_assets: required.`），必须补。
> v0.0.14 曾全局补齐、v0.0.16 曾只给 Gemini，两次都把别的族打成图生图全挂；
> v0.0.17 起按「除 seedream 外一律补」判定，13 个有档位表的图像模型线上全部通过。
> 请求体超过 `MAX_REQUEST_BODY_MB`（默认 64）回 **413**，不会误报成 JSON 解析失败。
>
> **偶发故障容错**：申请上传地址与 PUT 都是幂等重发，遇到网络错误或 5xx 会**重试一次**
> （300ms 退避）；4xx 是确定性拒绝，立即返回。结果轮询同理：网络抖动与 5xx 容忍连错
> 3 次（拿到一次 200 即清零），4xx 与出口熔断立即返回——不会因为一次抖动就把还在跑的
> 任务判死。

同步等出图（约 1 分钟，最多 4 分钟），返回：

```json
{"created": 1793000000, "data": [{"url": "https://tts.example.com/api/web/media/file?url=…&sig=…"}]}
```

`url` 是本服务的签名下载链接，15 分钟内不用密钥就能打开；`b64_json` 直接给图片内容。

出错时：还没下单的错误原样返回（比如 `429 FREE_IMAGE_DAILY_LIMIT_REACHED` 今天额度用完）；已经下单扣了额度之后，生成失败回 `400`、超时或取不到图回 `504`——这两个状态 new-api 默认不重试，免得重复下单扣费。

### 异步生图（透传原生任务）

```text
POST /async/v1/images/generations
```

请求体与 `/v1/images/generations` **完全一样**（含 `extra_fields` / `params`），只是不等出图：内部以 `wait=0` 下单，立刻回 `202` 和原生任务视图。

```json
{"group_id": "8f3c…", "status": "generating", "credits_charged": 8,
 "poll": "/async/v1/images/generations/8f3c…"}
```

查任务：

```text
GET /async/v1/images/generations/{group_id}?wait=30
```

- `wait` 不填默认长轮询 5 秒，最大 300 秒；它只是「这次最多等多久」，不是任务超时。
- 出图后 `result.results[i].mediaItem` 里有 `url`（Fish 原地址，要登录态）和 `sigUrl`（本服务的签名代理地址，15 分钟有效）；`results[i].status` 为 `done` / `failed`。
- **只交付 URL，没有 `b64_json`**：异步结果要被反复轮询，塞字节没有意义。`response_format: "b64_json"` 在这条路径上直接 400（下单前拒绝，不扣额度）；要 b64 请用同步接口。
- 任务归属会落到 `data/media_tasks.json`（24 小时自动清理）：多账号轮询不会把查询打到别的号上，服务重启也不丢；显式带 `X-Account: 账号名` 时以调用方为准。
- 形状是原生透传（`group_id`，不是 OpenAI 的 `task_id`），没有额外的状态词表：客户端按 `status` / `results[i].status` 自己判终态。

### 原生图像 / 视频接口

```text
POST /api/web/media
```

```json
{"model": "nano-banana", "variant": "t2i", "count": 1,
 "params": {"aspect_ratio": "1:1", "image_size": "1K"},
 "prompt": "a cat", "wait": 240}
```

| 字段 | 说明 |
| --- | --- |
| `model` | 模型 ID（不带 `fish-` 前缀），见 `/api/web/media/models`。 |
| `variant` | `t2i` 文生图、`t2v` 文生视频；不填用档位表的默认值。 |
| `mode` | `image` / `video`，不填用档位表的默认值。 |
| `count` | 张数，默认 `1`，上限 `8`。 |
| `params` | **面板档位**，不是上游原始键：`aspect_ratio`、`resolution`、`image_size`（档位或像素串）、`quality`、`reasoning`、`duration`（`5` 或 `5s`）、`with_audio`。服务端按模型族折算成上游键名与像素尺寸（如 `image_size:"1088x608"`、`image_size:{width,height}`、`reasoning_effort`、`ratio`），不认识的键或非法档位直接 400。 |
| `prompt` | 画面描述。 |
| `wait` | `0` = 下单后马上返回任务号；大于 0 = 最多等这么多秒，把结果一起返回。 |

返回 `group_id`、`credits_charged`；等到结果时 `result.results[i].mediaItem` 里有 `url`（Fish 的原始地址，要登录态）和 `sigUrl`（本服务的签名代理地址）。查进度：`GET /api/web/media/{group_id}?wait=秒`；下载：`GET /api/web/media/file?url=…&sig=…`。

可用模型与档位：`GET /api/web/media/schema`（内置 32 个图像/视频模型，含每个模型的比例、分辨率、质量、时长选项和默认值）。面板下拉也只列这张表里的模型——没有档位表的模型折不出计价参数，选了只会 400。参数族不同，上游键名并不统一：

| 模型族 | 上游 params 实际形状 |
| --- | --- |
| `nano-banana` / `gemini-3-pro-image` | `{"aspect_ratio":"16:9","image_size":"1K"}`（档位串） |
| `seedream-4-5` / `seedream-5-0` | `{"watermark":false,"image_size":"2560x1440"}`（像素串） |
| `gpt-image-2` / `2.5` | `{"quality":"medium","image_size":"1088x608"}`；`2.6` 另带 `reasoning_effort` |
| `minimax-h3-image` | `{"image_size":{"width":1376,"height":768},"output_format":"jpeg"}` |
| 视频 | `duration` 是数字秒；`kling-3-pro` 要字符串、`seedance-1.5` 的比例键叫 `ratio` |

这些都是服务端自动换算的，调用方只写面板档位。

## 接入 new-api

在 new-api 后台加一个渠道：

| 项 | 填什么 |
| --- | --- |
| 类型 | OpenAI |
| 地址 | 本服务的地址，如 `https://tts.example.com` |
| 密钥 | 面板「API Keys」里发的一把使用者 key |
| 模型 | 点「获取模型」自动填：语音 `s3-pro`、`drama-3`、`s2.1-pro`、`s2-pro`、`s1`、`tts-1`、`tts-1-hd`，图像 `fish-…` |
| 价格 | 给这些模型设价格，或放进倍率为 0 的分组自己用；没有价格的模型 new-api 会拒绝（开了自用模式除外） |

new-api 转发时会把请求拆开重拼，它不认识的字段都会丢掉，「透传请求体」开关对语音接口也不起作用。所以：

- 语音的 Fish 参数（音调、音量、延迟模式等）放 `metadata`；
- 图像的 Fish 参数（比例、分辨率）放 `extra_fields`；
- 多人对话的几个声音用逗号写在 `voice` 里。

图像模型统一带 `fish-` 前缀，免得和 new-api 里别的渠道的同名模型（如 `gpt-image-2`）抢请求。

经 new-api 调用的示例：

```bash
curl https://new-api.example.com/v1/audio/speech \
  -H "Authorization: Bearer sk-你的new-api令牌" \
  -H "Content-Type: application/json" \
  -d '{"model":"drama-3","input":"测试一下。","voice":"dd43b30d04d9446a94ebe41f301229b5",
       "metadata":{"prosody":{"volume":2}}}' --output out.mp3
```

酒馆这类客户端：TTS 选 OpenAI 兼容，地址填 new-api（或本服务）的 `/v1/audio/speech`，模型填 `drama-3`，声音填 Fish 声音 ID 或名字；生图同理选 OpenAI 兼容，模型填 `fish-…`。

## 管理 API

需要管理员密钥 `ACCESS_KEY`：

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/health` | 状态、账号数、使用者 key 数、是否要密钥（不用密钥） |
| GET / POST | `/api/accounts` | 账号列表 / 添加账号（`name`、`email`、`token`、`provider`） |
| PUT | `/api/accounts/{name}/token` | 写入新 token（`{"token": "…"}`），账号不存在就新建；上游不认的 token 直接 400 |
| GET(WS) | `/api/accounts/{name}/remote/ws?key=…` | 远程浏览器登录：服务端推 JPEG 画面帧，客户端回鼠标/键盘事件；拿到 token 后推送 `{"t":"token"}`。同一时间只允许一个会话，单次 10 分钟 |
| PATCH | `/api/accounts/{name}` | 改续期方式 `{"provider": "github" / "google" / ""}` |
| DELETE | `/api/accounts/{name}` | 删除账号 |
| GET | `/api/web/credit?account=` | 账号的两个钱包余额（订阅套餐、API 积分） |
| GET | `/api/web/task/{task_id}?account=` | 查 Fish 合成任务 |
| GET / POST | `/api/keys` | 使用者 key 列表 / 发放（`{"name": "给谁用"}`，key 自动生成） |
| PATCH / DELETE | `/api/keys/{name}` | 改名 `{"name"}`、启用停用 `{"enabled"}` / 吊销 |
| GET / PUT | `/api/settings` | 读 / 改设置（`{"变量名": "值"}`，空值 = 退回环境变量或默认值），马上生效 |
| DELETE | `/api/cache` | 清空结果缓存 |
| GET / DELETE | `/api/logs/requests` | 请求记录：`from` / `to`（毫秒）、`key`、`account`、`status`（`ok` / `fail` / `cache`）、`q`、`limit` / `offset`、`bucket`；返回汇总、按 key 和按账号的分组、趋势、明细 / 清空 |
| GET | `/api/logs/requests/{id}/audio` | 回放这条的音频（结果缓存里还在才有） |
| GET / DELETE | `/api/logs/server?after=` | 运行日志（增量拉）/ 清空面板里的这份 |

## 数据存储

都在容器的 `/data`（compose 里映射到 `./data`）：

```text
/data/accounts.json       # 账号和网页 token
/data/config.json         # 面板里改过的设置（含管理员密钥）+ 使用者 key
/data/requests.jsonl      # 请求记录，一行一条
/data/browser-profile/    # 人机验证用的浏览器配置；OAuth 续期的账号配置也放这里
```

备份把这个目录打包就行（`browser-profile` 可以不备）。`accounts.json`、`config.json` 里都是能直接用的凭证，别提交到仓库、别公开。旧版本的 `api_keys.txt` 会在第一次启动时自动导入 `config.json`（起名「旧 key N」），原文件改名为 `api_keys.txt.imported` 留底。

## 结果缓存与可靠性

- **结果缓存**：同一段文字 + 同一个声音 + 同样参数，直接回放上次的音频（响应头 `X-Cache: HIT`），不打上游、不扣额度、也不取人机验证。没指定声音的请求不缓存。想每次都重新生成就改文字/参数，或在设置里把缓存上限设成 `0`。
- **后台验证**：每 `TOKEN_VERIFY_INTERVAL_SECONDS` 向上游验证一次各账号的 token，提前踢掉失效的。
- **失败冷却（按模型）**：某个模型被上游 429 或 5xx 时，只冷却这一个模型——按 `ACCOUNT_COOLDOWN_SECONDS` 为基数指数退避（连续失败 30s → 60s → 120s …，本地封顶 `ACCOUNT_COOLDOWN_MAX_SECONDS`，默认 300s），并优先遵守上游 `Retry-After`。**不能生图不影响 TTS**：同一个号在 `nano-banana` 上被限流，它的 `drama-3` 合成、其他生图模型、声音克隆都照常可选；成功也只清自己那一档。面板账号页逐条显示「生图 nano-banana 冷却 45秒」。日配额类错误不触发冷却。
- **手动解冻**：面板账号页每行都有「解冻」按钮（`POST /api/accounts/{name}/thaw`），一次清掉账号级与所有模型级冷却、退避档位、当天生图计数、风控日限额与「额度用完」标记，并让下次刷新重新拉上游额度。接口会返回 `still_blocked`：**解冻清不到隔离、空 token 和坏出口**，这些还挡着时会逐条列出，面板直接提示「仍不参与轮询」而不是一律说「已解冻」。
- **隔离不会自动解除**：账号行的「隔离 / 放回」（`PATCH /api/accounts/{name}` 的 `quarantine`）是纯人工开关，被隔离的号不参与任何轮询，**不会因为跨天或冷却到期自己回来**，也不受「解冻」影响——解冻清的是冷却和额度，不是隔离。这两者最容易混：`解冻` = 让这个号现在能打，`放回` = 让这个号重新进池。隔离号多于 0 时，账号页标题栏会出现「放回全部隔离 (N)」，一次性批量放回（串行提交，逐个报告成功/失败）。
- **加权轮询**：账号行「权重 N」下拉（`PATCH /api/accounts/{name}` 的 `weight`，1~100，默认 1 = 平权），按平滑加权轮询（SWRR，nginx 同款）分配，`w=2:1` 就是两份流量给前者、一份给后者，且是均匀插空而不是"连着打完再换"。三个约束要清楚：① 过滤优先于权重——隔离、冷却、当天额度用完、出口异常的号根本不进候选池，它的份额自动在剩余号之间按权重重新分摊；② **粘性优先于权重**，同一个调用方 10 分钟内仍固定一个号，所以单 key 打满的场景权重几乎不生效，多 key/多调用方才看得出来（`ACCOUNT_STICKY=0` 可关掉粘性）；③ 权重别设太悬殊，多账号的价值是分散额度与指纹，设成 9:1 等于把上游风控重新集中回单号，建议 `2:1`~`3:1`。想让某个号"只做某类任务"，用 `X-Account` 指定或按通道拆 key，比拉权重更可靠。
- **强制生图**：账号行「生图:自动 / 生图:强制」切换（`PATCH /api/accounts/{name}` 的 `force_image`）。打开后该号忽略当天额度与风控挡板、每次都参与生图轮询，适合"这个号只管生图，上游拒也让它试"；免费号不做生图、只做 TTS 时保持自动即可。
- **额度用完**：上游对合成回 402 时记下这个账号当时的余额，之后合成的轮询跳过它（面板账号页显示「额度用完」）；后台每 6 小时看一次它的余额，比用完时多了（下个周期发了额度，或充了值）就自动放回。`X-Account` 指定的请求、图像和视频不受影响。
- **请求定位**：面板「请求记录」明细多一列 **IP 出入口**——上行是入站地址（`ip`，经反代取 `X-Forwarded-For` 第一跳；多跳时标「N 跳」，悬停看完整转发链 `ip_chain`），下行是出站方向（`egress` 出口 ID + `exit_ip` 探针得到的公网 IP + `egress_proxy` 代理线路 + `exit_checked` 探测时间）。三种「没走代理」分开写：命中缓存 = **未出站（缓存）**、没绑出口 = **直连**、绑了出口但还没探到 IP = **出口 ID（IP 未探到）**，不会都糊成一个「直连」。点开某条能看到完整出入站信息。同一份信息每行写一条运行日志，形如 `[图生图] media 失败 429 0.3s 入站=… 出站=us-ca-03(45.77.1.2) 账号=fish1 调用方=new-api 模型=gpt-image-2 错误=…`；`requests.jsonl` 里对应 `ip` / `ip_src`（`xff` 或 `remote`）/ `ip_chain` / `egress` / `egress_proxy`（口令脱敏）/ `exit_ip` / `exit_checked`，搜索框可直接按这些值过滤。类型标签（`文生图` / `图生图` / `文生视频` / `图生视频` / `语音合成` / `克隆合成`）取自请求体 `image` 与模型参数表；`REQUEST_LOG_LINE=0` 可关掉逐条日志。
- **人机验证**：容器启动时先预热，取到的验证复用 `RECAPTCHA_TTL_SECONDS` 秒，被上游判过期就自动换新重试一次。

## 原理（逆向结论）

- 网页登录态 = `localStorage["token"]`（同时写在同名 cookie 里），以 `Authorization: Bearer <token>` 调 `api.fish.audio`；`GET /user/self` 能查用户 ID，也是判断 token 还有没有效的唯一办法。
- 网页「生成语音」调 `POST /task`（`{"type": "tts", "stream": true, "backend": "drama-3", "parameters": {...}}`），响应是音频流，任务号在响应头 `task-id`。
- 2026-10 起 `/task` 每次都要带 reCAPTCHA Enterprise 分数（`action: playground`），缺了回 400 "Missing reCAPTCHA Enterprise"。服务在无头 Chromium 里打开 fish.audio 的 `robots.txt`，执行和网页同样的脚本取分数；要等 enterprise.js 的完整接口加载完再调用，否则数据中心网络下会报 "render is not a function"。
- 两个钱包：`/wallet/{uid}/package` 是订阅套餐（网页用，`balance` / `total` / `type`），`/wallet/{uid}/api-credit` 是 API 积分（官方 API key 用）。
- 密码登录 `POST /user/token`（body 是 `{email, password, recaptcha, fbp, ttp}`）要带 reCAPTCHA Enterprise token，分数不够回 400 `reCAPTCHA verification failed`。**能过评分的三个条件**（2026-11 实测，同一账号逐项对照）：① UA 里不能有 `HeadlessChrome`；② client hints 的 brands 里必须有 `Google Chrome`（Alpine 的 chromium 默认只报 Chromium）；③ 必须逐字符键入 + 鼠标轨迹，直接设值（`fill` / rod 的 `Input()`）会被判零交互。三条都做到时无头 Chromium 稳定 200，缺任一条有头也被拒。排查评分问题时可用 `LOGIN_HEADED=1` 临时改有头。
- Google / GitHub / Apple 登录走 `/user/oauth-*`，不要求 reCAPTCHA。没有续签接口，token 失效只能重新登录。

## 安全建议

- 公网一定设 `ACCESS_KEY`，容器只绑 `127.0.0.1`，交给反代做 HTTPS。
- 在面板里改过的管理员密钥忘了：到服务器上看 `data/config.json` 里的 `ACCESS_KEY`；把这一项删掉再重启，就退回 `.env` 里的。
- 给每个用途单独发一把使用者 key，泄露了在面板里停用或吊销，不用换管理员密钥。
- `/data` 里是账号 token 和 key，按密码对待；带 `?key=` 的链接也别公开分享。
- 非官方自动化，控制调用频率，账号风险自担。

官方文档：https://docs.fish.audio

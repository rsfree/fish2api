// Fish Audio 网页版 TTS → 本地 API(Go 实现)。
//
// 两种模式:
//  1. API key 模式  POST /api/tts      — 官方 /v1/tts,扣钱包里的"API 积分";
//  2. 网页会话模式  POST /api/web/tts  — 网页前端的 POST /task,扣"订阅套餐 credits"。
//
// 网页会话模式支持多账号:accounts.json 保存账号(本地含明文密码,注意保管)。
// 有浏览器的机器用 rod 驱动真实 Chrome 自动登录(或弹出窗口人工登录),按 JWT exp 定期续期;
// 没浏览器的机器(服务器)只接收 token:本地实例登录后通过 PUSH_URL 推送,或在面板里粘贴。
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// upstream 上游基址。生产恒为官方地址;测试里替换成假服务(见 media_async_e2e_test.go),
// 这样整条链路(计价 → 下单 → 轮询)能离线验证,不花额度。
var upstream = "https://api.fish.audio"

// 上游 Cloudflare 会对无浏览器 UA 的 /task 等请求返回 403 挑战页(2026-11 起;Go 默认的
// Go-http-client/2.0 会被拦)。UA 与 client hints 必须来自同一个版本号,否则"自称 Chrome
// 却没有 sec-ch-ua"本身就是一条矛盾指纹。
const (
	chromeMajor = "136"
	chromeBuild = chromeMajor + ".0.7103.113"
	browserUA   = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + chromeBuild + " Safari/537.36"
)

var (
	store   = NewAccountStore()
	pushURL = strings.TrimRight(os.Getenv("PUSH_URL"), "/") // 本地登录拿到的 token 推送到这台服务器
	pushKey = os.Getenv("PUSH_KEY")                         // 那台服务器的 ACCESS_KEY
)

// version 由构建时注入:go build -ldflags "-X main.version=1.2.3"。
// 源码直接 go run / go build 时为 dev。/health 回显它,发版流水线据此断言镜像自报版本。
var version = "dev"

// accountCooldown 账号上游 429/5xx 后冷却多久。面板「设置」里能改、保存即生效(见 admin.go),所以现读。
func accountCooldown() time.Duration {
	return time.Duration(envInt("ACCOUNT_COOLDOWN_SECONDS", 30)) * time.Second
}

// accountCooldownMax 本地指数退避的封顶。默认 5 分钟:一次 429 不该让账号在当天的高峰期
// 连续缺席十几分钟;上游给了更长的 Retry-After 时仍以上游为准。
func accountCooldownMax() time.Duration {
	return time.Duration(envInt("ACCOUNT_COOLDOWN_MAX_SECONDS", 300)) * time.Second
}

func logf(format string, args ...any) { log.Printf(format, args...) }

// ---------------------------------------------------------------- 工具

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// fail 错误体同时带 detail(本项目)和 error.message(OpenAI 格式,new-api 这类客户端会显示它)。
func fail(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"detail": msg, "error": map[string]any{"message": msg, "type": "fish_tts_api"}})
}

// guard 设了 ACCESS_KEY 时 /api/*、/v1/*、/async/*、/compat/* 必须带对密钥;/、/health 和公开声音库 /model 不拦,
// 面板靠 /health 得知要不要密钥。
// 两级钥匙:ACCESS_KEY=管理员(全部接口);面板「API Keys」里发的=使用者(只能调合成与查询,见 apikeys.go 的 userAllowed)。
// 支持三种传法:Authorization: Bearer <key> / X-Api-Key: <key> / ?key=<key>(OpenAI 客户端通吃)。
// 认出的密钥名放进请求上下文,请求记录里按它统计(没设 ACCESS_KEY 时不拦,但带了 key 照样认名字)。
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !(strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/async/") || strings.HasPrefix(r.URL.Path, "/compat/")) {
			next.ServeHTTP(w, r)
			return
		}
		name, level := keyOf(requestKey(r))
		r = r.WithContext(context.WithValue(r.Context(), callerCtx{}, name))
		if os.Getenv("ACCESS_KEY") == "" { // 面板「设置」里能改,所以现读
			next.ServeHTTP(w, r)
			return
		}
		// 媒体文件下载走 <img>/<video> 标签,带不了 Authorization 头,放行带有效签名的请求
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/web/media/") && strings.HasSuffix(r.URL.Path, "/file") {
			// 校验对象 = 去掉 &sig=... 之后的 RequestURI(与签名端 raw 字节一致)
			sig := r.URL.Query().Get("sig")
			signed := strings.TrimSuffix(r.URL.RequestURI(), "&sig="+sig)
			if sig != "" && mediaSignVerify(signed, sig) {
				next.ServeHTTP(w, r)
				return
			}
		}
		switch level {
		case 2: // 管理员
			next.ServeHTTP(w, r)
		case 1: // 使用者:只能合成与查询;账号、密钥、设置、记录这些管理接口一律拒绝
			if !userAllowed(r.URL.Path) {
				fail(w, 403, "使用者 API key 只能调合成与查询接口,管理操作需要管理员密钥(ACCESS_KEY)")
				return
			}
			next.ServeHTTP(w, r)
		case -1:
			fail(w, 401, "这把 API key 已在面板里停用")
		default:
			w.Header().Set("WWW-Authenticate", `Bearer realm="fish2api"`)
			fail(w, 401, "需要访问密钥:Authorization: Bearer <key>(管理员用 ACCESS_KEY,使用者用 API key)")
		}
	})
}

// cors 让浏览器里的插件能直接跨域调用。鉴权靠请求头里的 key、不用 cookie,别的网站拿不到 key,
// 所以放开任意来源;预检(OPTIONS)不带 key,直接回 204。
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Expose-Headers", "X-Task-Id, X-Cache, X-Clone-Voice-Id, X-Fish-Channel, X-Fish-Trace-Id")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			h.Set("Access-Control-Allow-Headers", cmp.Or(r.Header.Get("Access-Control-Request-Headers"), "Authorization, Content-Type"))
			h.Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// pushToken 把本地拿到的 token 推给 PUSH_URL 指向的服务器;没设 PUSH_URL 就什么都不做。
// 连不上时隔 30 秒再试,最多 5 次(刚开机时服务器可能还没通);密钥不对这类 4xx 不重试。
func pushToken(a Account) {
	if pushURL == "" || a.Token == "" {
		return
	}
	body, _ := json.Marshal(map[string]string{"token": a.Token, "email": a.Email, "team_id": a.TeamID, "workspace_id": a.WorkspaceID})
	for i := 1; ; i++ {
		err := pushOnce(a.Name, body)
		if err == nil {
			logf("账号 %s 的 token 已推送到 %s", a.Name, pushURL)
			return
		}
		logf("账号 %s 的 token 推送到 %s 失败(第 %d 次): %v", a.Name, pushURL, i, err)
		if i >= 5 || strings.HasPrefix(err.Error(), "HTTP 4") {
			return
		}
		time.Sleep(30 * time.Second)
	}
}

func pushOnce(name string, body []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "PUT", pushURL+"/api/accounts/"+url.PathEscape(name)+"/token", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if pushKey != "" {
		req.Header.Set("Authorization", "Bearer "+pushKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// readJSON 解析请求体(最多 4MB)到 v;v 里预先填好的字段就是默认值,请求里给了才覆盖。
// maxRequestBody 单次请求体上限,默认 64 MiB(与 nginx 的 client_max_body_size 对齐)。
// 参考图走 base64 会膨胀 4/3,30–50MB 的图生图请求是正常体积,不能按文本请求的 4MB 卡。
func maxRequestBody() int64 {
	mb := envInt("MAX_REQUEST_BODY_MB", 64)
	if mb < 1 {
		mb = 1
	}
	if mb > 512 {
		mb = 512
	}
	return int64(mb) << 20
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, maxRequestBody())).Decode(v)
}

// upRequest 发一次上游请求。cred 决定走哪个出口：账号绑定后强制走它自己的 IP，
// 未绑定（cred 为 nil 或 EgressID 为空）才用进程默认出口。
func upRequest(ctx context.Context, cred *WebCred, method, path string, headers map[string]string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, upstream+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", browserUA)
	}
	// 只有带 body 的请求才发 Content-Type;GET 也带 application/json 不像浏览器。
	if len(body) > 0 && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	// 出口正在被挑战时一律不发,避免把风控从"挑战"升级成"封禁"。
	// 绑定出口的账号只看自己的熔断，不再被别的出口的挑战连坐。
	eg, client, err := egresses.forCred(cred)
	if err != nil {
		return nil, err
	}
	if d := egressBlockedFor(eg); d > 0 {
		return nil, fmt.Errorf("%w(还需 %s)", errEgressBlocked, d.Round(time.Second))
	}
	return client.Do(req)
}

// proxyJSON 把上游 GET 的 JSON 响应(含错误)原样转给调用方。
func proxyJSON(w http.ResponseWriter, r *http.Request, path string, headers map[string]string) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	resp, err := upRequest(ctx, nil, "GET", path, headers, nil)
	if err != nil {
		fail(w, 502, "上游请求失败: "+err.Error())
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// flushWriter 每写一块就 flush,音频边收边发。
type flushWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	_ = f.rc.Flush()
	return n, err
}

// streamBack 把上游音频流原样回给调用方;上游报错时沿用它的 Content-Type(JSON)。
func streamBack(w http.ResponseWriter, resp *http.Response, mediaType string) {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		mediaType = cmp.Or(resp.Header.Get("Content-Type"), "application/json")
	}
	w.Header().Set("Content-Type", mediaType)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(flushWriter{w, http.NewResponseController(w)}, resp.Body)
}

// streamBackCaching 和 streamBack 一样边收边发,成功(200)时顺便把整段音频存进缓存;
// 客户端中途断开、或音频超过单条上限时不存。
func streamBackCaching(w http.ResponseWriter, resp *http.Response, mediaType, key string) {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		streamNon200(w, resp)
		return
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("X-Cache", "MISS")
	w.WriteHeader(resp.StatusCode)
	cw := &capWriter{max: ttsCache.itemLimit()}
	_, err := io.Copy(io.MultiWriter(flushWriter{w, http.NewResponseController(w)}, cw), resp.Body)
	if err == nil && !cw.overflow && cw.buf.Len() > 0 {
		ttsCache.put(key, cw.buf.Bytes(), mediaType)
	}
}

func streamNon200(w http.ResponseWriter, resp *http.Response) {
	mediaType := cmp.Or(resp.Header.Get("Content-Type"), "application/json")
	w.Header().Set("Content-Type", mediaType)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(flushWriter{w, http.NewResponseController(w)}, resp.Body)
}

// capWriter 边写边攒,但攒到 max 就停止攒(仍假装全部写入,不打断给客户端的流),用 overflow 标记"太大别缓存"。
type capWriter struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (c *capWriter) Write(p []byte) (int, error) {
	if !c.overflow {
		if c.max > 0 && c.buf.Len()+len(p) > c.max {
			c.overflow = true
			c.buf.Reset() // 太大就别白占内存
		} else {
			c.buf.Write(p)
		}
	}
	return len(p), nil
}

// hasVoice 请求是否明确指定了声音(字符串非空或多说话人数组);没指定时 fish 用账号默认声音,随账号而变,不缓存。
func hasVoice(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case string:
		return t != ""
	default:
		return true
	}
}

var audioMIME = map[string]string{
	"mp3": "audio/mpeg", "wav": "audio/wav", "pcm": "application/octet-stream", "opus": "audio/opus",
}

func mimeOf(format string) string { return cmp.Or(audioMIME[format], "application/octet-stream") }

// ---------------------------------------------------------------- 凭证解析

// apiKeyHeaders API key 来源:请求头 X-Fish-Key > 环境变量 FISH_API_KEY;都没有返回 nil。
func apiKeyHeaders(r *http.Request) map[string]string {
	key := cmp.Or(r.Header.Get("X-Fish-Key"), os.Getenv("FISH_API_KEY"))
	if key == "" {
		return nil
	}
	return map[string]string{"Authorization": "Bearer " + key}
}

// resolveWebCred 网页 JWT 来源:X-Fish-Web-Token > 账号库(X-Account / ?account= 指定,否则轮询)> FISH_WEB_TOKEN。
// 只读查询用:不受模型级冷却影响(查余额/任务状态不该被"生图刚被限流"挡住)。
func resolveWebCred(r *http.Request) (*WebCred, error) { return resolveCred(r, false, false, "") }

// resolveWebCredFor 花套餐额度的请求(合成/克隆),按 key 隔离冷却:
// 只有该 key 正在冷却的号会被跳过,别的模型/能力照常轮询。
func resolveWebCredFor(r *http.Request, key string) (*WebCred, error) {
	return resolveCred(r, true, false, key)
}

// resolveWebCredForFree 官方免费档(/v1/tts + -free 模型)直连:不花订阅 credits,
// 所以挑号时不因套餐余额用完(CreditOut)跳过账号(余额 0 也能调免费档)。
func resolveWebCredForFree(r *http.Request, key string) (*WebCred, error) {
	return resolveCred(r, false, false, key)
}

// resolveWebCredImage 给生图/生视频用:除了跳过额度用完的号,还要跳过「今天 3 张已用完」
// 以及「这个模型正在冷却」的号。
func resolveWebCredImage(r *http.Request, key string) (*WebCred, error) {
	return resolveCred(r, true, true, key)
}

// resolveCred 同上;spend=true 是花套餐额度的请求,轮询时跳过额度用完的账号;
// image=true 再叠加生图的每日限额过滤(见 Account.imageLeft);
// key 是冷却维度(见 ttsCoolKey / mediaCoolKey),空 = 只看账号级冷却。
func resolveCred(r *http.Request, spend, image bool, key string) (*WebCred, error) {
	if t := r.Header.Get("X-Fish-Web-Token"); t != "" {
		return &WebCred{Token: t}, nil
	}
	name := cmp.Or(r.Header.Get("X-Account"), r.URL.Query().Get("account"))
	var cred *WebCred
	var err error
	// 同一把调用方 key(或同一来源 IP)固定用一个号,避免"一个客户端每请求换一个账号";
	// 显式指定账号时不参与粘性。单 key 高并发场景可设 ACCOUNT_STICKY=0 退回纯轮询。
	affinity := ""
	if name == "" && os.Getenv("ACCOUNT_STICKY") != "0" {
		affinity = affinityOf(r)
	}
	cred, err = store.PickFor(affinity, name, spend, image, key)
	if err == nil {
		// 请求记录里记下实际用的账号、出口、身份、出站 IP：出问题时能归因到具体 IP/身份。
		rec := recOf(r)
		if cred.Account != nil {
			rec.Account = cred.Account.Name
		}
		rec.Egress = cred.EgressID
		if eg := egressSnapshot(cred); eg != nil {
			rec.Egress = eg.ID
			rec.ExitIP = eg.ExitIP
			rec.EgressProxy = eg.Proxy
			if eg.LastCheck > 0 {
				rec.ExitChecked = int64(eg.LastCheck * 1000)
			}
		}
		rec.Identity = identityDigest(identityOf(cred))
		return cred, nil
	}
	if t := os.Getenv("FISH_WEB_TOKEN"); t != "" {
		return &WebCred{Token: t}, nil
	}
	return nil, err
}

var errTokenInvalid = errors.New("token 无效或已失效(上游 401)")

// whoami 用 token 调 /user/self 拿用户 ID 和邮箱。网页 token 是不透明的会话串,这是唯一能判断它还有没有效的办法。
func whoami(cred *WebCred) (id, email string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := upRequest(ctx, cred, "GET", "/user/self", webHeaders(cred), nil)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return "", "", errTokenInvalid
	}
	if resp.StatusCode != 200 {
		return "", "", fmt.Errorf("上游 /user/self 返回 HTTP %d", resp.StatusCode)
	}
	var me struct {
		ID    string `json:"_id"`
		Email string `json:"email"`
	}
	if json.NewDecoder(resp.Body).Decode(&me) != nil || me.ID == "" {
		return "", "", errors.New("上游 /user/self 响应里没有 _id")
	}
	return me.ID, me.Email, nil
}

// tokenOK 浏览器里收割到的 token 先问一下上游认不认(配置目录里可能留着已登出的旧 token);网络错误时放行。
func tokenOK(token string) bool {
	_, _, err := whoami(&WebCred{Token: token})
	return !errors.Is(err, errTokenInvalid)
}

func webHeaders(cred *WebCred) map[string]string {
	h := map[string]string{
		"Authorization":   "Bearer " + cred.Token,
		"Accept":          "*/*",
		"Accept-Language": "en-US,en;q=0.9",
		"Origin":          "https://fish.audio",
		"Referer":         "https://fish.audio/",
		"User-Agent":      browserUA,
		// client hints 与 UA 同版本,sec-fetch-* 与 fish.audio → api.fish.audio 的跨子域请求一致。
		"sec-ch-ua":          `"Chromium";v="` + chromeMajor + `", "Google Chrome";v="` + chromeMajor + `", "Not.A/Brand";v="99"`,
		"sec-ch-ua-mobile":   "?0",
		"sec-ch-ua-platform": `"Windows"`,
		"Sec-Fetch-Dest":     "empty",
		"Sec-Fetch-Mode":     "cors",
		"Sec-Fetch-Site":     "same-site",
		"Priority":           "u=1, i",
	}
	if cred.TeamID != "" {
		h["x-team-id"] = cred.TeamID
	}
	if cred.WorkspaceID != "" {
		h["x-workspace-id"] = cred.WorkspaceID
	}
	// 绑定了身份的账号，请求头必须和它浏览器外壳同源：UA、client hints、语言
	// 任何一项对不上，都是“页面说 A、请求说 B”的现成破绽。
	for k, v := range identityOf(cred).headers() {
		h[k] = v
	}
	return h
}

// ---------------------------------------------------------------- 基础端点

func handleHealth(w http.ResponseWriter, r *http.Request) {
	total, usable := store.Stats()
	list := egresses.List()
	egressHealthy := 0
	for _, e := range list {
		if e.Enabled && e.Healthy {
			egressHealthy++
		}
	}
	writeJSON(w, 200, map[string]any{
		"egresses_total":       len(list),
		"egresses_healthy":     egressHealthy,
		"status":               "ok",
		"version":              version,
		"api_key_configured":   os.Getenv("FISH_API_KEY") != "",
		"web_token_configured": os.Getenv("FISH_WEB_TOKEN") != "",
		"accounts_total":       total,
		"accounts_valid":       usable,
		"browser_login":        hasBrowser && !loginDisabled, // 容器里装了 chromium 也没有显示器,登录仍不可用
		"headless_login":       hasBrowser,                   // 无头登录(邮箱密码 / OAuth 续期)只需要浏览器,不需要显示器
		"access_key_required":  os.Getenv("ACCESS_KEY") != "",
		"user_api_keys":        keyCount(), // 使用者 key 数量(不回显内容)
		"push_url":             pushURL,
	})
}

func handleModels(w http.ResponseWriter, r *http.Request) {
	// credits_per_byte:网页合成扣套餐 credits 的口径,按输入文本的 UTF-8 字节计,1 字节 = 1 credit。
	// 2026-12-15 实测:七个网页 backend(drama-3 / s3-pro / s2.1-pro / s2-pro / s1 / 隐藏的 speech-1.5 / speech-1.6)
	// 全部同价 1 credit/字节。上游调价时,这里和面板「语音合成」页的预估一起改。
	// -free 档走官方 /v1/tts,用账号网页 token 直连,不扣套餐额度(见 serveAPIFreeTTS)。
	writeJSON(w, 200, map[string]any{"models": []map[string]any{
		{"id": "s3-pro", "name": "Fish Audio S3 Pro", "note": "最新推荐模型,68 语言", "credits_per_byte": 1},
		{"id": "drama-3", "name": "Fish Audio Drama 3", "note": "网页默认,擅长表演/多说话人", "credits_per_byte": 1},
		{"id": "s2.1-pro", "name": "S2.1 Pro", "note": "上一代旗舰", "credits_per_byte": 1},
		{"id": "s2-pro", "name": "S2 Pro", "note": "支持多说话人 model_id 数组", "credits_per_byte": 1},
		{"id": "s2.1-pro-free", "name": "S2.1 Pro Free", "note": "官方 API 免费档(账号网页 token 直连,不扣套餐)"},
		{"id": "s3-pro-free", "name": "S3 Pro Free", "note": "官方 API 免费档(账号网页 token 直连,不扣套餐)"},
		{"id": "s1", "name": "S1", "note": "旧模型(2026-12-31 退役)", "credits_per_byte": 1},
	}})
}

// ---------------------------------------------------------------- 音色(匿名可查)

func handleVoices(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query() // 查询参数原样转给上游 /model,只补分页默认值
	if q.Get("page_size") == "" {
		q.Set("page_size", "20")
	}
	if q.Get("page_number") == "" {
		q.Set("page_number", "1")
	}
	proxyJSON(w, r, "/model?"+q.Encode(), apiKeyHeaders(r))
}

func handleVoiceDetail(w http.ResponseWriter, r *http.Request) {
	proxyJSON(w, r, "/model/"+url.PathEscape(r.PathValue("id")), apiKeyHeaders(r))
}

// ---------------------------------------------------------------- 模式 1:API key(/v1/tts,扣 API 积分)

type apiTTSRequest struct {
	Text        string         `json:"text"`
	VoiceID     string         `json:"voice_id"`
	Model       string         `json:"model"`
	Format      string         `json:"format"`
	Prosody     map[string]any `json:"prosody"`
	Temperature float64        `json:"temperature"`
	TopP        float64        `json:"top_p"`
	Normalize   bool           `json:"normalize"`
	Language    string         `json:"language"`
	SampleRate  int            `json:"sample_rate"`
	Mp3Bitrate  int            `json:"mp3_bitrate"`
	Latency     string         `json:"latency"`
	ChunkLength int            `json:"chunk_length"`
	Features    []string       `json:"features"`
	Extra       map[string]any `json:"extra"`
	AudioURL    string         `json:"audio_url"` // 官方 API 模式暂不支持，显式 400
	Consent     bool           `json:"consent"`
}

func handleAPIKeyTTS(w http.ResponseWriter, r *http.Request) {
	in := apiTTSRequest{ // 默认值;prosody 按键合并,缺的键用默认
		Model: "s2.1-pro", Format: "mp3", Prosody: map[string]any{"speed": 1.0, "volume": 0.0},
		Temperature: 0.7, TopP: 0.7, Normalize: true, Mp3Bitrate: 128, Latency: "normal", ChunkLength: 300,
		Features: []string{},
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if in.AudioURL != "" {
		fail(w, 400, "API key 模式暂不支持 audio_url；请用 /v1/audio/speech（网页额度）或 extra.references（需 API 积分）")
		return
	}
	if in.Text == "" {
		fail(w, 400, "text 不能为空")
		return
	}
	headers := apiKeyHeaders(r)
	model := cleanAPIModel(in.Model)
	if headers == nil {
		if backend, free := freeAPIModels[model]; free {
			in.Model = model
			serveAPIFreeTTS(w, r, &in, backend)
			return
		}
		fail(w, 401, "缺少 API key:设置环境变量 FISH_API_KEY 或请求头 X-Fish-Key(https://fish.audio/app/api-keys/ 创建);或把 model 设为 s3-pro-free / s2.1-pro-free 走账号网页 token 的免费通道")
		return
	}
	payload, err := apiTTSBody(&in)
	if err != nil {
		fail(w, 502, "构造上游请求失败: "+err.Error())
		return
	}
	headers["Content-Type"] = "application/json"
	headers["model"] = in.Model
	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Second)
	defer cancel()
	resp, err := upRequest(ctx, nil, "POST", "/v1/tts", headers, payload)
	if err != nil {
		fail(w, 502, "上游请求失败: "+err.Error())
		return
	}
	streamBack(w, resp, mimeOf(in.Format))
}

// freeAPIModels 官方 /v1/tts 的 $0 免费档。2026-12-15 实测:账号的网页登录 token 可以直接
// 当 Bearer 调 /v1/tts(不扣 API 积分、也不扣订阅套餐 credits),/v1/tts/stream/with-timestamp
// 同样可用。值是对应的网页 /task backend,用于免费直连失效时回退到网页合成(回退会扣套餐 credits)。
// 注意:网页 token 能调 /v1/tts 是未文档化行为(官方 /apikey/self 会 401 拒绝网页 token),
// 所以这里任何非 200 都兜底回退网页通道,并用响应头 X-Fish-Channel 标明实际走的通道。
var freeAPIModels = map[string]string{
	"s3-pro-free":   "s3-pro",
	"s2.1-pro-free": "s2.1-pro",
}

// cleanAPIModel 去掉官方写法里的 fish-audio/ / fish- 前缀与首尾空白。
func cleanAPIModel(model string) string {
	m := strings.TrimSpace(model)
	m = strings.TrimPrefix(m, "fish-audio/")
	m = strings.TrimPrefix(m, "fish-")
	return m
}

// apiTTSBody 把 /api/tts 请求折成官方 /v1/tts 的 JSON body(API key 通道与免费通道共用)。
func apiTTSBody(in *apiTTSRequest) ([]byte, error) {
	up := map[string]any{
		"text": in.Text, "prosody": in.Prosody, "temperature": in.Temperature, "top_p": in.TopP,
		"normalize": in.Normalize, "format": in.Format, "mp3_bitrate": in.Mp3Bitrate,
		"latency": in.Latency, "chunk_length": in.ChunkLength, "features": in.Features,
	}
	if in.VoiceID != "" {
		up["reference_id"] = in.VoiceID
	}
	if in.Language != "" {
		up["language"] = in.Language
	}
	if in.SampleRate > 0 {
		up["sample_rate"] = in.SampleRate
	}
	maps.Copy(up, in.Extra)
	return json.Marshal(up)
}

// serveAPIFreeTTS 用账号网页 token 直调官方 /v1/tts 的免费档;成功不扣任何积分,
// 失败(网页 token 不再被 /v1/tts 接受、免费档下架、上游异常等)回退到网页 /task 的
// 对应同名 backend(正常扣套餐 credits),响应头 X-Fish-Channel 标明实际通道。
func serveAPIFreeTTS(w http.ResponseWriter, r *http.Request, in *apiTTSRequest, fallbackBackend string) {
	cred, err := resolveWebCredForFree(r, ttsCoolKey(fallbackBackend))
	if err != nil {
		failCredErr(w, err)
		return
	}
	payload, err := apiTTSBody(in)
	if err != nil {
		fail(w, 502, "构造上游请求失败: "+err.Error())
		return
	}
	h := webHeaders(cred)
	h["Content-Type"] = "application/json"
	h["model"] = in.Model
	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Second)
	defer cancel()
	resp, err := upRequest(ctx, cred, "POST", "/v1/tts", h, payload)
	if err != nil {
		failUpErr(w, err)
		return
	}
	if resp.StatusCode == http.StatusOK {
		if trace := resp.Header.Get("x-fish-trace-id"); trace != "" {
			w.Header().Set("X-Fish-Trace-Id", trace)
		}
		w.Header().Set("X-Fish-Channel", "api-free")
		streamBack(w, resp, mimeOf(in.Format))
		return
	}
	eb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	logf("官方免费档 %s 直连失败(HTTP %d): %s;回退网页 %s", in.Model, resp.StatusCode, strings.TrimSpace(string(eb)), fallbackBackend)
	w.Header().Set("X-Fish-Channel", "web-task-fallback")
	webIn := webDefaults()
	webIn.Text = in.Text
	webIn.Backend = fallbackBackend
	if in.Format != "" {
		webIn.Format = in.Format
	}
	if in.VoiceID != "" {
		webIn.VoiceID = in.VoiceID
	}
	for k, v := range in.Prosody {
		if k == "speed" || k == "volume" || k == "pitch" {
			webIn.Prosody[k] = v
		}
	}
	if in.Latency != "" {
		webIn.Latency = in.Latency
	}
	n := in.Normalize
	webIn.Normalize = &n
	webIn.cred = cred
	serveWebTTS(w, r, &webIn)
}

// ---------------------------------------------------------------- 模式 2:网页会话(/task,扣订阅套餐 credits)

type webTTSRequest struct {
	Text      string         `json:"text"`
	VoiceID   any            `json:"voice_id"` // string 或 []string(多说话人)
	Backend   string         `json:"backend"`
	Format    string         `json:"format"`
	Prosody   map[string]any `json:"prosody"`
	Latency   string         `json:"latency"`
	Normalize *bool          `json:"normalize"`
	Sampler   map[string]any `json:"sampler"`
	GroupID   string         `json:"group_id"`
	Extra     map[string]any `json:"extra"`
	AudioURL  string         `json:"audio_url"` // 非空时先按它建/复用公开克隆声音
	Consent   bool           `json:"consent"`   // 必须为 true，表示调用方有克隆授权
	cred      *WebCred       `json:"-"`         // 克隆时选定的账号，TTS 复用同一个
}

// buildTaskBody 拼网页前端同款的 POST /task 请求体。
// recaptcha 非空时带上(2026-10 起上游强制要求,见 recaptcha.go)。
func buildTaskBody(in *webTTSRequest, recaptcha string) []byte {
	params := map[string]any{"text": in.Text, "format": in.Format, "prosody": in.Prosody}
	if in.VoiceID != nil {
		params["model_id"] = in.VoiceID
	}
	if in.Latency != "" {
		params["latency"] = in.Latency
	}
	if in.Normalize != nil {
		params["normalize"] = *in.Normalize
	}
	if in.Sampler != nil {
		params["sampler"] = in.Sampler
	}
	model, _ := in.VoiceID.(string) // 顶层 model 取第一个声音
	if ids, ok := in.VoiceID.([]any); ok && len(ids) > 0 {
		model, _ = ids[0].(string)
	}
	top := map[string]any{
		"type": "tts", "stream": true, "model": model, "backend": in.Backend,
		"group_id": in.GroupID, "parameters": params,
	}
	if recaptcha != "" {
		top["recaptcha"] = recaptcha
	}
	maps.Copy(top, in.Extra)
	b, _ := json.Marshal(top)
	return b
}

// webDefaults 网页合成的默认参数(backend 跟网页一样默认 drama-3);prosody 按键合并,缺的键用默认。
func webDefaults() webTTSRequest {
	return webTTSRequest{
		Format: "mp3", Backend: "drama-3",
		Prosody: map[string]any{"speed": 1.0, "pitch": 1.0, "volume": 0.0, "normalize_loudness": true},
	}
}

func handleWebTTS(w http.ResponseWriter, r *http.Request) {
	in := webDefaults()
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if !prepareCloneVoice(w, r, &in) {
		return
	}
	serveWebTTS(w, r, &in)
}

// recaptchaTokenFn 只给测试替换；生产就是 recaptchaTokenFor。
var recaptchaTokenFn = func(cred *WebCred, force bool) (string, error) { return recaptchaTokenFor(cred, force) }

// postTask 发起一次 /task:自动带上 reCAPTCHA token(recaptchaToken 内部有缓存)。
func postTask(ctx context.Context, cred *WebCred, in *webTTSRequest) (*http.Response, error) {
	token, err := recaptchaTokenFn(cred, false)
	if err != nil {
		return nil, err
	}
	return upRequest(ctx, cred, "POST", "/task", webHeaders(cred), buildTaskBody(in, token))
}

// isRecaptchaRejection 上游 400 且在说 reCAPTCHA 的事(缓存的 token 刚好过期/被风控)。
func isRecaptchaRejection(resp *http.Response) bool {
	if resp.StatusCode != 400 {
		return false
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if strings.Contains(strings.ToLower(string(b)), "recaptcha") {
		return true
	}
	resp.Body = io.NopCloser(bytes.NewReader(b)) // 不是验证的事:把读走的 body 放回去,后面原样回给客户端
	return false
}

// postTaskGated 发起 /task 前先过账号节奏闸门:同一个号同时只放一个请求,两次请求之间留间隔 + 抖动。
// 闸门只护住"请求已发出、响应头已到"这一段,不占用后续流式回传的时间。
func postTaskGated(ctx context.Context, cred *WebCred, in *webTTSRequest) (*http.Response, error) {
	release, err := gates.forKey(gateKey(cred)).acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return postTask(ctx, cred, in)
}

// serveWebTTS 选账号、发 /task、401 时换号重试、把音频流回去;/api/web/tts 和 OpenAI 兼容接口共用。
func serveWebTTS(w http.ResponseWriter, r *http.Request, in *webTTSRequest) {
	if in.Text == "" {
		fail(w, 400, "text 不能为空")
		return
	}
	// 结果缓存:同参数命中就直接回放,不打上游、不扣额度、也不取验证分数(没指定声音的不缓存,因默认声音随账号而变)
	canCache := hasVoice(in.VoiceID)
	var key string
	if canCache {
		key = cacheKey(in)
		recOf(r).cacheKey = key // 缓存里还在时,请求记录能回放这条
		if e, ok := ttsCache.get(key); ok {
			w.Header().Set("X-Cache", "HIT")
			w.Header().Set("Content-Type", e.mime)
			_, _ = w.Write(e.data)
			return
		}
	}
	cred := in.cred // 带 audio_url 时已在入口处选好号并建/复用了声音，TTS 必须用同一个号
	// 冷却维度 = 这个 backend。同号在别的模型上被限流不该挡住这次合成，
	// 反过来这次 429 也只冷却这一个 backend。
	coolKey := ttsCoolKey(in.Backend)
	var err error
	if cred == nil {
		cred, err = resolveWebCredFor(r, coolKey)
		if err != nil {
			failCredErr(w, err)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Second)
	defer cancel()

	resp, err := postTaskGated(ctx, cred, in)
	if err != nil {
		failUpErr(w, err)
		return
	}
	if isRecaptchaRejection(resp) { // 缓存的 token 刚好被上游判过期:强制换新重试一次
		logf("reCAPTCHA token 被上游拒绝,强制换新重试")
		if _, terr := recaptchaTokenFn(cred, true); terr != nil {
			fail(w, 502, "重新获取人机验证失败: "+terr.Error())
			return
		}
		resp, err = postTaskGated(ctx, cred, in)
		if err != nil {
			failUpErr(w, err)
			return
		}
	}
	if resp.StatusCode == http.StatusUnauthorized && cred.Account != nil {
		// 账号库里的 token 被上游拒了。不在请求里同步重登 —— 登录是评分最严的端点,
		// 高峰期会把号打成 login_failed;先丢掉 token 交给后台按退避重登,本次换一个号重试。
		name := cred.Account.Name
		resp.Body.Close()
		store.Invalidate(name, "上游 401:token 已失效,已转后台重登")
		store.Save() // 不存的话,重启后死 token 又从文件里读回来、又被当成可用
		recOf(r).Account = ""
		logf("账号 %s 的 token 已失效,已转后台重登", name)
		alt, aerr := resolveWebCredFor(r, coolKey)
		if aerr != nil || alt.Token == cred.Token {
			failRetry(w, http.StatusUnauthorized,
				"账号 "+name+" 的 token 已失效,已转后台重登;稍后重试,或用 X-Account 指定其他账号", 5*time.Second)
			return
		}
		cred = alt
		resp, err = postTaskGated(ctx, cred, in)
		if err != nil {
			failUpErr(w, err)
			return
		}
	}
	if challengeResponse(resp) { // Cloudflare 挑战页:只暂停该账号自己的出口
		resp.Body.Close()
		d := blockEgressFor(egressOf(cred), egressPause())
		logf("上游返回风控挑战页,暂停出站 %s", d.Round(time.Second))
		failRetry(w, http.StatusServiceUnavailable, "上游返回风控挑战页,本机暂停出站,稍后重试", d)
		return
	}
	if cred.Account != nil && (resp.StatusCode == 429 || resp.StatusCode >= 500) {
		// 只冷却这个 backend:上游的限流是按模型算的,账号级一刀切会把还能生图/
		// 用别的模型合成的号一起踢出池子。
		d := store.PenalizeFor(cred.Account.Name, coolKey, retryAfter(resp),
			resp.StatusCode == http.StatusTooManyRequests, fmt.Sprintf("HTTP %d", resp.StatusCode))
		logf("账号 %s 在「%s」上被上游 %d 限流,冷却 %s 后再轮到它(其他模型不受影响)",
			cred.Account.Name, coolLabel(coolKey), resp.StatusCode, d)
	}
	if cred.Account != nil && resp.StatusCode == 402 { // 额度用完:轮询先跳过它,余额涨回来(下个月发额度或充了值)自动放回,见 RefreshLoop
		bal, _ := packageBalance(cred)
		store.SetCreditOut(cred.Account.Name, bal)
		logf("账号 %s 额度用完(还剩 %.0f),轮询先跳过它,余额涨回来自动放回", cred.Account.Name, bal)
	}
	if cred.Account != nil && resp.StatusCode == http.StatusOK {
		store.SuccessFor(cred.Account.Name, coolKey)
	}
	if id := resp.Header.Get("task-id"); id != "" {
		w.Header().Set("X-Task-Id", id)
	}
	if canCache {
		streamBackCaching(w, resp, mimeOf(in.Format), key)
	} else {
		streamBack(w, resp, mimeOf(in.Format))
	}
}

// ---------------------------------------------------------------- OpenAI 兼容(给 new-api / 酒馆这类客户端当 TTS 模型用)

// backendAlias OpenAI 的模型名映射到 Fish backend;其他名字去掉 fish- 前缀后原样当 backend。
var backendAlias = map[string]string{"tts-1": "drama-3", "tts-1-hd": "drama-3", "gpt-4o-mini-tts": "drama-3"}

// handleOpenAIModels 语音模型 + 账号能用的文生图模型(fish- 前缀,见 imageModels),new-api「获取模型」一键填。
func handleOpenAIModels(w http.ResponseWriter, r *http.Request) {
	var data []map[string]any
	for _, id := range append([]string{"s3-pro", "drama-3", "s2.1-pro", "s2-pro", "s1", "tts-1", "tts-1-hd"}, imageModels(r)...) {
		data = append(data, map[string]any{"id": id, "object": "model", "owned_by": "fish-audio"})
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data})
}

// fishExtras Fish 自己的合成参数,和 /api/web/tts 同名同义。OpenAI 接口里放顶层、metadata、
// 或 Fish 官方兼容接口的 provider.options["fish-audio"] 里都行;经 new-api 转发时只有 metadata 会原样保留。
// temperature / top_p / chunk_length 这类官方 API 的参数网页这条路没有,忽略。
type fishExtras struct {
	Prosody    map[string]any    `json:"prosody"` // speed / pitch / volume / normalize_loudness,给几个改几个
	Latency    string            `json:"latency"`
	Normalize  *bool             `json:"normalize"`
	Sampler    map[string]any    `json:"sampler"`
	GroupID    string            `json:"group_id"`
	Extra      map[string]any    `json:"extra"`
	References []json.RawMessage `json:"references"` // 参考音频克隆:网页这条路还没接,收到就报错
	AudioURL   string            `json:"audio_url"`  // 网页模式:先建/复用公开克隆声音，再合成
	Consent    bool              `json:"consent"`    // audio_url 必填，表示有克隆授权
}

func (x fishExtras) applyTo(req *webTTSRequest) {
	maps.Copy(req.Prosody, x.Prosody)
	req.Latency = cmp.Or(x.Latency, req.Latency)
	req.GroupID = cmp.Or(x.GroupID, req.GroupID)
	if x.Normalize != nil {
		req.Normalize = x.Normalize
	}
	if x.Sampler != nil {
		req.Sampler = x.Sampler
	}
	if x.Extra != nil {
		req.Extra = x.Extra
	}
}

// handleOpenAISpeech POST /v1/audio/speech(OpenAI)和 /compat/v1/audio/speech(Fish 官方兼容接口同款,
// 插件把地址从 api.fish.audio 换过来就能用):{model, input, voice, response_format, speed} → 音频。
// model 认 fish-audio/s2.1-pro 这种官方写法(-free 档换成网页的同名模型);voice 给 Fish 声音 ID 或声音名字
// (按名字搜第一个匹配),多人对话用逗号隔开,留空或 default 用账号默认声音;走网页会话,扣订阅套餐。
// Fish 自己的参数见 fishExtras;优先级和官方一样:provider.options > metadata > 顶层。
func handleOpenAISpeech(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Model          string     `json:"model"`
		Input          string     `json:"input"`
		Voice          string     `json:"voice"`
		ResponseFormat string     `json:"response_format"`
		Speed          float64    `json:"speed"`
		Metadata       fishExtras `json:"metadata"`
		Provider       struct {
			Options struct {
				Fish fishExtras `json:"fish-audio"`
			} `json:"options"`
		} `json:"provider"`
		fishExtras
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	voiceURL, voiceConsent := voiceFieldClone(in.Voice)
	audioURL := cmp.Or(in.AudioURL, in.Metadata.AudioURL, in.Provider.Options.Fish.AudioURL, voiceURL)
	consent := in.Consent || in.Metadata.Consent || in.Provider.Options.Fish.Consent || voiceConsent
	if len(in.References)+len(in.Metadata.References)+len(in.Provider.Options.Fish.References) > 0 {
		if audioURL != "" {
			fail(w, 400, "audio_url 与 references 不能同时使用:audio_url 走网页公开克隆,references 走官方 API")
			return
		}
		fail(w, 400, "暂不支持参考音频克隆(references):fish2api 走网页额度,网页这条路还没接参考音频")
		return
	}
	req := webDefaults()
	req.Text = in.Input
	if backend := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(in.Model, "fish-audio/"), "fish-"), "-free"); backend != "" {
		req.Backend = cmp.Or(backendAlias[backend], backend)
	}
	if strings.HasPrefix(r.URL.Path, "/compat/") {
		req.Format = "pcm" // 和官方兼容接口一样,没写 response_format 时给 pcm
	}
	if audioMIME[in.ResponseFormat] != "" {
		req.Format = in.ResponseFormat
	}
	if in.Speed > 0 {
		req.Prosody["speed"] = in.Speed
	}
	in.fishExtras.applyTo(&req)
	in.Metadata.applyTo(&req)
	in.Provider.Options.Fish.applyTo(&req)
	if audioURL != "" {
		cred, err := resolveWebCredFor(r, cloneCoolKey)
		if err != nil {
			failCredErr(w, err)
			return
		}
		cloneCtx, cancel := context.WithTimeout(r.Context(), cloneTimeout)
		id, err := cloneVoiceForRequest(cloneCtx, r, cred, audioURL, consent)
		cancel()
		if err != nil {
			failCloneErr(w, err)
			return
		}
		req.VoiceID = id
		req.cred = cred
		w.Header().Set("X-Clone-Voice-Id", id)
	} else if in.Voice != "" && in.Voice != "default" {
		var ids []any
		for v := range strings.SplitSeq(in.Voice, ",") {
			id, err := resolveVoice(r.Context(), strings.TrimSpace(v))
			if err != nil {
				fail(w, 400, err.Error())
				return
			}
			ids = append(ids, id)
		}
		req.VoiceID = ids[0]
		if len(ids) > 1 {
			req.VoiceID = ids // 多说话人
		}
	}
	serveWebTTS(w, r, &req)
}

var voiceCache sync.Map // 声音名字 → 声音 ID

// resolveVoice 把客户端给的 voice 变成 Fish 声音 ID:本身是 32 位 hex 就直接用,否则按名字搜一次并缓存。
func resolveVoice(ctx context.Context, voice string) (string, error) {
	if len(voice) == 32 && strings.Trim(voice, "0123456789abcdef") == "" {
		return voice, nil
	}
	if id, ok := voiceCache.Load(voice); ok {
		return id.(string), nil
	}
	resp, err := upRequest(ctx, nil, "GET", "/model?page_size=1&title="+url.QueryEscape(voice), nil, nil)
	if err != nil {
		return "", fmt.Errorf("搜索声音失败: %w", err)
	}
	defer resp.Body.Close()
	var res struct {
		Items []struct {
			ID    string `json:"_id"`
			Title string `json:"title"`
		} `json:"items"`
	}
	if json.NewDecoder(resp.Body).Decode(&res) != nil || len(res.Items) == 0 {
		return "", fmt.Errorf("找不到叫「%s」的声音,可以直接给 32 位声音 ID", voice)
	}
	// 上游搜索是模糊的,瞎写的名字也能搜出东西;给的名字不是标题的一部分就当没找到,免得悄悄用错声音扣积分
	top := res.Items[0]
	if !strings.Contains(strings.ToLower(top.Title), strings.ToLower(voice)) {
		return "", fmt.Errorf("找不到叫「%s」的声音(最接近的是「%s」%s),请用准确的名字或 32 位声音 ID", voice, top.Title, top.ID)
	}
	logf("声音「%s」→ %s(%s)", voice, top.ID, top.Title)
	voiceCache.Store(voice, top.ID)
	return top.ID, nil
}

// ---------------------------------------------------------------- 网页:余额 / 任务状态

func handleWebCredit(w http.ResponseWriter, r *http.Request) {
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	uid := cred.UserID
	if uid == "" { // 账号库里还没记 user_id,或者是请求头直接给的 token
		var err error
		if uid, _, err = whoami(cred); err != nil {
			if errors.Is(err, errEgressUnavailable) {
				fail(w, http.StatusServiceUnavailable, err.Error()) // 出口问题不是 token 问题,别让客户端去换 key
				return
			}
			fail(w, 401, "查不到这个 token 的用户: "+err.Error())
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	h := webHeaders(cred)
	var pkg, apiCredit any // 两个钱包并行查,省一个来回
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pkg = wallet(ctx, cred, "/wallet/"+uid+"/package", h) }()          // 订阅套餐(网页用)
	go func() { defer wg.Done(); apiCredit = wallet(ctx, cred, "/wallet/"+uid+"/api-credit", h) }() // API 积分(API key 用)
	wg.Wait()
	writeJSON(w, 200, map[string]any{"user_id": uid, "package": pkg, "api_credit": apiCredit})
}

// packageBalance 账号套餐钱包的余额(含额外额度);查不到返回 false。
func packageBalance(cred *WebCred) (float64, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	raw, ok := wallet(ctx, cred, "/wallet/"+cred.UserID+"/package", webHeaders(cred)).(json.RawMessage)
	var p struct {
		Balance float64 `json:"balance"`
		Extra   float64 `json:"extra_balance"`
	}
	if !ok || json.Unmarshal(raw, &p) != nil {
		return 0, false
	}
	return p.Balance + p.Extra, true
}

// wallet 查一个钱包,返回上游 JSON;失败时返回 {error} 或 {status, body}。
func wallet(ctx context.Context, cred *WebCred, path string, headers map[string]string) any {
	resp, err := upRequest(ctx, cred, "GET", path, headers, nil)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if !json.Valid(b) {
		b, _ = json.Marshal(string(b))
	}
	if resp.StatusCode != 200 {
		return map[string]any{"status": resp.StatusCode, "body": json.RawMessage(b)}
	}
	return json.RawMessage(b)
}

func handleWebTask(w http.ResponseWriter, r *http.Request) {
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	proxyJSON(w, r, "/task/"+url.PathEscape(r.PathValue("task_id")), webHeaders(cred))
}

// ---------------------------------------------------------------- 账号管理

func handleAccountList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"accounts": store.Views()})
}

// handleAccountCooldownClear 手动解除账号冷却(面板「清除冷却」)。冷却只在内存、不落盘,
// 但让用户重启容器来清一个号显然不合理;这里复用与"请求成功"相同的清零语义。
func handleAccountCooldownClear(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !store.ClearCooldown(name) {
		fail(w, 404, "账号不存在: "+name)
		return
	}
	logf("账号 %s 的冷却已被手动清除", name)
	writeJSON(w, 200, map[string]any{"ok": true, "name": name})
}

// handleAccountThaw 手动解冻账号:清冷却、退避档位、当天生图计数、风控日限额与额度用完标记。
// 号池里任何"被跳过"的状态都该有人工出口,不用重启容器。
//
// 返回里带 still_blocked:解冻动不了隔离/token/出口,不写清楚,"已解冻"就会被当成
// "已经在池子里" —— 线上踩过:三个隔离号点了三次解冻,以为恢复了,实际一个都没进池。
func handleAccountThaw(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !store.Thaw(name) {
		fail(w, 404, "账号不存在: "+name)
		return
	}
	logf("账号 %s 已被手动解冻(冷却/生图计数/风控限额/额度用完标记已清零)", name)
	v := store.View(name)
	var blocked []string
	if q, _ := v["quarantine"].(bool); q {
		blocked = append(blocked, "处于隔离状态,点「放回」才会进池")
	}
	if u, ok := v["usable"].(bool); ok && !u {
		blocked = append(blocked, "没有可用 token,先登录或更新 token")
	}
	if e, ok := v["egress_ok"].(bool); ok && !e {
		blocked = append(blocked, "绑定的出口不可用,检查出口探针或解绑")
	}
	writeJSON(w, 200, map[string]any{"ok": true, "name": name, "still_blocked": blocked})
}

func handleAccountAdd(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Account          // name / email / password / token / team_id / workspace_id
		Interactive bool `json:"interactive"` // 保存后立刻弹窗人工登录
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if in.Email == "" && in.Token == "" {
		fail(w, 400, "email 或 token 至少提供一个")
		return
	}
	in.Email = cmp.Or(in.Email, "manual-"+strconv.FormatInt(time.Now().Unix(), 10))
	acc, err := store.Add(in.Account)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	store.Save()
	// 先绑出口再登录：登录浏览器必须从该账号自己的 IP 出去，否则冷 profile + 新 IP 的
	// reCAPTCHA 评分会先被打低，后面的绑定就白做了。
	_, bindWarn := autoBindOrQuarantine(acc.Name)
	// 登录策略:给了 token 直接可用(并推送);要求交互或续期方式是 OAuth(第一次必须人工登一次)→ 弹窗;
	// 有密码 → 自动填表试一次;否则等用户手动登录
	switch {
	case acc.Token != "":
		if !verifyAndPush(w, acc.Name) {
			return
		}
	case in.Interactive || acc.Provider != "":
		_, err = store.Login(acc.Name, true)
	case in.Password != "":
		_, err = store.Login(acc.Name, false)
	}
	respondAccount(w, acc.Name, err, bindWarn)
}

// handleAccountImport 批量导入：落库 → 自动绑出口 → 验证 token。
// 密码账号不在请求里同步登录（14 个号串行等 20 秒不现实），交给 RefreshLoop 后台续；
// 没有空闲出口的账号直接隔离，不在共享 IP 上做任何验证。
func handleAccountImport(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Accounts []struct {
			Name     string `json:"name"`
			Email    string `json:"email"`
			Password string `json:"password"`
			Token    string `json:"token"`
			Provider string `json:"provider"`
		} `json:"accounts"`
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if len(in.Accounts) == 0 {
		fail(w, 400, "accounts 不能为空")
		return
	}
	if len(in.Accounts) > 200 {
		fail(w, 400, "一次最多导入 200 个账号")
		return
	}
	ts := time.Now().Unix()
	results := make([]map[string]any, 0, len(in.Accounts))
	bound, failed := 0, 0
	for i, it := range in.Accounts {
		item := map[string]any{"index": i + 1}
		name := strings.TrimSpace(it.Name)
		email := strings.TrimSpace(it.Email)
		token := strings.TrimSpace(it.Token)
		if name == "" && email != "" {
			name = strings.SplitN(email, "@", 2)[0]
		}
		if name == "" {
			name = fmt.Sprintf("import-%d-%02d", ts, i+1)
		}
		if email == "" && token == "" {
			item["name"], item["error"] = name, "email 或 token 至少提供一个"
			failed++
			results = append(results, item)
			continue
		}
		acc, err := store.Add(Account{Name: name, Email: email, Password: it.Password, Token: token, Provider: it.Provider})
		if err != nil {
			item["name"], item["error"] = name, err.Error()
			failed++
			results = append(results, item)
			continue
		}
		eid, warn := autoBindOrQuarantine(acc.Name)
		item["name"], item["egress_id"] = acc.Name, eid
		if a := store.Get(acc.Name); a != nil {
			item["identity"] = identityDigest(a.Identity)
		}
		if warn != "" {
			item["warning"] = warn
		}
		if eid != "" {
			bound++
		}
		switch {
		case token != "" && warn != "":
			item["status"] = "quarantined" // 没有出口就不在共享 IP 上验证
		case token != "":
			if _, verr := store.Verify(acc.Name); verr != nil {
				item["error"] = "token 验证失败: " + verr.Error()
				failed++
			} else {
				item["status"] = "ok"
			}
		default:
			if warn != "" {
				item["status"] = "quarantined" // 没出口就不排队登录，等绑定后再放回
			} else {
				item["status"] = "pending_login" // RefreshLoop 会用密码自动登
			}
		}
		results = append(results, item)
	}
	store.Save()
	writeJSON(w, 200, map[string]any{
		"results": results, "total": len(in.Accounts), "bound": bound, "failed": failed,
	})
}

// verifyAndPush 粘贴/推送来的 token 先问上游认不认:不认就当场报 400,认就推送到服务器。
func verifyAndPush(w http.ResponseWriter, name string) bool {
	acc, err := store.Verify(name)
	if errors.Is(err, errTokenInvalid) {
		fail(w, 400, "这个 token 上游不认(401):可能复制错了,或者那个浏览器已经退出登录")
		return false
	}
	go pushToken(acc)
	return true
}

// handleAccountPatch 改账号设置:provider(自动续期方式)、plan、force_image、quarantine、weight。
func handleAccountPatch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider   *string `json:"provider"`
		Plan       *string `json:"plan"`
		ForceImage *bool   `json:"force_image"`
		Quarantine *bool   `json:"quarantine"`
		Weight     *int    `json:"weight"`
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	name := r.PathValue("name")
	if in.Provider != nil {
		if *in.Provider != "" && *in.Provider != "github" && *in.Provider != "google" {
			fail(w, 400, "provider 只能是空、github 或 google")
			return
		}
		if !store.SetProvider(name, *in.Provider) {
			fail(w, 404, "账号不存在: "+name)
			return
		}
	}
	if in.Plan != nil {
		switch *in.Plan {
		case "", "free", "plus", "pro":
		default:
			fail(w, 400, "plan 只能是空(自动)、free、plus 或 pro")
			return
		}
		if !store.SetPlan(name, *in.Plan) {
			fail(w, 404, "账号不存在: "+name)
			return
		}
	}
	if in.ForceImage != nil {
		if !store.SetForceImage(name, *in.ForceImage) {
			fail(w, 404, "账号不存在: "+name)
			return
		}
	}
	if in.Quarantine != nil {
		if !store.SetQuarantine(name, *in.Quarantine) {
			fail(w, 404, "账号不存在: "+name)
			return
		}
		if *in.Quarantine {
			logf("账号 %s 已被人工隔离(不进轮询，token/profile 保留)", name)
		} else {
			logf("账号 %s 已放回轮询", name)
		}
	}
	if in.Weight != nil {
		// 1..100:0 会和「不参与」的隔离语义撞车,负数没有意义;上限防止误填把流量全压给单号。
		if *in.Weight < 1 || *in.Weight > 100 {
			fail(w, 400, "weight 只能是 1..100(1 = 平权)")
			return
		}
		if !store.SetWeight(name, *in.Weight) {
			fail(w, 404, "账号不存在: "+name)
			return
		}
	}
	store.Save()
	writeJSON(w, 200, store.View(name))
}

// handleAccountToken 直接给账号一个新 token(面板粘贴 / 本地实例推送),账号不存在就新建。
func handleAccountToken(w http.ResponseWriter, r *http.Request) {
	var in Account
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	in.Name, in.Password = r.PathValue("name"), "" // 名字以路径为准;这条路不收密码
	acc, err := store.Upsert(in)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	store.Save()
	// token 导入同样先绑出口：接下来的 /user/self 校验也要从该账号的 IP 出去。
	_, bindWarn := autoBindOrQuarantine(acc.Name)
	if verifyAndPush(w, acc.Name) {
		view := store.View(acc.Name)
		if bindWarn != "" {
			view["warning"] = bindWarn
		}
		writeJSON(w, 200, view)
	}
}

func handleAccountLogin(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	acc := store.Get(name)
	if acc == nil {
		fail(w, 404, "账号不存在: "+name)
		return
	}
	q := r.URL.Query().Get("interactive")
	// 没存密码且没设续期方式时,唯一出路是交互登录;设了 provider 就按非交互走(服务器上是无头 OAuth 续期)
	_, err := store.Login(name, q == "1" || q == "true" || (acc.Password == "" && acc.Provider == ""))
	respondAccount(w, name, err)
}

// respondAccount 返回账号视图;登录失败/绑定失败时附带 warning(账号本身已保存,HTTP 仍为 200)。
func respondAccount(w http.ResponseWriter, name string, err error, extraWarnings ...string) {
	view := store.View(name)
	var warnings []string
	if err != nil {
		warnings = append(warnings, "登录失败: "+err.Error())
	}
	for _, s := range extraWarnings {
		if s != "" {
			warnings = append(warnings, s)
		}
	}
	if len(warnings) > 0 {
		view["warning"] = strings.Join(warnings, "; ")
	}
	writeJSON(w, 200, view)
}

func handleAccountDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !store.Remove(name) {
		fail(w, 404, "账号不存在: "+name)
		return
	}
	store.Save()
	writeJSON(w, 200, map[string]any{"deleted": name})
}

// ---------------------------------------------------------------- 启动

func listenAddr() string {
	return cmp.Or(os.Getenv("HOST"), "127.0.0.1") + ":" + cmp.Or(os.Getenv("PORT"), "8765")
}

func main() {
	log.SetOutput(io.MultiWriter(os.Stderr, serverLog)) // 日志抄一份给面板「运行日志」页
	loadAdmin()                                         // 面板里改过的设置、使用者 key、请求记录(见 admin.go)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", handleUI)
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /api/models", handleModels)
	mux.HandleFunc("GET /api/voices", handleVoices)
	mux.HandleFunc("GET /api/voices/{id}", handleVoiceDetail)
	mux.HandleFunc("POST /api/tts", logged("api", handleAPIKeyTTS))
	mux.HandleFunc("POST /api/web/tts", logged("web", handleWebTTS))
	mux.HandleFunc("GET /api/web/credit", handleWebCredit)
	mux.HandleFunc("GET /api/web/task/{task_id}", handleWebTask)
	mux.HandleFunc("GET /api/accounts", handleAccountList)
	mux.HandleFunc("POST /api/accounts", handleAccountAdd)
	mux.HandleFunc("POST /api/accounts/import", handleAccountImport) // 批量导入：自动绑出口，没空闲出口自动隔离
	mux.HandleFunc("POST /api/accounts/{name}/login", handleAccountLogin)
	mux.HandleFunc("POST /api/accounts/{name}/bind", handleAccountBind) // 绑定/解绑出口 + 生成身份
	mux.HandleFunc("GET /api/egress", handleEgressList)
	mux.HandleFunc("POST /api/egress", handleEgressUpsert)
	mux.HandleFunc("PATCH /api/egress/{id}", handleEgressPatch)
	mux.HandleFunc("DELETE /api/egress/{id}", handleEgressDelete)
	mux.HandleFunc("POST /api/egress/{id}/probe", handleEgressProbe)
	mux.HandleFunc("GET /api/accounts/{name}/remote/ws", handleRemoteLogin) // 远程浏览器登录(画面推送 + 输入回传)
	mux.HandleFunc("PATCH /api/accounts/{name}", handleAccountPatch)
	mux.HandleFunc("POST /api/accounts/{name}/cooldown/clear", handleAccountCooldownClear)
	mux.HandleFunc("POST /api/accounts/{name}/thaw", handleAccountThaw)
	mux.HandleFunc("PUT /api/accounts/{name}/token", handleAccountToken)
	mux.HandleFunc("DELETE /api/accounts/{name}", handleAccountDelete)
	mux.HandleFunc("GET /api/web/media/models", handleWebMediaModels)
	mux.HandleFunc("GET /api/web/media/entitlements", handleWebMediaEntitlements)
	mux.HandleFunc("GET /api/web/media/schema", handleWebMediaSchema)
	mux.HandleFunc("POST /api/web/media/price", handleWebMediaPrice)
	mux.HandleFunc("POST /api/web/media", logged("media", handleWebMediaGenerate))
	mux.HandleFunc("GET /api/web/media/{group_id}", handleWebMediaStatus)
	mux.HandleFunc("GET /api/web/media/file", handleWebMediaFile)
	mux.HandleFunc("POST /api/web/stt", logged("stt", handleWebSTT))
	mux.HandleFunc("GET /api/web/stt/{task_id}", handleWebSTTStatus)
	mux.HandleFunc("POST /api/web/audio-separation", logged("separation", handleWebAudioSeparation))
	mux.HandleFunc("GET /api/web/audio-separation/{task_id}", handleWebAudioSeparationStatus)
	mux.HandleFunc("POST /api/web/voice-changer", logged("vc", handleWebVoiceChanger))
	mux.HandleFunc("GET /api/web/voice-changer/{task_id}", handleWebVoiceChangerStatus)
	mux.HandleFunc("POST /api/web/sound-effects/price", handleWebSoundEffectsPrice)
	mux.HandleFunc("POST /api/web/sound-effects", logged("sfx", handleWebSoundEffects))
	mux.HandleFunc("GET /api/web/sound-effects/{task_id}", handleWebSoundEffectsStatus)
	mux.HandleFunc("POST /api/web/music", logged("music", handleWebMusic))
	mux.HandleFunc("GET /api/web/music/{music_id}", handleWebMusicStatus)
	mux.HandleFunc("GET /api/web/voice-design/config", handleWebVoiceDesignConfig)
	mux.HandleFunc("GET /api/web/voice-design/batches", handleWebVoiceDesignBatches)
	mux.HandleFunc("POST /api/web/voice-design", logged("voice-design", handleWebVoiceDesign))
	mux.HandleFunc("POST /api/web/voice-design/voices", logged("voice-design", handleWebVoiceDesignVoice))
	mux.HandleFunc("GET /v1/models", handleOpenAIModels)
	mux.HandleFunc("POST /v1/audio/speech", logged("openai", handleOpenAISpeech))
	mux.HandleFunc("POST /compat/v1/audio/speech", logged("openai", handleOpenAISpeech)) // Fish 官方兼容接口同款路径
	mux.HandleFunc("GET /model", handleVoices)                                           // Fish 官方声音库同款路径(公开,不要密钥)
	mux.HandleFunc("GET /model/{id}", handleVoiceDetail)
	mux.HandleFunc("POST /v1/images/generations", logged("media", handleOpenAIImages))
	mux.HandleFunc("POST /async/v1/images/generations", logged("media", handleAsyncImageCreate)) // 异步透传:同 body,回 202 + group_id
	mux.HandleFunc("GET /async/v1/images/generations/{group_id}", handleAsyncImageStatus)
	keyRoutes(mux)
	adminRoutes(mux)

	startZombieReaper()    // 容器内若本进程是 PID1,定期收割孤儿进程留下的僵尸(见 reap_linux.go)
	go store.RefreshLoop() // 始终后台验证 token 有效性、踢掉死 token;有浏览器的机器还会自动重登(见 RefreshLoop)
	egresses.ProbeLoop()   // 定期探测每个出口的真实 IP，漂移/不可达就摘掉对应账号
	Warmup()               // 预热收割浏览器并取一个 token,让首个合成请求免付冷启动(见 recaptcha.go)
	if !hasBrowser {
		logf("本机没有 Chrome/Edge:登录功能关闭,只接收推送/粘贴的 token(服务器模式);token 仍会定期向上游验证")
	}
	if pushURL != "" { // 本地实例启动时把手头可用的 token 都同步一遍
		go func() {
			for _, a := range store.Usable() {
				pushToken(a)
			}
		}()
	}

	addr := listenAddr()
	path, _ := filepath.Abs(store.path)
	logf("Fish Audio TTS API(Go)监听 http://%s,账号库 %s", addr, path)
	log.Fatal(http.ListenAndServe(addr, cors(guard(mux))))
}

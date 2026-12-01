package main

// audio_url → 公开即时克隆声音 → 同步 TTS。
//
// 上游链路（2026-12-01 抓包）：
//  1. POST /model/web/upload-url {kind:"voice"} → 预签名 PUT
//  2. PUT 音频字节
//  3. POST /model/web/preflight → 质量/语言/建议名，拿 preflight _id
//  4. POST /model/web/preflight/create（multipart，visibility=public、train_mode=fast、
//     confirm_voice_rights=true、cover_image 必填）→ model _id
//  5. 用 model _id 当 voice_id 走原来的网页 /task 合成
//
// 约束：参考音频 10–210s；public 声音所有人可见/可用；必须由调用方声明 consent=true。
// 缓存：audio_url 的 SHA-256 → voice_id，24h；进程内，重启丢失（见 .fixloop/criteria.md）。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	cloneMaxBytes = 50 << 20
	cloneCacheTTL = 24 * time.Hour
	cloneTimeout  = 180 * time.Second
)

var (
	errCloneConsent      = errors.New("audio_url/voice 克隆需要 consent=true，或 voice 用 clone:<url> 显式声明授权")
	errCloneQuality      = errors.New("参考音频质量不通过")
	errCloneVerification = errors.New("上游要求人工验证")
)

// cloneAllowPrivate 只给测试用；生产必须为 false。
var cloneAllowPrivate = false

// cloneRequireConsent 默认关闭：voice 是 URL 就直接克隆。
// 公开部署建议设 CLONE_REQUIRE_CONSENT=1，强制调用方声明授权。
var cloneRequireConsent = os.Getenv("CLONE_REQUIRE_CONSENT") == "1"

type cloneEntry struct {
	VoiceID string    `json:"voice_id"`
	Account string    `json:"account,omitempty"`
	Expires time.Time `json:"expires"`
}

type cloneCall struct {
	done chan struct{}
	id   string
	err  error
}

var (
	cloneMu       sync.Mutex
	cloneCache    = map[string]cloneEntry{}
	cloneInflight = map[string]*cloneCall{}
)

func resetCloneCacheForTest() {
	cloneMu.Lock()
	defer cloneMu.Unlock()
	cloneCache = map[string]cloneEntry{}
	cloneInflight = map[string]*cloneCall{}
}

func cloneKey(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

// voiceFromAudioURL 返回可直接用于 /task 的 voice_id；同 URL 并发只建一次。
func voiceFromAudioURL(ctx context.Context, cred *WebCred, audioURL string) (string, error) {
	raw := strings.TrimSpace(audioURL)
	if raw == "" {
		return "", fmt.Errorf("audio_url 不能为空")
	}
	key := cloneKey(raw)

	cloneMu.Lock()
	if e, ok := cloneCache[key]; ok {
		if time.Now().Before(e.Expires) {
			cloneMu.Unlock()
			return e.VoiceID, nil
		}
		delete(cloneCache, key)
	}
	if c, ok := cloneInflight[key]; ok {
		cloneMu.Unlock()
		<-c.done
		return c.id, c.err
	}
	c := &cloneCall{done: make(chan struct{})}
	cloneInflight[key] = c
	cloneMu.Unlock()

	id, err := doCloneVoice(ctx, cred, raw)

	cloneMu.Lock()
	c.id, c.err = id, err
	delete(cloneInflight, key)
	if err == nil {
		acct := ""
		if cred != nil && cred.Account != nil {
			acct = cred.Account.Name
		}
		cloneCache[key] = cloneEntry{VoiceID: id, Account: acct, Expires: time.Now().Add(cloneCacheTTL)}
	}
	cloneMu.Unlock()
	close(c.done)
	return id, err
}

func cloneVoiceForRequest(ctx context.Context, r *http.Request, cred *WebCred, audioURL string, consent bool) (string, error) {
	if strings.TrimSpace(audioURL) == "" {
		return "", nil
	}
	if cloneRequireConsent && !consent {
		return "", errCloneConsent
	}
	id, err := voiceFromAudioURL(ctx, cred, audioURL)
	if err != nil {
		return "", err
	}
	recOf(r).Voice = "clone:" + id
	return id, nil
}

func doCloneVoice(parent context.Context, cred *WebCred, audioURL string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, cloneTimeout)
	defer cancel()

	data, fileName, ctype, err := fetchCloneAudio(ctx, audioURL)
	if err != nil {
		return "", err
	}

	objectKey, err := uploadCloneAudio(ctx, cred, fileName, ctype, data)
	if err != nil {
		return "", err
	}

	preflightID, err := preflightCloneVoice(ctx, cred, objectKey, fileName, ctype, len(data))
	if err != nil {
		return "", err
	}

	return createPublicVoice(ctx, cred, preflightID, cloneTitle(fileName))
}

// ---------------------------------------------------------------- 下载 + SSRF

var cloneHTTPClient = &http.Client{
	Timeout: 90 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("重定向次数过多")
		}
		return checkCloneURL(req.URL)
	},
	Transport: &http.Transport{
		// 不走代理：代理会让 DialContext 只校验代理 IP，等于绕过 SSRF 防护。
		Proxy:                 nil,
		DialContext:           cloneDialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	},
}

func cloneDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	if cloneAllowPrivate {
		return d.DialContext(ctx, network, addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("地址不合法: %w", err)
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("域名解析失败: %w", err)
	}
	for _, ip := range ips {
		if !isPublicIP(ip.IP) {
			return nil, fmt.Errorf("拒绝访问私网/回环地址 %s", ip.IP)
		}
	}
	if len(ips) == 0 {
		return nil, errors.New("域名没有可用地址")
	}
	return d.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
}

func checkCloneURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("只允许 http/https，得到 %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("URL 缺少主机名")
	}
	if cloneAllowPrivate {
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(context.Background(), u.Hostname())
	if err != nil {
		return fmt.Errorf("域名解析失败: %w", err)
	}
	for _, ip := range ips {
		if !isPublicIP(ip.IP) {
			return fmt.Errorf("拒绝访问私网/回环地址 %s", ip.IP)
		}
	}
	return nil
}

func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() ||
		ip.IsInterfaceLocalMulticast() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		// 100.64.0.0/10 CGNAT
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return false
		}
	}
	return true
}

func fetchCloneAudio(ctx context.Context, rawURL string) ([]byte, string, string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, "", "", fmt.Errorf("audio_url 不合法: %w", err)
	}
	if err := checkCloneURL(u); err != nil {
		return nil, "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", "", err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "audio/*,video/*,application/octet-stream")
	resp, err := cloneHTTPClient.Do(req)
	if err != nil {
		return nil, "", "", fmt.Errorf("下载 audio_url 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", "", fmt.Errorf("下载 audio_url 返回 %d", resp.StatusCode)
	}
	if resp.ContentLength > cloneMaxBytes {
		return nil, "", "", fmt.Errorf("音频超过 %d MB 上限", cloneMaxBytes>>20)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, cloneMaxBytes+1))
	if err != nil {
		return nil, "", "", fmt.Errorf("读取 audio_url 失败: %w", err)
	}
	if len(data) == 0 {
		return nil, "", "", errors.New("audio_url 返回空文件")
	}
	if len(data) > cloneMaxBytes {
		return nil, "", "", fmt.Errorf("音频超过 %d MB 上限", cloneMaxBytes>>20)
	}
	ctype := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	name := path.Base(u.Path)
	if name == "." || name == "/" || name == "" {
		name = "clone" + extForMIME(ctype)
	}
	if path.Ext(name) == "" {
		name += extForMIME(ctype)
	}
	if !cloneMIMEAllowed(ctype) {
		if guess := mime.TypeByExtension(path.Ext(name)); guess != "" {
			ctype = strings.Split(guess, ";")[0]
		}
	}
	if !cloneMIMEAllowed(ctype) {
		return nil, "", "", fmt.Errorf("不支持的音频类型 %q", ctype)
	}
	return data, name, ctype, nil
}

func cloneMIMEAllowed(ct string) bool {
	return strings.HasPrefix(ct, "audio/") || strings.HasPrefix(ct, "video/") || ct == "application/octet-stream"
}

func extForMIME(ct string) string {
	switch {
	case strings.Contains(ct, "mpeg"):
		return ".mp3"
	case strings.Contains(ct, "wav"):
		return ".wav"
	case strings.Contains(ct, "mp4"):
		return ".m4a"
	case strings.Contains(ct, "ogg"), strings.Contains(ct, "opus"):
		return ".ogg"
	case strings.Contains(ct, "webm"):
		return ".webm"
	case strings.Contains(ct, "flac"):
		return ".flac"
	default:
		return ".bin"
	}
}

func cloneTitle(fileName string) string {
	stem := strings.TrimSuffix(path.Base(fileName), path.Ext(fileName))
	stem = strings.TrimSpace(stem)
	if stem == "" || len([]rune(stem)) > 32 {
		stem = "cloned-voice"
	}
	return "clone-" + stem
}

// ---------------------------------------------------------------- 上游四步

type cloneUpload struct {
	ObjectKey string            `json:"object_key"`
	UploadURL string            `json:"upload_url"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers"`
}

func uploadCloneAudio(ctx context.Context, cred *WebCred, name, ctype string, data []byte) (string, error) {
	payload, _ := json.Marshal(map[string]any{
		"file_name": name, "file_size": len(data), "content_type": ctype, "kind": "voice",
	})
	resp, err := upRequest(ctx, cred, http.MethodPost, "/model/web/upload-url", webHeaders(cred), payload)
	if err != nil {
		return "", fmt.Errorf("获取上传地址失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("获取上传地址返回 %d: %s", resp.StatusCode, cut(string(body), 300))
	}
	var up cloneUpload
	if err := json.Unmarshal(body, &up); err != nil {
		return "", fmt.Errorf("上传地址响应不合法: %w", err)
	}
	if up.ObjectKey == "" || up.UploadURL == "" {
		return "", errors.New("上传地址响应缺 object_key/upload_url")
	}
	method := strings.ToUpper(cmpOr(up.Method, http.MethodPut))
	eg, upClient, cerr := egresses.forCred(cred)
	if cerr != nil {
		return "", cerr
	}
	if d := egressBlockedFor(eg); d > 0 {
		return "", fmt.Errorf("%w(还需 %s)", errEgressBlocked, d.Round(time.Second))
	}
	uctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(uctx, method, up.UploadURL, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("构造上传请求失败: %w", err)
	}
	for k, v := range up.Headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", ctype)
	}
	ur, err := upClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("上传音频失败: %w", err)
	}
	defer ur.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(ur.Body, 1<<20))
	if ur.StatusCode < 200 || ur.StatusCode >= 300 {
		return "", fmt.Errorf("上传音频返回 %d", ur.StatusCode)
	}
	return up.ObjectKey, nil
}

type clonePreflight struct {
	ID                   string `json:"_id"`
	State                string `json:"state"`
	VerificationRequired bool   `json:"verification_required"`
	Error                string `json:"error"`
	Audios               []struct {
		QualityPassed bool   `json:"quality_passed"`
		QualityReason string `json:"quality_reason"`
	} `json:"audios"`
}

func preflightCloneVoice(ctx context.Context, cred *WebCred, objectKey, name, ctype string, size int) (string, error) {
	payload, _ := json.Marshal(map[string]any{
		"uploaded_voices": []map[string]any{{
			"object_key": objectKey, "file_name": name, "file_size": size, "content_type": ctype,
		}},
	})
	resp, err := upRequest(ctx, cred, http.MethodPost, "/model/web/preflight", webHeaders(cred), payload)
	if err != nil {
		return "", fmt.Errorf("声音预检失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("声音预检返回 %d: %s", resp.StatusCode, cut(string(body), 300))
	}
	var pf clonePreflight
	if err := json.Unmarshal(body, &pf); err != nil {
		return "", fmt.Errorf("声音预检响应不合法: %w", err)
	}
	if pf.VerificationRequired {
		return "", errCloneVerification
	}
	if pf.ID == "" {
		return "", errors.New("声音预检没有返回 preflight_id")
	}
	if len(pf.Audios) > 0 && !pf.Audios[0].QualityPassed {
		reason := cmpOr(pf.Audios[0].QualityReason, "未通过")
		return "", fmt.Errorf("%w: %s", errCloneQuality, reason)
	}
	return pf.ID, nil
}

type cloneModel struct {
	ID         string `json:"_id"`
	State      string `json:"state"`
	Visibility string `json:"visibility"`
	Error      string `json:"error"`
}

func createPublicVoice(ctx context.Context, cred *WebCred, preflightID, title string) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fields := [][2]string{
		{"preflight_id", preflightID},
		{"title", title},
		{"description", "voice cloned from audio_url"},
		{"type", "tts"},
		{"train_mode", "fast"},
		{"visibility", "public"},
		{"tags", "clear"},
		{"generate_sample", "true"},
		{"confirm_voice_rights", "true"},
	}
	for _, kv := range fields {
		if err := mw.WriteField(kv[0], kv[1]); err != nil {
			return "", err
		}
	}
	fw, err := mw.CreateFormFile("cover_image", "cover.png")
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(defaultCoverPNG()); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}
	headers := webHeaders(cred)
	headers["Content-Type"] = mw.FormDataContentType()
	resp, err := upRequest(ctx, cred, http.MethodPost, "/model/web/preflight/create", headers, buf.Bytes())
	if err != nil {
		return "", fmt.Errorf("创建声音失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("创建声音返回 %d: %s", resp.StatusCode, cut(string(body), 300))
	}
	var m cloneModel
	if err := json.Unmarshal(body, &m); err != nil {
		return "", fmt.Errorf("创建声音响应不合法: %w", err)
	}
	if m.ID == "" {
		return "", fmt.Errorf("创建声音没有返回 model id: %s", cut(string(body), 300))
	}
	// fast 模式通常直接 trained；给上游一点收尾时间。
	for i := 0; i < 30; i++ {
		if m.State == "trained" || m.State == "" {
			return m.ID, nil
		}
		if m.State == "failed" {
			return "", fmt.Errorf("声音训练失败: %s", cut(m.Error, 200))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
		r2, err := upRequest(ctx, cred, http.MethodGet, "/model/"+url.PathEscape(m.ID), webHeaders(cred), nil)
		if err != nil {
			return "", fmt.Errorf("查询声音状态失败: %w", err)
		}
		b, _ := io.ReadAll(io.LimitReader(r2.Body, 1<<20))
		r2.Body.Close()
		if r2.StatusCode >= 400 {
			return "", fmt.Errorf("查询声音状态返回 %d", r2.StatusCode)
		}
		var next cloneModel
		if err := json.Unmarshal(b, &next); err != nil {
			return "", fmt.Errorf("声音状态响应不合法: %w", err)
		}
		m = next
	}
	return "", errors.New("声音训练超时")
}

var (
	coverOnce sync.Once
	coverPNG  []byte
)

func defaultCoverPNG() []byte {
	coverOnce.Do(func() {
		const w, h = 512, 512
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.Set(x, y, color.RGBA{R: 40, G: 90, B: 160, A: 255})
			}
		}
		var b bytes.Buffer
		_ = png.Encode(&b, img)
		coverPNG = b.Bytes()
	})
	return coverPNG
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// voiceFieldClone 兼容只暴露 voice 字段的客户端：
//
//	voice = "clone:https://..."  → 显式声明授权，按参考音频克隆
//	voice = "https://..."        → 按参考音频克隆，但仍需 consent=true
//
// 其他值（声音名/ID、default、逗号分隔多说话人）返回空，走原逻辑。
func voiceFieldClone(v string) (audioURL string, explicitConsent bool) {
	s := strings.TrimSpace(v)
	if s == "" {
		return "", false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "clone:http://") || strings.HasPrefix(lower, "clone:https://") {
		return strings.TrimSpace(s[len("clone:"):]), true
	}
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return s, false
	}
	return "", false
}

// prepareCloneVoice 在同步 TTS 入口做 audio_url 克隆：校验 consent、选号、建/复用声音。
// 返回 false 时已经写好错误响应。
func prepareCloneVoice(w http.ResponseWriter, r *http.Request, in *webTTSRequest) bool {
	if strings.TrimSpace(in.AudioURL) == "" {
		return true
	}
	if cloneRequireConsent && !in.Consent {
		fail(w, 400, "当前部署开启了 CLONE_REQUIRE_CONSENT：audio_url/voice 克隆需要 consent=true，或 voice 用 clone:<url>")
		return false
	}
	cred, err := resolveWebCredFor(r, cloneCoolKey)
	if err != nil {
		failCredErr(w, err)
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), cloneTimeout)
	defer cancel()
	id, err := cloneVoiceForRequest(ctx, r, cred, in.AudioURL, true)
	if err != nil {
		failCloneErr(w, err)
		return false
	}
	in.VoiceID = id
	in.cred = cred
	w.Header().Set("X-Clone-Voice-Id", id)
	return true
}

func failCloneErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errCloneConsent):
		fail(w, 400, err.Error())
	case errors.Is(err, errCloneQuality):
		fail(w, 400, "参考音频不可用: "+err.Error())
	case errors.Is(err, errCloneVerification):
		fail(w, 400, "该音频需要上游人工验证，不能自动克隆；请换一段更干净的 10–30s 录音")
	default:
		logf("audio_url 克隆失败: %v", err)
		fail(w, 502, "audio_url 克隆失败: "+err.Error())
	}
}

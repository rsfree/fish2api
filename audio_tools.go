package main

// 网页工具扩展:语音转文字 / 音轨拆分 / 变声器 / 音效 / 音乐生成 / Voice Design。
//
// 2026-12-15 全部对着真实上游实测过(见 README 的「其他网页工具」):
//   - STT           POST /task type=stt,              扣套餐 credits(实测 218/min,最低 1 分钟)
//   - 音轨拆分       POST /task type=audio-separation, 扣套餐 credits(218/min)
//   - 变声器         POST /task type=voice-changer,    扣套餐 credits(218/min)
//   - 音效           POST /task type=sound-effect-generation, 5000 credits/次(固定)
//   - 音乐生成       POST /tools/music-generation/generate(参数走 query), 5000 credits/次(30s)
//   - Voice Design  POST /voice-design/batches,         当前 free_promo 免费(0 credits,给 2 个样本)
//
// 接口约定:
//   - 音频输入用 JSON 字段 audio:http(s) URL / data URI / 裸 base64(与 /api/web/media 的 image 同一套载体)
//   - POST 创建任务:wait=0(默认)立即回 {task_id,status,poll};wait=N 同步等到终态回 {task_id,status,task}
//   - GET  查询任务:自动问回下单账号(任务归属表,与生图共用 data/media_tasks.json);
//     工具类结果会多挂一个字段:stt_result / audio_separation_result / voice_changer_result
//   - 选号按工具维度冷却:stt / separation / voice-changer / sound-effects / music / voice-design

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	coolSTT   = "stt"
	coolSep   = "separation"
	coolVC    = "voice-changer"
	coolSFX   = "sound-effects"
	coolMusic = "music"
	coolVD    = "voice-design"
)

// toolPollInterval 工具任务轮询间隔;测试里调小。
var toolPollInterval = time.Second

// musicDiscoverInterval 音乐生成后去历史里找新任务号的间隔;测试里调小。
var musicDiscoverInterval = 500 * time.Millisecond

const audioMaxBytes = 100 << 20 // 单段音频上限(变声器 100MB;STT 上游 1GB 但受请求体上限约束)

type audioBlob struct {
	Name string
	Type string
	Data []byte
}

var audioExtByType = map[string]string{
	"audio/mpeg": ".mp3", "audio/mp3": ".mp3", "audio/wav": ".wav", "audio/wave": ".wav",
	"audio/x-wav": ".wav", "audio/mp4": ".m4a", "audio/x-m4a": ".m4a", "audio/m4a": ".m4a",
	"audio/flac": ".flac", "audio/x-flac": ".flac", "audio/ogg": ".ogg", "audio/opus": ".opus",
	"audio/webm": ".webm", "audio/aac": ".aac", "video/mp4": ".mp4", "video/quicktime": ".mov",
	"video/webm": ".webm", "video/x-matroska": ".mkv",
}

var audioTypeByExt = map[string]string{
	".mp3": "audio/mpeg", ".wav": "audio/wav", ".m4a": "audio/mp4", ".flac": "audio/flac",
	".ogg": "audio/ogg", ".opus": "audio/opus", ".webm": "audio/webm", ".aac": "audio/aac",
	".mp4": "video/mp4", ".mov": "video/quicktime", ".mkv": "video/x-matroska",
}

// decodeAudioCarrier 把 audio 的三种载体解成字节 + 类型 + 文件名(语义同 media 的 image 载体)。
func decodeAudioCarrier(ctx context.Context, carrier string) (audioBlob, error) {
	s := strings.TrimSpace(carrier)
	if s == "" {
		return audioBlob{}, errors.New("audio 不能为空")
	}
	lower := strings.ToLower(s)
	var (
		data []byte
		typ  string
		name string
	)
	switch {
	case strings.HasPrefix(lower, "data:"):
		comma := strings.IndexByte(s, ',')
		if comma < 0 {
			return audioBlob{}, errors.New("data URI 缺少逗号")
		}
		meta := s[len("data:"):comma]
		if !strings.Contains(strings.ToLower(meta), "base64") {
			return audioBlob{}, errors.New("data URI 只支持 base64 编码")
		}
		typ = strings.TrimSpace(strings.Split(meta, ";")[0])
		raw := strings.Map(func(r rune) rune {
			if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, s[comma+1:])
		var err error
		data, err = decodeBase64Loose(raw)
		if err != nil {
			return audioBlob{}, fmt.Errorf("data URI base64 解码失败: %w", err)
		}
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		u, err := url.Parse(s)
		if err != nil {
			return audioBlob{}, fmt.Errorf("URL 不合法: %w", err)
		}
		if err := checkCloneURL(u); err != nil { // 与克隆同一条 SSRF 防线
			return audioBlob{}, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return audioBlob{}, err
		}
		req.Header.Set("User-Agent", browserUA)
		resp, err := cloneHTTPClient.Do(req)
		if err != nil {
			return audioBlob{}, fmt.Errorf("下载音频失败: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return audioBlob{}, fmt.Errorf("下载音频返回 %d", resp.StatusCode)
		}
		data, err = io.ReadAll(io.LimitReader(resp.Body, audioMaxBytes+1))
		if err != nil {
			return audioBlob{}, fmt.Errorf("读取音频失败: %w", err)
		}
		name = path.Base(u.Path)
		if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(strings.ToLower(ct), "audio/") || strings.HasPrefix(strings.ToLower(ct), "video/") {
			typ = strings.Split(ct, ";")[0]
		}
	default:
		raw := strings.Map(func(r rune) rune {
			if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, s)
		var err error
		data, err = decodeBase64Loose(raw)
		if err != nil {
			return audioBlob{}, fmt.Errorf("既不是 URL/data URI,也不是合法 base64: %w", err)
		}
	}
	if len(data) == 0 {
		return audioBlob{}, errors.New("解码后是空内容")
	}
	if len(data) > audioMaxBytes {
		return audioBlob{}, fmt.Errorf("音频超过 %d MiB", audioMaxBytes>>20)
	}
	sniff := http.DetectContentType(data)
	if typ == "" {
		if strings.HasPrefix(sniff, "audio/") || strings.HasPrefix(sniff, "video/") {
			typ = sniff
		} else if t, ok := audioTypeByExt[strings.ToLower(path.Ext(name))]; ok {
			typ = t
		} else {
			typ = "application/octet-stream"
		}
	}
	if name == "" || name == "." || name == "/" {
		ext := audioExtByType[strings.ToLower(strings.Split(typ, ";")[0])]
		if ext == "" {
			ext = ".bin"
		}
		name = "audio" + ext
	}
	return audioBlob{Name: name, Type: typ, Data: data}, nil
}

// toolCall 发一次工具类上游 JSON 请求。note=true 时按状态更新账号冷却/失效(写操作);
// 读操作(poll / price / config / 历史)传 false,不因读请求改账号状态。
func toolCall(ctx context.Context, cred *WebCred, coolKey string, note bool, method, p string, body any) (int, []byte, error) {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
	}
	resp, err := upRequest(ctx, cred, method, p, webHeaders(cred), payload)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if note && cred != nil && cred.Account != nil {
		name := cred.Account.Name
		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			store.SuccessFor(name, coolKey)
		case resp.StatusCode == http.StatusUnauthorized:
			store.Invalidate(name, "上游 401:token 已失效,已转后台重登")
			store.Save()
			logf("账号 %s 的 token 已失效(工具 %s 回 401),已转后台重登", name, coolLabel(coolKey))
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			d := store.PenalizeFor(name, coolKey, retryAfter(resp), resp.StatusCode == http.StatusTooManyRequests, fmt.Sprintf("HTTP %d", resp.StatusCode))
			logf("账号 %s 在「%s」上被上游 %d 限流,冷却 %s 后再轮到它", name, coolLabel(coolKey), resp.StatusCode, d)
		}
	}
	return resp.StatusCode, b, nil
}

// uploadAudioObject 走 /task/upload-url 申请预签名地址并 PUT 音频(音轨拆分 / 变声器用)。
func uploadAudioObject(ctx context.Context, cred *WebCred, coolKey, purpose string, blob audioBlob) (string, error) {
	status, b, err := toolCall(ctx, cred, coolKey, true, http.MethodPost, "/task/upload-url", map[string]any{
		"purpose": purpose, "file_name": blob.Name, "file_size": len(blob.Data), "content_type": blob.Type,
	})
	if err != nil {
		return "", fmt.Errorf("申请上传地址失败: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("申请上传地址返回 %d: %s", status, cut(string(b), 200))
	}
	var up refUpload
	if err := json.Unmarshal(b, &up); err != nil {
		return "", fmt.Errorf("上传地址响应不合法: %w", err)
	}
	if up.ObjectKey == "" || up.UploadURL == "" {
		return "", errors.New("上传地址响应缺 object_key/upload_url")
	}
	method := strings.ToUpper(cmpOr(up.Method, http.MethodPut))
	req, err := http.NewRequestWithContext(ctx, method, up.UploadURL, bytes.NewReader(blob.Data))
	if err != nil {
		return "", fmt.Errorf("构造上传请求失败: %w", err)
	}
	for k, v := range up.Headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", blob.Type)
	}
	ur, err := cloneHTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("上传音频失败: %w", err)
	}
	defer ur.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(ur.Body, 1<<20))
	if ur.StatusCode >= 300 {
		return "", fmt.Errorf("上传音频返回 HTTP %d", ur.StatusCode)
	}
	return up.ObjectKey, nil
}

type sttMultipartUpload struct {
	ObjectKey string `json:"object_key"`
	UploadID  string `json:"upload_id"`
	PartSize  int64  `json:"part_size"`
	Parts     []struct {
		PartNumber int    `json:"part_number"`
		PartSize   int64  `json:"part_size"`
		UploadURL  string `json:"upload_url"`
	} `json:"parts"`
}

// uploadAudioSTT 走 multipart-upload 分片上传(STT 页面用的就是这条链路,最大 1GB)。
func uploadAudioSTT(ctx context.Context, cred *WebCred, coolKey string, blob audioBlob) (string, error) {
	status, b, err := toolCall(ctx, cred, coolKey, true, http.MethodPost, "/task/multipart-upload", map[string]any{
		"purpose": "stt_input", "file_name": blob.Name, "file_size": len(blob.Data), "content_type": blob.Type,
	})
	if err != nil {
		return "", fmt.Errorf("申请 STT 上传失败: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("申请 STT 上传返回 %d: %s", status, cut(string(b), 200))
	}
	var up sttMultipartUpload
	if err := json.Unmarshal(b, &up); err != nil || up.ObjectKey == "" || len(up.Parts) == 0 {
		return "", fmt.Errorf("STT 上传响应不合法: %s", cut(string(b), 200))
	}
	for _, p := range up.Parts {
		psize := p.PartSize
		if psize <= 0 {
			psize = up.PartSize
		}
		if psize <= 0 {
			psize = int64(len(blob.Data))
		}
		start := int64(p.PartNumber-1) * psize
		if start >= int64(len(blob.Data)) {
			break
		}
		end := min(start+psize, int64(len(blob.Data)))
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, p.UploadURL, bytes.NewReader(blob.Data[start:end]))
		if err != nil {
			return "", fmt.Errorf("构造分片上传失败: %w", err)
		}
		ur, err := cloneHTTPClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("上传分片 %d 失败: %w", p.PartNumber, err)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(ur.Body, 1<<20))
		ur.Body.Close()
		if ur.StatusCode >= 300 {
			return "", fmt.Errorf("上传分片 %d 返回 HTTP %d", p.PartNumber, ur.StatusCode)
		}
	}
	status, b, err = toolCall(ctx, cred, coolKey, true, http.MethodPost, "/task/multipart-upload/complete", map[string]any{
		"object_key": up.ObjectKey, "upload_id": up.UploadID,
	})
	if err != nil {
		return "", fmt.Errorf("完成 STT 上传失败: %w", err)
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("完成 STT 上传返回 %d: %s", status, cut(string(b), 200))
	}
	return up.ObjectKey, nil
}

type toolTask struct {
	ID    string
	State string
	Raw   map[string]any
	// Extra 是需要塞进异步响应的额外字段(credits_charged 等)
	Extra map[string]any
}

// submitToolTask 过账号闸门后 POST /task,解析任务号与状态。
func submitToolTask(ctx context.Context, cred *WebCred, coolKey string, body map[string]any) (*toolTask, int, []byte, error) {
	release, err := gates.forKey(gateKey(cred)).acquire(ctx)
	if err != nil {
		return nil, 0, nil, err
	}
	defer release()
	status, b, err := toolCall(ctx, cred, coolKey, true, http.MethodPost, "/task", body)
	if err != nil {
		return nil, 0, nil, err
	}
	if status != http.StatusOK {
		return nil, status, b, nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, status, b, fmt.Errorf("任务响应不是合法 JSON: %w", err)
	}
	t := &toolTask{Raw: m}
	t.ID, _ = m["_id"].(string)
	if t.ID == "" {
		t.ID, _ = m["id"].(string)
	}
	t.State, _ = m["state"].(string)
	if t.State == "" {
		t.State, _ = m["status"].(string)
	}
	if t.ID == "" {
		return nil, status, b, errors.New("任务响应缺任务 id")
	}
	if cred.Account != nil {
		setGroupOwner(t.ID, cred.Account.Name)
	}
	return t, status, b, nil
}

func toolTaskState(m map[string]any) string {
	if m == nil {
		return ""
	}
	if s, _ := m["state"].(string); s != "" {
		return s
	}
	s, _ := m["status"].(string)
	return s
}

func toolTaskTerminal(state string) bool {
	switch state {
	case "finished", "failed", "error", "canceled", "cancelled", "done":
		return true
	}
	return false
}

// pollToolTask 轮询 /task/{id} 到终态或超时;返回最后一次拿到的任务 JSON 与是否已终态。
func pollToolTask(ctx context.Context, cred *WebCred, coolKey, taskID string, maxWait time.Duration) (map[string]any, bool) {
	deadline := time.Now().Add(maxWait)
	var last map[string]any
	for {
		status, b, err := toolCall(ctx, cred, coolKey, false, http.MethodGet, "/task/"+url.PathEscape(taskID), nil)
		if err == nil && status == http.StatusOK {
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				last = m
				if toolTaskTerminal(toolTaskState(m)) {
					return m, true
				}
			}
		}
		if !time.Now().Before(deadline) {
			return last, false
		}
		select {
		case <-ctx.Done():
			return last, false
		case <-time.After(toolPollInterval):
		}
	}
}

// enrichToolTask 任务 finished 且没有 generate_error 时,再取工具专属结果挂到 resultKey 下。
func enrichToolTask(ctx context.Context, cred *WebCred, coolKey, resultPathFmt, resultKey string, task map[string]any) {
	if task == nil || toolTaskState(task) != "finished" {
		return
	}
	if ge, _ := task["generate_error"].(bool); ge {
		return
	}
	id, _ := task["_id"].(string)
	if id == "" {
		id, _ = task["task_id"].(string)
	}
	if id == "" {
		return
	}
	status, b, err := toolCall(ctx, cred, coolKey, false, http.MethodGet, fmt.Sprintf(resultPathFmt, url.PathEscape(id)), nil)
	if err != nil || status != http.StatusOK {
		return
	}
	var v any
	if json.Unmarshal(b, &v) == nil {
		task[resultKey] = v
	}
}

// respondToolCreated 创建成功后的统一回包:异步只回任务号+轮询地址,同步带最终任务(含结果)。
func respondToolCreated(w http.ResponseWriter, r *http.Request, ctx context.Context, cred *WebCred, coolKey, toolPath, resultPathFmt, resultKey string, inWait int, t *toolTask) {
	resp := map[string]any{"task_id": t.ID, "status": cmp.Or(t.State, "pending"), "poll": "/api/web/" + toolPath + "/" + t.ID}
	maps.Copy(resp, t.Extra)
	if inWait <= 0 {
		writeJSON(w, 200, resp)
		return
	}
	wait := clampWait(inWait)
	task, done := pollToolTask(ctx, cred, coolKey, t.ID, wait)
	if task == nil {
		task = t.Raw
	}
	if resultPathFmt != "" {
		enrichToolTask(ctx, cred, coolKey, resultPathFmt, resultKey, task)
	}
	state := toolTaskState(task)
	if state == "" {
		state = t.State
	}
	resp["status"] = cmp.Or(state, "pending")
	resp["task"] = task
	if !done {
		resp["timed_out"] = true
	}
	writeJSON(w, 200, resp)
}

func clampWait(sec int) time.Duration {
	if sec <= 0 {
		return 0
	}
	d := time.Duration(sec) * time.Second
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	return d
}

func waitParamSec(r *http.Request) time.Duration {
	sec, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	d := clampWait(sec)
	if d <= 0 {
		d = 5 * time.Second
	}
	return d
}

func ownerAccountRequest(r *http.Request, taskID string) *http.Request {
	if r.Header.Get("X-Account") == "" && r.URL.Query().Get("account") == "" {
		if owner := groupOwnerOf(taskID); owner != "" {
			r = r.Clone(r.Context())
			r.Header.Set("X-Account", owner)
		}
	}
	return r
}

// ---------------------------------------------------------------- 语音转文字 STT

type sttRequest struct {
	Audio                 string  `json:"audio"`
	FileName              string  `json:"file_name"`
	ContentType           string  `json:"content_type"`
	DurationSec           float64 `json:"duration_sec"`
	TagAudioEvents        bool    `json:"tag_audio_events"`
	NumSpeakers           *int    `json:"num_speakers"`
	EnableVoiceSeparation bool    `json:"enable_voice_separation"`
	Wait                  int     `json:"wait"`
}

func handleWebSTT(w http.ResponseWriter, r *http.Request) {
	var in sttRequest
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if strings.TrimSpace(in.Audio) == "" {
		fail(w, 400, "audio 必填:URL / data URI / base64")
		return
	}
	cred, err := resolveWebCredFor(r, coolSTT)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Second)
	defer cancel()
	blob, err := decodeAudioCarrier(ctx, in.Audio)
	if err != nil {
		fail(w, 400, "audio 解析失败: "+err.Error())
		return
	}
	if strings.TrimSpace(in.FileName) != "" {
		blob.Name = strings.TrimSpace(in.FileName)
	}
	if strings.TrimSpace(in.ContentType) != "" {
		blob.Type = strings.TrimSpace(in.ContentType)
	}
	obj, err := uploadAudioSTT(ctx, cred, coolSTT, blob)
	if err != nil {
		fail(w, 502, "上传音频失败: "+err.Error())
		return
	}
	body := map[string]any{
		"type": "stt", "uploaded_object_key": obj, "file_name": blob.Name,
		"file_size": len(blob.Data), "content_type": blob.Type,
		"tag_audio_events": in.TagAudioEvents, "num_speakers": in.NumSpeakers,
		"enable_voice_separation": in.EnableVoiceSeparation,
	}
	if in.DurationSec > 0 {
		body["duration_sec"] = in.DurationSec
	}
	t, status, b, err := submitToolTask(ctx, cred, coolSTT, body)
	if err != nil {
		failUpErr(w, err)
		return
	}
	if t == nil {
		mediaError(w, status, b)
		return
	}
	respondToolCreated(w, r, ctx, cred, coolSTT, "stt", "/task/%s/stt-result", "stt_result", in.Wait, t)
}

func handleWebSTTStatus(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("task_id")
	r = ownerAccountRequest(r, taskID)
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 320*time.Second)
	defer cancel()
	task, _ := pollToolTask(ctx, cred, coolSTT, taskID, waitParamSec(r))
	if task == nil {
		fail(w, 404, "查不到任务状态: "+taskID)
		return
	}
	enrichToolTask(ctx, cred, coolSTT, "/task/%s/stt-result", "stt_result", task)
	writeJSON(w, 200, task)
}

// ---------------------------------------------------------------- 音轨拆分

var separationTypes = []string{"Vocals", "Drums", "Bass", "Piano", "Guitar", "Wind", "Strings", "Percussion", "Keys", "SAM Audio"}

func canonicalSeparationType(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "Vocals", true
	}
	for _, t := range separationTypes {
		if strings.EqualFold(t, s) || strings.EqualFold(strings.ReplaceAll(t, " ", ""), s) {
			return t, true
		}
	}
	return "", false
}

type audioSeparationRequest struct {
	Audio          string `json:"audio"`
	FileName       string `json:"file_name"`
	ContentType    string `json:"content_type"`
	Type           string `json:"type"`
	SamAudioPrompt string `json:"sam_audio_prompt"`
	Wait           int    `json:"wait"`
}

func handleWebAudioSeparation(w http.ResponseWriter, r *http.Request) {
	var in audioSeparationRequest
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if strings.TrimSpace(in.Audio) == "" {
		fail(w, 400, "audio 必填:URL / data URI / base64")
		return
	}
	sepType, ok := canonicalSeparationType(in.Type)
	if !ok {
		fail(w, 400, "type 不支持: "+in.Type+"(可选:"+strings.Join(separationTypes, " / ")+")")
		return
	}
	cred, err := resolveWebCredFor(r, coolSep)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Second)
	defer cancel()
	blob, err := decodeAudioCarrier(ctx, in.Audio)
	if err != nil {
		fail(w, 400, "audio 解析失败: "+err.Error())
		return
	}
	if strings.TrimSpace(in.FileName) != "" {
		blob.Name = strings.TrimSpace(in.FileName)
	}
	if strings.TrimSpace(in.ContentType) != "" {
		blob.Type = strings.TrimSpace(in.ContentType)
	}
	obj, err := uploadAudioObject(ctx, cred, coolSep, "audio_separation_input", blob)
	if err != nil {
		fail(w, 502, "上传音频失败: "+err.Error())
		return
	}
	body := map[string]any{
		"type": "audio-separation", "uploaded_object_key": obj, "file_name": blob.Name,
		"file_size": len(blob.Data), "content_type": blob.Type, "audio_separation_type": sepType,
	}
	if strings.TrimSpace(in.SamAudioPrompt) != "" {
		body["sam_audio_prompt"] = strings.TrimSpace(in.SamAudioPrompt)
	}
	t, status, b, err := submitToolTask(ctx, cred, coolSep, body)
	if err != nil {
		failUpErr(w, err)
		return
	}
	if t == nil {
		mediaError(w, status, b)
		return
	}
	respondToolCreated(w, r, ctx, cred, coolSep, "audio-separation", "/task/%s/audio-separation-result", "audio_separation_result", in.Wait, t)
}

func handleWebAudioSeparationStatus(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("task_id")
	r = ownerAccountRequest(r, taskID)
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 320*time.Second)
	defer cancel()
	task, _ := pollToolTask(ctx, cred, coolSep, taskID, waitParamSec(r))
	if task == nil {
		fail(w, 404, "查不到任务状态: "+taskID)
		return
	}
	enrichToolTask(ctx, cred, coolSep, "/task/%s/audio-separation-result", "audio_separation_result", task)
	writeJSON(w, 200, task)
}

// ---------------------------------------------------------------- 变声器

type voiceChangerRequest struct {
	Audio       string   `json:"audio"`
	FileName    string   `json:"file_name"`
	ContentType string   `json:"content_type"`
	VoiceID     string   `json:"voice_id"`    // ref_model_id(公开声音 ID)
	RefAudio    string   `json:"ref_audio"`   // 参考音频载体;与 voice_id 至少给一个
	NoiseScale  *float64 `json:"noise_scale"` // 0..1,默认 0.5
	Wait        int      `json:"wait"`
}

func handleWebVoiceChanger(w http.ResponseWriter, r *http.Request) {
	var in voiceChangerRequest
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if strings.TrimSpace(in.Audio) == "" {
		fail(w, 400, "audio 必填:URL / data URI / base64")
		return
	}
	voiceID := strings.TrimSpace(in.VoiceID)
	refAudio := strings.TrimSpace(in.RefAudio)
	if voiceID == "" && refAudio == "" {
		fail(w, 400, "voice_id(参考音色 ID)与 ref_audio(参考音频)至少给一个")
		return
	}
	noise := 0.5
	if in.NoiseScale != nil {
		noise = *in.NoiseScale
		if noise < 0 || noise > 1 {
			fail(w, 400, "noise_scale 需在 0..1 之间")
			return
		}
	}
	cred, err := resolveWebCredFor(r, coolVC)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Second)
	defer cancel()
	blob, err := decodeAudioCarrier(ctx, in.Audio)
	if err != nil {
		fail(w, 400, "audio 解析失败: "+err.Error())
		return
	}
	if strings.TrimSpace(in.FileName) != "" {
		blob.Name = strings.TrimSpace(in.FileName)
	}
	if strings.TrimSpace(in.ContentType) != "" {
		blob.Type = strings.TrimSpace(in.ContentType)
	}
	obj, err := uploadAudioObject(ctx, cred, coolVC, "voice_changer_input", blob)
	if err != nil {
		fail(w, 502, "上传音频失败: "+err.Error())
		return
	}
	body := map[string]any{
		"type": "voice-changer", "uploaded_object_key": obj, "file_name": blob.Name,
		"file_size": len(blob.Data), "content_type": blob.Type, "noise_scale": noise,
	}
	if voiceID != "" {
		body["ref_model_id"] = voiceID
	}
	if refAudio != "" {
		refBlob, err := decodeAudioCarrier(ctx, refAudio)
		if err != nil {
			fail(w, 400, "ref_audio 解析失败: "+err.Error())
			return
		}
		refKey, err := uploadAudioObject(ctx, cred, coolVC, "voice_changer_ref", refBlob)
		if err != nil {
			fail(w, 502, "上传参考音频失败: "+err.Error())
			return
		}
		body["ref_uploaded_object_key"] = refKey
	}
	t, status, b, err := submitToolTask(ctx, cred, coolVC, body)
	if err != nil {
		failUpErr(w, err)
		return
	}
	if t == nil {
		mediaError(w, status, b)
		return
	}
	respondToolCreated(w, r, ctx, cred, coolVC, "voice-changer", "/task/%s/voice-changer-result", "voice_changer_result", in.Wait, t)
}

func handleWebVoiceChangerStatus(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("task_id")
	r = ownerAccountRequest(r, taskID)
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 320*time.Second)
	defer cancel()
	task, _ := pollToolTask(ctx, cred, coolVC, taskID, waitParamSec(r))
	if task == nil {
		fail(w, 404, "查不到任务状态: "+taskID)
		return
	}
	enrichToolTask(ctx, cred, coolVC, "/task/%s/voice-changer-result", "voice_changer_result", task)
	writeJSON(w, 200, task)
}

// ---------------------------------------------------------------- 音效

type soundEffectsRequest struct {
	Prompt   string  `json:"prompt"`
	Duration float64 `json:"duration"`
	Steps    int     `json:"steps"`
	Guidance float64 `json:"guidance"`
	Wait     int     `json:"wait"`
}

func (in *soundEffectsRequest) applyDefaultsAndValidate() error {
	if strings.TrimSpace(in.Prompt) == "" {
		return errors.New("prompt 不能为空")
	}
	if in.Duration == 0 {
		in.Duration = 10 // 网页默认:10 秒
	}
	if in.Steps == 0 {
		in.Steps = 25
	}
	if in.Guidance == 0 {
		in.Guidance = 5
	}
	if in.Duration < 1 || in.Duration > 60 {
		return errors.New("duration 需在 1..60 秒之间")
	}
	if in.Steps < 25 || in.Steps > 50 {
		return errors.New("steps 需在 25..50 之间")
	}
	if in.Guidance < 1 || in.Guidance > 20 {
		return errors.New("guidance 需在 1..20 之间")
	}
	return nil
}

type soundEffectPrice struct {
	Method       string `json:"method"`
	Credits      int    `json:"credits"`
	USD          any    `json:"usd"`
	Confirmation any    `json:"confirmation"`
}

func fetchSoundEffectPrice(ctx context.Context, cred *WebCred, in *soundEffectsRequest) (soundEffectPrice, int, []byte, error) {
	status, b, err := toolCall(ctx, cred, coolSFX, false, http.MethodPost, "/tools/sound-effects/price", map[string]any{
		"type": "sound-effect-generation", "prompt": in.Prompt, "duration": in.Duration, "steps": in.Steps, "guidance": in.Guidance,
	})
	if err != nil {
		return soundEffectPrice{}, 0, nil, err
	}
	if status != http.StatusOK {
		return soundEffectPrice{}, status, b, nil
	}
	var p soundEffectPrice
	if err := json.Unmarshal(b, &p); err != nil {
		return soundEffectPrice{}, status, b, fmt.Errorf("计价响应解析失败: %w", err)
	}
	return p, status, b, nil
}

func handleWebSoundEffectsPrice(w http.ResponseWriter, r *http.Request) {
	var in soundEffectsRequest
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if err := in.applyDefaultsAndValidate(); err != nil {
		fail(w, 400, err.Error())
		return
	}
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	_, status, b, err := fetchSoundEffectPrice(ctx, cred, &in)
	if err != nil {
		fail(w, 502, "音效计价失败: "+err.Error())
		return
	}
	if status != http.StatusOK {
		mediaError(w, status, b)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(b)
}

func handleWebSoundEffects(w http.ResponseWriter, r *http.Request) {
	var in soundEffectsRequest
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if err := in.applyDefaultsAndValidate(); err != nil {
		fail(w, 400, err.Error())
		return
	}
	cred, err := resolveWebCredFor(r, coolSFX)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Second)
	defer cancel()
	price, status, b, err := fetchSoundEffectPrice(ctx, cred, &in)
	if err != nil {
		fail(w, 502, "音效计价失败: "+err.Error())
		return
	}
	if status != http.StatusOK {
		mediaError(w, status, b)
		return
	}
	body := map[string]any{
		"type": "sound-effect-generation", "prompt": in.Prompt, "duration": in.Duration,
		"steps": in.Steps, "guidance": in.Guidance, "sound_effect_request_id": uuid.NewString(),
		"sound_effect_confirmation": price.Confirmation,
	}
	t, status, b, err := submitToolTask(ctx, cred, coolSFX, body)
	if err != nil {
		failUpErr(w, err)
		return
	}
	if t == nil {
		mediaError(w, status, b)
		return
	}
	t.Extra = map[string]any{"credits_estimated": price.Credits, "billing_method": price.Method}
	respondToolCreated(w, r, ctx, cred, coolSFX, "sound-effects", "", "", in.Wait, t)
}

func handleWebSoundEffectsStatus(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("task_id")
	r = ownerAccountRequest(r, taskID)
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 320*time.Second)
	defer cancel()
	task, _ := pollToolTask(ctx, cred, coolSFX, taskID, waitParamSec(r))
	if task == nil {
		fail(w, 404, "查不到任务状态: "+taskID)
		return
	}
	writeJSON(w, 200, task)
}

// ---------------------------------------------------------------- 音乐生成

type musicRequest struct {
	Prompt         string  `json:"prompt"`
	Lyrics         string  `json:"lyrics"`
	Duration       float64 `json:"duration"`
	BPM            float64 `json:"bpm"`
	KeyScale       string  `json:"key_scale"`
	TimeSignature  string  `json:"time_signature"`
	InferenceSteps int     `json:"inference_steps"`
	GuidanceScale  float64 `json:"guidance_scale"`
	AddToBank      bool    `json:"add_to_bank"`
	Wait           int     `json:"wait"`
}

// musicQuery 拼上游 query 参数(实测这个接口只认 query,body 传 JSON 会报 prompt in=query required)。
func (in *musicRequest) query() (string, error) {
	if strings.TrimSpace(in.Prompt) == "" {
		return "", errors.New("prompt 不能为空")
	}
	d := in.Duration
	if d == 0 {
		d = 30
	}
	if d < 30 || d > 600 {
		return "", errors.New("duration 需在 30..600 秒之间")
	}
	if in.BPM < 0 || in.BPM > 300 {
		return "", errors.New("bpm 需在 0..300 之间")
	}
	if in.InferenceSteps < 0 || in.InferenceSteps > 200 {
		return "", errors.New("inference_steps 需在 1..200 之间")
	}
	if in.GuidanceScale < 0 || in.GuidanceScale > 15 {
		return "", errors.New("guidance_scale 需在 0..15 之间")
	}
	q := url.Values{}
	q.Set("prompt", in.Prompt)
	q.Set("duration", strconv.FormatFloat(d, 'f', -1, 64))
	if strings.TrimSpace(in.Lyrics) != "" {
		q.Set("lyrics", in.Lyrics)
	}
	if in.BPM > 0 {
		q.Set("bpm", strconv.FormatFloat(in.BPM, 'f', -1, 64))
	}
	if in.KeyScale != "" {
		q.Set("key_scale", in.KeyScale)
	}
	if in.TimeSignature != "" {
		q.Set("time_signature", in.TimeSignature)
	}
	if in.InferenceSteps > 0 {
		q.Set("inference_steps", strconv.Itoa(in.InferenceSteps))
	}
	if in.GuidanceScale > 0 {
		q.Set("guidance_scale", strconv.FormatFloat(in.GuidanceScale, 'f', -1, 64))
	}
	if in.AddToBank {
		q.Set("add_to_bank", "true")
	}
	return q.Encode(), nil
}

func musicHistory(ctx context.Context, cred *WebCred, pageSize int) ([]map[string]any, error) {
	status, b, err := toolCall(ctx, cred, coolMusic, false, http.MethodGet, fmt.Sprintf("/tools/music-generation/generate/history/v2?page_size=%d", pageSize), nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("音乐历史返回 %d: %s", status, cut(string(b), 200))
	}
	var res struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(b, &res); err != nil {
		return nil, err
	}
	return res.Items, nil
}

func musicItemByID(ctx context.Context, cred *WebCred, musicID string) (map[string]any, error) {
	items, err := musicHistory(ctx, cred, 100)
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		if id, _ := it["_id"].(string); id == musicID {
			return it, nil
		}
	}
	return nil, nil
}

func pollMusicItem(ctx context.Context, cred *WebCred, musicID string, maxWait time.Duration) (map[string]any, bool) {
	deadline := time.Now().Add(maxWait)
	var last map[string]any
	for {
		it, err := musicItemByID(ctx, cred, musicID)
		if err == nil && it != nil {
			last = it
			if toolTaskTerminal(toolTaskState(it)) {
				return it, true
			}
		}
		if !time.Now().Before(deadline) {
			return last, false
		}
		select {
		case <-ctx.Done():
			return last, false
		case <-time.After(toolPollInterval):
		}
	}
}

func handleWebMusic(w http.ResponseWriter, r *http.Request) {
	var in musicRequest
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	q, err := in.query()
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	cred, err := resolveWebCredFor(r, coolMusic)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Second)
	defer cancel()
	release, gerr := gates.forKey(gateKey(cred)).acquire(ctx)
	if gerr != nil {
		failCredErr(w, gerr)
		return
	}
	// 快照放在闸门里:同一账号的音乐生成被串行化,快照与提交之间不会被本服务另一次生成插队。
	before := map[string]bool{}
	items, herr := musicHistory(ctx, cred, 30)
	if herr != nil {
		release()
		fail(w, 502, "查询音乐生成历史失败: "+herr.Error())
		return
	}
	for _, it := range items {
		if id, _ := it["_id"].(string); id != "" {
			before[id] = true
		}
	}
	status, b, err := toolCall(ctx, cred, coolMusic, true, http.MethodPost, "/tools/music-generation/generate?"+q, nil)
	release()
	if err != nil {
		failUpErr(w, err)
		return
	}
	if status < 200 || status >= 300 {
		mediaError(w, status, b)
		return
	}
	// 上游只回 200、不给任务号:轮询历史列表找出创建前不存在的那一条。
	var found map[string]any
	for attempt := 0; attempt < 10; attempt++ {
		items, err := musicHistory(ctx, cred, 20)
		if err == nil {
			for _, it := range items {
				if id, _ := it["_id"].(string); id != "" && !before[id] {
					found = it
					break
				}
			}
		}
		if found != nil {
			break
		}
		select {
		case <-ctx.Done():
			fail(w, 499, "调用方已断开")
			return
		case <-time.After(musicDiscoverInterval):
		}
	}
	if found == nil {
		fail(w, 502, "音乐生成已提交但未在历史里找到新任务,请稍后查看 /tools/music-generation/generate/history/v2")
		return
	}
	id, _ := found["_id"].(string)
	if cred.Account != nil {
		setGroupOwner(id, cred.Account.Name)
	}
	resp := map[string]any{"task_id": id, "status": cmp.Or(toolTaskState(found), "pending"), "poll": "/api/web/music/" + id}
	if in.Wait <= 0 {
		writeJSON(w, 200, resp)
		return
	}
	item, done := pollMusicItem(ctx, cred, id, clampWait(in.Wait))
	if item == nil {
		item = found
	}
	state := toolTaskState(item)
	if state == "" {
		state = "pending"
	}
	resp["status"] = state
	resp["task"] = item
	if !done {
		resp["timed_out"] = true
	}
	writeJSON(w, 200, resp)
}

func handleWebMusicStatus(w http.ResponseWriter, r *http.Request) {
	musicID := r.PathValue("music_id")
	r = ownerAccountRequest(r, musicID)
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 320*time.Second)
	defer cancel()
	item, done := pollMusicItem(ctx, cred, musicID, waitParamSec(r))
	if item == nil {
		fail(w, 404, "找不到音乐任务: "+musicID)
		return
	}
	if !done {
		item = maps.Clone(item)
		if item == nil {
			item = map[string]any{}
		}
		item["timed_out"] = true
	}
	writeJSON(w, 200, item)
}

// ---------------------------------------------------------------- Voice Design

type voiceDesignRequest struct {
	Prompt      string `json:"prompt"`
	PreviewText string `json:"preview_text"`
	Language    string `json:"language"`
}

func handleWebVoiceDesignConfig(w http.ResponseWriter, r *http.Request) {
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	status, b, err := toolCall(ctx, cred, coolVD, false, http.MethodGet, "/voice-design/config", nil)
	if err != nil {
		fail(w, 502, "上游请求失败: "+err.Error())
		return
	}
	if status != http.StatusOK {
		mediaError(w, status, b)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(b)
}

func handleWebVoiceDesign(w http.ResponseWriter, r *http.Request) {
	var in voiceDesignRequest
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if strings.TrimSpace(in.Prompt) == "" {
		fail(w, 400, "prompt 不能为空(描述想要的声音)")
		return
	}
	if strings.TrimSpace(in.Language) == "" {
		in.Language = "en"
	}
	cred, err := resolveWebCredFor(r, coolVD)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 180*time.Second)
	defer cancel()
	release, gerr := gates.forKey(gateKey(cred)).acquire(ctx)
	if gerr != nil {
		failCredErr(w, gerr)
		return
	}
	status, b, err := toolCall(ctx, cred, coolVD, true, http.MethodPost, "/voice-design/batches", map[string]any{
		"prompt": in.Prompt, "preview_text": in.PreviewText, "language": in.Language,
	})
	release()
	if err != nil {
		failUpErr(w, err)
		return
	}
	if status != http.StatusOK {
		mediaError(w, status, b)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(b)
}

// handleWebVoiceDesignBatches GET /api/web/voice-design/batches:历史设计批次。
func handleWebVoiceDesignBatches(w http.ResponseWriter, r *http.Request) {
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	status, b, err := toolCall(ctx, cred, coolVD, false, http.MethodGet, "/voice-design/batches", nil)
	if err != nil {
		fail(w, 502, "上游请求失败: "+err.Error())
		return
	}
	if status != http.StatusOK {
		mediaError(w, status, b)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(b)
}

// handleWebVoiceDesignVoice POST /api/web/voice-design/voices:把设计样本保存成音色。
func handleWebVoiceDesignVoice(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if s, _ := in["sample_id"].(string); strings.TrimSpace(s) == "" {
		fail(w, 400, "sample_id 必填(来自 /api/web/voice-design 返回的 samples[].id)")
		return
	}
	if s, _ := in["name"].(string); strings.TrimSpace(s) == "" {
		fail(w, 400, "name 必填")
		return
	}
	cred, err := resolveWebCredFor(r, coolVD)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	status, b, err := toolCall(ctx, cred, coolVD, true, http.MethodPost, "/voice-design/voices", in)
	if err != nil {
		failUpErr(w, err)
		return
	}
	if status != http.StatusOK {
		mediaError(w, status, b)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(b)
}

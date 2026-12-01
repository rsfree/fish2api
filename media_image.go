package main

// image 字段的三种载体 → 上游 object_key。
//
// 契约（image-adapter §0.1 / §0.3 / §0.4）：
//   - image 是 string | string[]，null / [] 等于没给；
//   - 每项只能是 http(s) URL、data URI、裸 base64，永不接受文件/字节流；
//   - 多图保序，单元素数组不压平；
//   - 有图走 edit 变体，无图走 t2i。
//
// 上游（fish.audio /tools/image-video）的真实形状（2026-12-01 实测）：
//   POST /task/upload-url {purpose:"media_ref_image",file_name,file_size,content_type}
//        → {object_key, upload_url, method, headers, expires_at}
//   PUT  upload_url（带返回的 headers）
//   下单/计价体里带 refImages:[{id:<客户端 uuid>,role:"ref",objectKey:<key>}]
//   服务端会把 id 换成自己的 id，并在任务详情里回 refImages[].url。
//   seedream-5-0 edit 实测 200/done（600 credits）；nano-banana-2-1 的 edit
//   上游 enqueue_failed，属于上游能力问题，网关原样上报不吞。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	refImageMaxBytes = 20 << 20 // 单张参考图（解码后）
	refImageMaxTotal = 64 << 20 // 一次请求的全部参考图
	refImageMaxCount = 8        // 与 maxCount 上限一致
)

// imageRefs 让 image 同时接受 string 与 string[]；null / 缺失都是 nil。
type imageRefs []string

func (r *imageRefs) UnmarshalJSON(b []byte) error {
	t := bytes.TrimSpace(b)
	if len(t) == 0 || string(t) == "null" {
		*r = nil
		return nil
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err != nil {
			return err
		}
		*r = imageRefs{s}
		return nil
	}
	var arr []string
	if err := json.Unmarshal(t, &arr); err != nil {
		return fmt.Errorf("image 必须是字符串或字符串数组")
	}
	*r = arr
	return nil
}

// refImage 是上游 refImages 里的一项。id 只是客户端标识，服务端会覆盖。
type refImage struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	ObjectKey string `json:"objectKey"`
}

// refBlob 是解码后的参考图字节，同一请求内只解一次，换号时只重传。
type refBlob struct {
	Name    string
	Type    string
	Data    []byte
	Carrier string // 原始载体，仅用于报错定位
}

// decodeRefImages 把 image 数组解成字节。任一为空串/非法载体都整体失败（不静默跳过）。
func decodeRefImages(ctx context.Context, refs []string) ([]refBlob, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if len(refs) > refImageMaxCount {
		return nil, fmt.Errorf("image 最多 %d 张，收到 %d 张", refImageMaxCount, len(refs))
	}
	var (
		out   []refBlob
		total int
	)
	for i, c := range refs {
		data, typ, err := decodeRefCarrier(ctx, c)
		if err != nil {
			return nil, fmt.Errorf("image[%d]: %w", i, err)
		}
		total += len(data)
		if total > refImageMaxTotal {
			return nil, fmt.Errorf("参考图总大小超过 %d MiB", refImageMaxTotal>>20)
		}
		out = append(out, refBlob{Name: refName(data, typ), Type: typ, Data: data, Carrier: cut(c, 40)})
	}
	return out, nil
}

// decodeRefCarrier 把单个载体解成字节 + mime。只认三种形态。
func decodeRefCarrier(ctx context.Context, carrier string) ([]byte, string, error) {
	s := strings.TrimSpace(carrier)
	if s == "" {
		return nil, "", errors.New("空字符串")
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "data:"):
		comma := strings.IndexByte(s, ',')
		if comma < 0 {
			return nil, "", errors.New("data URI 缺少逗号")
		}
		meta := s[len("data:"):comma]
		if !strings.Contains(strings.ToLower(meta), "base64") {
			return nil, "", errors.New("data URI 只支持 base64 编码")
		}
		raw := strings.Map(func(r rune) rune {
			if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, s[comma+1:])
		data, err := decodeBase64Loose(raw)
		if err != nil {
			return nil, "", fmt.Errorf("data URI base64 解码失败: %w", err)
		}
		return checkRefImage(data)
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		data, err := fetchRefImageURL(ctx, s)
		if err != nil {
			return nil, "", err
		}
		return checkRefImage(data)
	default:
		raw := strings.Map(func(r rune) rune {
			if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, s)
		data, err := decodeBase64Loose(raw)
		if err != nil {
			return nil, "", fmt.Errorf("既不是 URL/data URI，也不是合法 base64: %w", err)
		}
		return checkRefImage(data)
	}
}

func decodeBase64Loose(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "=")); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

// checkRefImage 按字节嗅探 mime，拒收非图片；不信 Content-Type（§2.2）。
func checkRefImage(data []byte) ([]byte, string, error) {
	if len(data) == 0 {
		return nil, "", errors.New("解码后是空内容")
	}
	if len(data) > refImageMaxBytes {
		return nil, "", fmt.Errorf("单张超过 %d MiB", refImageMaxBytes>>20)
	}
	typ := http.DetectContentType(data)
	if !strings.HasPrefix(typ, "image/") {
		return nil, "", fmt.Errorf("不是图片（嗅探到 %s）", typ)
	}
	return data, typ, nil
}

func fetchRefImageURL(ctx context.Context, raw string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("URL 不合法: %w", err)
	}
	if err := checkCloneURL(u); err != nil { // 与克隆同一条 SSRF 防线
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "image/*")
	resp, err := cloneHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载参考图失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载参考图返回 %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, refImageMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取参考图失败: %w", err)
	}
	if len(data) > refImageMaxBytes {
		return nil, fmt.Errorf("参考图超过 %d MiB", refImageMaxBytes>>20)
	}
	return data, nil
}

func refName(data []byte, typ string) string {
	sum := sha256.Sum256(data)
	ext := ".bin"
	switch typ {
	case "image/png":
		ext = ".png"
	case "image/jpeg":
		ext = ".jpg"
	case "image/webp":
		ext = ".webp"
	case "image/gif":
		ext = ".gif"
	}
	return "ref-" + hex.EncodeToString(sum[:6]) + ext
}

// refUpload 是 /task/upload-url 的响应。
type refUpload struct {
	ObjectKey string            `json:"object_key"`
	UploadURL string            `json:"upload_url"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers"`
}

// uploadRefImage 把一张图传到上游，返回 object_key（幂等于同一账号）。
//
// 两步都可能撞上临时故障（线上实测:出口 shim 回 503 "Service Unavailable" 让整单 502）:
// 申请 upload-url 与 PUT 都是幂等的重发动作,所以对网络错误/5xx 做一次短退避重试;
// 4xx(参数不合法、对象不存在)是确定性拒绝,立即返回,不浪费一次往返。
func uploadRefImage(ctx context.Context, cred *WebCred, blob refBlob) (string, error) {
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		key, err := uploadRefImageOnce(ctx, cred, blob)
		if err == nil {
			return key, nil
		}
		lastErr = err
		if !retriableUploadErr(err) || attempt == 2 {
			break
		}
		select { // 退避 300ms;调用方已取消就别等
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return "", lastErr
}

// retriableUploadErr 只有网络层错误与 5xx 值得重发;4xx 是确定性拒绝。
func retriableUploadErr(err error) bool {
	var se *errUploadStatus
	if errors.As(err, &se) {
		return se.code >= 500
	}
	return true // 纯网络错误
}

// errUploadStatus 带状态码的上传失败(申请 upload-url 或 PUT 阶段)。
// 刻意不实现 Unwrap:重试判定只看状态码,别让它被 errors.Is 折叠成别的含义。
type errUploadStatus struct {
	code int
	msg  string
}

func (e *errUploadStatus) Error() string { return e.msg }

func uploadRefImageOnce(ctx context.Context, cred *WebCred, blob refBlob) (string, error) {
	payload, _ := json.Marshal(map[string]any{
		"purpose": "media_ref_image", "file_name": blob.Name,
		"file_size": len(blob.Data), "content_type": blob.Type,
	})
	resp, err := upRequest(ctx, cred, http.MethodPost, "/task/upload-url", webHeaders(cred), payload)
	if err != nil {
		return "", fmt.Errorf("获取参考图上传地址失败: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", &errUploadStatus{code: resp.StatusCode,
			msg: fmt.Sprintf("获取参考图上传地址返回 %d: %s", resp.StatusCode, cut(string(b), 200))}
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
		return "", fmt.Errorf("上传参考图失败: %w", err)
	}
	defer ur.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(ur.Body, 1<<20))
	if ur.StatusCode >= 300 {
		return "", &errUploadStatus{code: ur.StatusCode, msg: fmt.Sprintf("上传参考图返回 %d", ur.StatusCode)}
	}
	return up.ObjectKey, nil
}

// refAssets 把 refImages 折成上游 params.reference_assets 的形状。
// 2026-12-01 抓包确认：网页端生成图生图时，Gemini 系（nano-banana /
// gemini-3-pro-image）的 params 里必须带 `reference_assets:[{objectKey,type:"image"}]`，
// 只给顶层 refImages 会 enqueue_failed `Invalid input.reference_assets: required.`。
// 其他族不注入 —— 见 needsRefParams。
func refAssets(refs []refImage) []map[string]string {
	if len(refs) == 0 {
		return nil
	}
	out := make([]map[string]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, map[string]string{"objectKey": r.ObjectKey, "type": "image"})
	}
	return out
}

// needsRefParams 判断该模型图生图时，params 里是否要补 reference_assets（连同 prompt）。
//
// 2026-12-01 线上全模型矩阵实测（每个 available 的 image 模型各打一条 edit）：
//   - nano-banana 族（nano-banana / 2-lite / 2-1 / gemini-3-pro-image）：不带就
//     enqueue_failed `Invalid input.reference_assets: required.`，必须带；
//   - gpt-image 族（2 / 2.5 / 2.6）：0.0.15 带该字段时 200，0.0.16 不带时 400
//     enqueue_failed —— 同样必须带；
//   - seedream 族（4-5 / 5-0）：唯一不能带的族，带上会被上游入队校验拒绝
//     （0.0.14 全局补齐导致线上图生图 0/9 成功），只认顶层 refImages；
//   - minimax 族：与 gpt-image 一样按「带」处理（0.0.15 的行为基线）。
//
// 所以判据是「除 seedream 外一律补」：唯一被实测证明会因此失败的族才排除，
// 其余保持 0.0.15 已验证的行为。表里没有的模型返回 false —— 没有档位表的模型
// 本来就会在参数折算阶段被拒，走不到这里。
func needsRefParams(model string) bool {
	def, ok := mediaSchema[strings.TrimPrefix(model, "fish-")]
	if !ok {
		return false
	}
	return !strings.HasPrefix(def.Family, "seedream-")
}

// uploadRefBlobs 把解码后的图逐张传上去，返回 refImages；顺序与输入一致。
func uploadRefBlobs(ctx context.Context, cred *WebCred, blobs []refBlob) ([]refImage, error) {
	out := make([]refImage, 0, len(blobs))
	for i, b := range blobs {
		key, err := uploadRefImage(ctx, cred, b)
		if err != nil {
			return nil, fmt.Errorf("第 %d 张参考图: %w", i+1, err)
		}
		out = append(out, refImage{ID: uuid.NewString(), Role: "ref", ObjectKey: key})
	}
	return out, nil
}

// refUploadTimeout 上传/下载参考图用的总预算，避免大图拖死整条同步链路。
const refUploadTimeout = 120 * time.Second

func refCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, refUploadTimeout)
}

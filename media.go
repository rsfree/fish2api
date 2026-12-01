// 图像/视频生成:封装 fish.audio 网页版「图像与视频」工具的上游接口。
//
// 协议(2026-10 逆向 + 实测,不需要 reCAPTCHA,与 TTS /task 不同):
//
//	POST /tools/image-video/price   计价:{modelId,variantKey,mode,count,params}
//	                                → {credits, perItemCredits, pricingVersion, contract}
//	POST /tools/image-video/generate 下单:计价字段 + prompt + clientRequestId
//	                                + expectedCredits + pricingVersion
//	                                → {id(group), results[{id,status,mediaItem}]}
//	GET  /task/group/{group_id}     轮询:status / results[i].status(done) /
//	                                results[i].mediaItem.url(R2 地址,带 token 才能下载)
//
// 对外 params 用面板档位(aspect_ratio / resolution / image_size 档位 / quality /
// reasoning / duration);上游各模型族的真实键名与像素串由 media_params.go 折算,例如:
//
//	nano-banana:{"aspect_ratio":"16:9","image_size":"1K"}
//	gpt-image-2:{"quality":"medium","image_size":"1088x608"}
//	minimax-h3-image:{"image_size":{"width":1376,"height":768},"output_format":"jpeg"}
//	文生视频 t2v:{"aspect_ratio":"16:9","resolution":"720p","duration":5}
//	图生视频 i2v:额外要求 startFrame(参考图),暂时只支持 t2i/t2v 纯文本输入。
//
// 资格(实测):图像各套餐可用(free 每天 3 张);视频要 plus 套餐(videoAllowed)。
package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// mediaModels 拉取上游可用模型列表(带可用性与 mode 过滤),原样透传给调用方/面板。
func mediaModels(ctx context.Context, cred *WebCred) (int, []byte, error) {
	resp, err := upRequest(ctx, cred, "GET", "/tools/image-video/models", webHeaders(cred), nil)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, b, nil
}

// mediaEntitlements 查当前账号的图像/视频资格与每日额度。
func mediaEntitlements(ctx context.Context, cred *WebCred) (int, []byte, error) {
	resp, err := upRequest(ctx, cred, "GET", "/tools/image-video/entitlements", webHeaders(cred), nil)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, nil
}

// mediaPriceBody 计价/下单共用的字段(上游两者请求体同形)。
type mediaPriceBody struct {
	ModelID    string         `json:"modelId"`
	VariantKey string         `json:"variantKey"`
	Mode       string         `json:"mode"` // image | video
	Count      int            `json:"count"`
	Params     map[string]any `json:"params"`
	RefImages  []refImage     `json:"refImages,omitempty"` // 图生图/多图生图:上传后的 objectKey 列表
}

// mediaPrice 计价:credits 与 pricingVersion 是下单必带(expectedCredits/pricingVersion)。
func mediaPrice(ctx context.Context, cred *WebCred, body mediaPriceBody) (int, []byte, error) {
	payload, _ := json.Marshal(body)
	resp, err := upRequest(ctx, cred, "POST", "/tools/image-video/price", webHeaders(cred), payload)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if looksLikeChallenge(resp.StatusCode, resp.Header, b) {
		d := blockEgressFor(egressOf(cred), egressPause())
		return 0, nil, fmt.Errorf("%w(已暂停 %s)", errEgressBlocked, d.Round(time.Second))
	}
	return resp.StatusCode, b, nil
}

// handleWebMediaGenerate POST /api/web/media:图像/视频生成(异步)。
// 请求体:{model, variant, mode, count, params, prompt, wait?(秒,可选同步等待)}
// 流程:计价 → 下单(带 expectedCredits 锁价)→ 返回 group_id;
// wait>0 时轮询到完成,把媒体 URL 直接放响应里;否则拿 group_id 自己查。
func handleWebMediaGenerate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Model       string         `json:"model"`
		Variant     string         `json:"variant"`
		Mode        string         `json:"mode"`
		Count       int            `json:"count"`
		Params      map[string]any `json:"params"`
		Prompt      string         `json:"prompt"`
		Wait        int            `json:"wait"`
		DurationSec int            `json:"durationSec"` // 兼容旧调用方:params 里没写 duration 时用它
		Image       imageRefs      `json:"image"`       // 图生图/多图生图:URL / data URI / 裸 base64,保序
		Mask        string         `json:"mask"`        // 上游没有 mask 语义,收到就 400
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if in.Model == "" || in.Prompt == "" {
		fail(w, 400, "model / prompt 必填(可用模型见 /api/web/media/models,档位见 /api/web/media/schema)")
		return
	}
	def, ok := mediaSchema[in.Model]
	if !ok {
		fail(w, 400, "模型 "+in.Model+" 没有参数档位表;可用模型见 /api/web/media/schema")
		return
	}
	if in.Variant == "" {
		in.Variant = def.Variant
	}
	if in.Mode == "" {
		in.Mode = def.Mode
	}
	if in.Count < 1 {
		in.Count = 1
	}
	if def.MaxCount > 0 && in.Count > def.MaxCount {
		fail(w, 400, fmt.Sprintf("模型 %s 单次最多 %d 张", in.Model, def.MaxCount))
		return
	}
	// mask 带像素语义:上游没有这条能力,按「实现不了就 400」处理,不能静默丢弃。
	if strings.TrimSpace(in.Mask) != "" {
		fail(w, 400, "mask unsupported by upstream:fish.audio 图像接口没有 mask 语义,请用 image 做整图编辑")
		return
	}
	// 有图必须走 edit 变体 —— 否则上游按 t2i 出图,参考图等于没给。
	// 变体要在 buildMediaParams 之前定下来:部分模型族的档位键与变体相关。
	if len(in.Image) > 0 && in.Variant != "edit" {
		if in.Variant != "" && in.Variant != "t2i" {
			fail(w, 400, "带 image 时 variant 只能是 edit,收到 "+in.Variant)
			return
		}
		in.Variant = "edit"
	}
	// 载体先解码成字节(一次),换号时只重传不重下。
	explicit := r.Header.Get("X-Account") != "" || r.URL.Query().Get("account") != ""
	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Second)
	defer cancel()
	blobs, err := decodeRefImages(ctx, in.Image)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	// 面板档位 → 上游 params:各模型族的键名/像素串不一样,统一在这里折算
	params, err := buildMediaParams(in.Model, in.Variant, in.Mode, in.Params, in.DurationSec)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}

	priceBody := mediaPriceBody{ModelID: in.Model, VariantKey: in.Variant, Mode: in.Mode, Count: in.Count, Params: params}
	// 冷却维度 = 这个模型。生图被限流只冷却生图这一个模型,TTS 与其他生图模型都照常。
	coolKey := mediaCoolKey(in.Mode, in.Model)

	var groupID string
	var cred *WebCred
	var pickErr error
	var price struct {
		Credits        int    `json:"credits"`
		PricingVersion string `json:"pricingVersion"`
	}
	for attempt := 0; attempt < 2; attempt++ {
		var err error
		cred, err = resolveWebCredImage(r, coolKey)
		if err != nil {
			if attempt == 0 { // 一个可用号都没有:沿用合成路径的 401 语义
				failCredErr(w, err)
				return
			}
			pickErr = err
			break // 换号时没有余量了,统一走下面的冷却/额度提示
		}

		// 计价 + 下单算一次上游动作,整段过账号闸门:同一账号不并发,两次之间留间隔 + 抖动。
		release, gerr := gates.forKey(gateKey(cred)).acquire(ctx)
		if gerr != nil {
			failCredErr(w, gerr)
			return
		}
		releaseOnce := sync.OnceFunc(release)

		// 0) 参考图上传:objectKey 与账号绑定,换号必须重传,所以放在选号之后。
		var refs []refImage
		genParams := params
		if len(blobs) > 0 {
			rctx, rcancel := refCtx(ctx)
			refs, err = uploadRefBlobs(rctx, cred, blobs)
			rcancel()
			if err != nil {
				releaseOnce()
				fail(w, 502, "参考图上传失败: "+err.Error())
				return
			}
			priceBody.RefImages = refs
			// params 里补 reference_assets 只是 Gemini 系的硬要求：只给顶层
			// refImages 时 nano-banana / gemini-3-pro-image 会 enqueue_failed
			// "Invalid input.reference_assets: required."。
			// seedream 系不读该字段，全局补反而被上游入队校验拒绝（0.0.14 回归，
			// 线上图生图 0/9 成功），所以按参数族注入，不做全局补齐。
			if needsRefParams(in.Model) {
				genParams = maps.Clone(params)
				genParams["reference_assets"] = refAssets(refs)
				if in.Prompt != "" {
					genParams["prompt"] = in.Prompt // 网页端 prompt 同时放 params 里
				}
				priceBody.Params = genParams
			}
		}

		// 1) 计价(上游要求下单时带 expectedCredits 与 pricingVersion 锁价)
		status, pb, err := mediaPrice(ctx, cred, priceBody)
		if err != nil {
			releaseOnce()
			failUpErr(w, err)
			return
		}
		if status != 200 {
			releaseOnce()
			mediaError(w, status, pb)
			return
		}
		if json.Unmarshal(pb, &price) != nil || price.Credits == 0 {
			releaseOnce()
			fail(w, 502, "计价响应解析失败: "+string(pb))
			return
		}

		// 2) 下单
		genBody := map[string]any{
			"modelId":         in.Model,
			"variantKey":      in.Variant,
			"mode":            in.Mode,
			"count":           in.Count,
			"params":          genParams,
			"prompt":          in.Prompt,
			"clientRequestId": uuid.NewString(),
			"expectedCredits": price.Credits,
			"pricingVersion":  price.PricingVersion,
		}
		if len(refs) > 0 {
			genBody["refImages"] = refs
		}
		payload, _ := json.Marshal(genBody)
		resp, err := upRequest(ctx, cred, "POST", "/tools/image-video/generate", webHeaders(cred), payload)
		if err != nil {
			releaseOnce()
			failUpErr(w, err)
			return
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		releaseOnce()

		if looksLikeChallenge(resp.StatusCode, resp.Header, b) {
			d := blockEgressFor(egressOf(cred), egressPause())
			logf("生图上游返回风控挑战页,暂停该出口 %s", d.Round(time.Second))
			failRetry(w, http.StatusServiceUnavailable, "上游返回风控挑战页,本机暂停出站,稍后重试", d)
			return
		}

		// 上游 4xx 的 body 形如 {"code":"FREE_IMAGE_DAILY_LIMIT_REACHED",...}。
		// 先解析 code:日配额类不是限流,不能进冷却 —— 当天不会恢复,冷却只会把一个
		// 还能跑 TTS 的号也一起踢出池子。
		var ue struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(b, &ue)
		quota := isQuotaCode(ue.Code)

		if cred.Account != nil && quota {
			if ue.Code == "RISK_DAILY_LIMIT" {
				until := store.BlockImageToday(cred.Account.Name)
				logf("账号 %s 命中上游风控日限额,生图挡到 %s(%s)", cred.Account.Name, until.Local().Format("01-02 15:04"), ue.Code)
			} else {
				store.MarkImageExhausted(cred.Account.Name)
				logf("账号 %s 今日生图额度已用完(%s),换号重试", cred.Account.Name, ue.Code)
			}
			store.Save()
		}
		// 限流与故障:只冷却这个模型(按连续失败次数指数退避,并优先听上游 Retry-After)。
		// 账号级冷却会让"不能生图"连带停掉 TTS,所以这里按模型记账。
		if cred.Account != nil && !quota && (resp.StatusCode == 429 || resp.StatusCode >= 500) {
			d := store.PenalizeFor(cred.Account.Name, coolKey, retryAfter(resp),
				resp.StatusCode == http.StatusTooManyRequests, cmp.Or(ue.Code, fmt.Sprintf("HTTP %d", resp.StatusCode)))
			logf("账号 %s 在「%s」上被上游 %d 限流,冷却 %s 后再轮到它(其他模型/合成不受影响)",
				cred.Account.Name, coolLabel(coolKey), resp.StatusCode, d)
		}
		if cred.Account != nil && resp.StatusCode == 402 {
			if bal, ok := packageBalance(cred); ok {
				store.SetCreditOut(cred.Account.Name, bal)
				logf("账号 %s 生图额度用完(还剩 %.0f),合成与生图都先跳过它", cred.Account.Name, bal)
			}
		}

		if resp.StatusCode == 200 {
			var group struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(b, &group) != nil || group.ID == "" {
				fail(w, 502, "下单响应里没有任务 id: "+string(b))
				return
			}
			groupID = group.ID
			if cred.Account != nil { // 记账:每号每天的免费生图额度有限;顺手记下任务归属,轮询才能问回同一个号
				setGroupOwner(groupID, cred.Account.Name)
				store.NoteImageGenerated(cred.Account.Name, in.Count)
				store.SuccessFor(cred.Account.Name, coolKey)
				store.Save()
			}
			break
		}

		// 日配额已记满、账号刚进冷却、或上游 5xx:换一个还有余量的号再来一次,
		// 而不是把第一个号的失败直接甩给调用方。显式 X-Account 指定时不换。
		if !explicit && attempt == 0 && (quota || resp.StatusCode == 429 || resp.StatusCode >= 500) {
			continue
		}
		if ue.Code == "" {
			mediaError(w, resp.StatusCode, b)
			return
		}
		writeJSON(w, resp.StatusCode, map[string]any{
			"detail": ue.Code + ": " + cmp.Or(ue.Message, "上游拒绝(额度/资格/参数)"),
			"code":   ue.Code,
		})
		return
	}
	if groupID == "" {
		if errors.Is(pickErr, errNoImageQuota) { // 有号可用,只是今天的生图额度都用完了:不是鉴权失败
			fail(w, 429, fmt.Sprintf("可用账号今天的生图额度都用完了(当前上限 %d 张/天/号);用 X-Account 指定会员号,或明天再试", imageDailyLimit()))
			return
		}
		if pickErr != nil { // 第二次换号时全在冷却 / 排队超时:把准确的 Retry-After 交给调用方
			failCredErr(w, pickErr)
			return
		}
		fail(w, 429, fmt.Sprintf("可用账号今天的生图额度都用完了(当前上限 %d 张/天/号);用 X-Account 指定会员号,或明天再试", imageDailyLimit()))
		return
	}

	// 3) wait>0:同步轮询到完成(方便 curl 一把梭);否则立刻返回 group_id
	if in.Wait <= 0 {
		writeJSON(w, 200, map[string]any{
			"group_id": groupID, "status": "generating",
			"credits_charged": price.Credits,
			"poll":            "GET /api/web/media/" + groupID,
		})
		return
	}
	result := pollMediaGroup(r.Context(), cred, groupID, time.Duration(in.Wait)*time.Second)
	writeJSON(w, 200, map[string]any{
		"group_id": groupID, "credits_charged": price.Credits, "result": result,
	})
}

// groupOwner 一个任务组的归属:上游按用户隔离,拿 A 号的 token 查 B 号的组必然查不到。
type groupOwner struct {
	Account string `json:"account"`
	At      int64  `json:"at"` // unix 秒,用于清理
}

// groupOwners 记住任务组是哪个账号下的单。store.Pick 是轮询选号,多账号时第二秒就可能问到别的号上,
// 所以下单时记一笔、查询时默认用同一个号(调用方显式给 X-Account / ?account= 时以调用方为准)。
// 落盘到 data/media_tasks.json:重启后照常查得到,否则部署一次就把跑着的任务弄丢。
type groupOwnerStore struct {
	sync.Mutex
	loaded bool
	m      map[string]groupOwner
}

var groupOwners = &groupOwnerStore{m: map[string]groupOwner{}}

// groupOwnersPath 归属表位置:默认跟账号库同目录,可用 MEDIA_TASKS_FILE 覆盖(测试/多实例)。
func groupOwnersPath() string {
	if p := os.Getenv("MEDIA_TASKS_FILE"); p != "" {
		return p
	}
	return filepath.Join(filepath.Dir(store.path), "media_tasks.json")
}

// loadLocked 首次访问时读盘;文件不存在或损坏都当空表,不能因为一张缓存表起不来。
func (g *groupOwnerStore) loadLocked() {
	if g.loaded {
		return
	}
	g.loaded = true
	if b, err := os.ReadFile(groupOwnersPath()); err == nil {
		var m map[string]groupOwner
		if json.Unmarshal(b, &m) == nil && m != nil {
			g.m = m
		}
	}
	if g.m == nil {
		g.m = map[string]groupOwner{}
	}
	g.pruneLocked()
}

// pruneLocked 清掉 24 小时前的记录:生图任务活不过几分钟,留一天只为覆盖跨夜排障。
func (g *groupOwnerStore) pruneLocked() {
	cut := time.Now().Add(-24 * time.Hour).Unix()
	for k, v := range g.m {
		if v.At < cut {
			delete(g.m, k)
		}
	}
}

func (g *groupOwnerStore) saveLocked() {
	b, err := json.Marshal(g.m)
	if err != nil {
		return
	}
	p := groupOwnersPath()
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		logf("保存任务归属表失败: %v", err)
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		logf("保存任务归属表失败: %v", err)
	}
}

func setGroupOwner(groupID, account string) {
	if groupID == "" || account == "" {
		return
	}
	groupOwners.Lock()
	defer groupOwners.Unlock()
	groupOwners.loadLocked()
	groupOwners.pruneLocked() // 每次写入顺手清一遍(表最多几千条,忽略不计)
	groupOwners.m[groupID] = groupOwner{Account: account, At: time.Now().Unix()}
	groupOwners.saveLocked()
}

func groupOwnerOf(groupID string) string {
	groupOwners.Lock()
	defer groupOwners.Unlock()
	groupOwners.loadLocked()
	return groupOwners.m[groupID].Account
}

// handleWebMediaStatus GET /api/web/media/{group_id}:查任务状态/结果。
func handleWebMediaStatus(w http.ResponseWriter, r *http.Request) {
	gid := r.PathValue("group_id")
	// 轮询固定回下单的账号;显式指定账号时不覆盖
	if r.Header.Get("X-Account") == "" && r.URL.Query().Get("account") == "" {
		if owner := groupOwnerOf(gid); owner != "" {
			r = r.Clone(r.Context())
			r.Header.Set("X-Account", owner)
		}
	}
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	wait, _ := time.ParseDuration(r.URL.Query().Get("wait") + "s")
	if wait <= 0 {
		wait = 5 * time.Second
	}
	if wait > 5*time.Minute {
		wait = 5 * time.Minute
	}
	writeJSON(w, 200, pollMediaGroup(r.Context(), cred, gid, wait))
}

// mediaPollInterval 结果轮询间隔;测试里调小,免得等真实的 4 秒。
var mediaPollInterval = 4 * time.Second

// pollMediaGroup 轮询任务组到完成或超时;返回上游最终 JSON。
//
// 偶发故障分两类,不能一视同仁(线上实测:4 分钟等待里一次网络抖动就让整单 502):
//   - 4xx(任务不存在/无权查)与"调用方断开/出口熔断":确定性结果,立即返回;
//   - 网络错误与 5xx:临时性故障,容忍连错 maxPollFails 次后继续等 —— 任务在上游
//     还在跑,提前放弃等于让调用方白等又拿不到结果。拿到一次 200 就把计数清零。
//
// 真正的"任务失败"是 done + failed 分支,不在这里判。
func pollMediaGroup(ctx context.Context, cred *WebCred, groupID string, maxWait time.Duration) any {
	deadline := time.Now().Add(maxWait)
	fails := 0
	const maxPollFails = 3
	for {
		body, status, err := fetchMediaGroup(ctx, cred, groupID)
		switch {
		case err != nil:
			if !retriablePollErr(err) {
				return map[string]any{"error": err.Error()}
			}
			if fails++; fails >= maxPollFails {
				return map[string]any{"error": fmt.Sprintf("连续 %d 次查不到任务状态: %v", fails, err)}
			}
		case status >= 500:
			if fails++; fails >= maxPollFails {
				return map[string]any{"status": status, "body": json.RawMessage(validMediaJSON(body))}
			}
		case status != 200:
			return map[string]any{"status": status, "body": json.RawMessage(validMediaJSON(body))}
		default:
			fails = 0 // 拿到 200 就翻篇
			if done, out := mediaGroupResult(body); done || time.Now().After(deadline) {
				return out
			}
		}
		if time.Now().After(deadline) {
			return map[string]any{"error": "等待超时"}
		}
		select {
		case <-ctx.Done():
			return map[string]any{"error": "等待超时"}
		case <-time.After(mediaPollInterval):
		}
	}
}

// fetchMediaGroup 查一次任务组。
func fetchMediaGroup(ctx context.Context, cred *WebCred, groupID string) ([]byte, int, error) {
	resp, err := upRequest(ctx, cred, "GET", "/task/group/"+groupID, webHeaders(cred), nil)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return b, resp.StatusCode, nil
}

// mediaGroupResult 解析一次任务组响应:done = 每一张图都到了终态(done/failed);
// out 是回给调用方的视图(结果 URL 已签名)。
func mediaGroupResult(b []byte) (bool, any) {
	var d struct {
		Status  string `json:"status"`
		Results []struct {
			Status    string `json:"status"`
			MediaItem *struct {
				URL  string `json:"url"`
				Type string `json:"type"`
			} `json:"mediaItem"`
			FailureReason string `json:"failureReason"`
		} `json:"results"`
	}
	if json.Unmarshal(b, &d) != nil {
		return true, map[string]any{"error": "轮询响应解析失败"}
	}
	done := len(d.Results) > 0
	for _, r := range d.Results {
		if r.Status != "done" && r.Status != "failed" {
			done = false
		}
	}
	return done, json.RawMessage(signMediaURLs(b))
}

// retriablePollErr 轮询错误里哪些值得再试:调用方断开与出口熔断都是确定性状态,重试无意义。
func retriablePollErr(err error) bool {
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, errEgressBlocked) && !errors.Is(err, errEgressUnavailable)
}

// handleWebMediaFile GET /api/web/media/file?url=<R2地址>&sig=<签名>:代理下载结果文件;
// guard 里用 ?sig= 签名放行(15 分钟有效,不需要 Authorization 头)。
func handleWebMediaFile(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	resp, status, err := fetchMediaFile(ctx, r, r.URL.Query().Get("url"))
	if err != nil {
		fail(w, status, err.Error())
		return
	}
	streamBack(w, resp, cmp.Or(resp.Header.Get("Content-Type"), "application/octet-stream"))
}

// fetchMediaFile 带账号 token 取结果文件:R2 的 URL 要登录态才能下,浏览器 <img> 和 API 客户端都直接拿不到,
// 所以由本服务代取。出错时返回该回给调用方的状态码。
func fetchMediaFile(ctx context.Context, r *http.Request, rawURL string) (*http.Response, int, error) {
	if !strings.HasPrefix(rawURL, "https://platform.r2.fish.audio/") {
		return nil, 400, errors.New("缺少合法的 url 参数(仅允许 platform.r2.fish.audio 的结果文件)")
	}
	cred, err := resolveWebCred(r)
	if err != nil {
		return nil, 401, err
	}
	dl, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return nil, 502, err
	}
	dl.Header.Set("Authorization", "Bearer "+cred.Token)
	// 结果文件也是账号态请求：必须和该账号的 API/reCAPTCHA 从同一个出口出去。
	eg, client, cerr := egresses.forCred(cred)
	if cerr != nil {
		return nil, 503, cerr
	}
	if d := egressBlockedFor(eg); d > 0 {
		return nil, 503, fmt.Errorf("%w(还需 %s)", errEgressBlocked, d.Round(time.Second))
	}
	resp, err := client.Do(dl)
	if err != nil {
		return nil, 502, fmt.Errorf("下载失败: %w", err)
	}
	return resp, 200, nil
}

// isQuotaCode 上游的日配额类错误码,当天不会恢复,不能按限流去冷却:
//   - FREE_IMAGE_DAILY_LIMIT_REACHED:免费号的 3 张/天用完,记满 ImageUsed;
//   - RISK_DAILY_LIMIT:风控日限额(会员也会命中,如 zero-pay 订阅 / IP 聚集),
//     不占免费额度,挡到 UTC 次日 0 点即可。
func isQuotaCode(code string) bool {
	switch code {
	case "FREE_IMAGE_DAILY_LIMIT_REACHED", "RISK_DAILY_LIMIT":
		return true
	}
	return false
}

// mediaError 上游非 200 的 JSON 错误体原样透传给调用方。
func mediaError(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if json.Valid(body) {
		_, _ = w.Write(body)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"message": string(body)})
}

// validMediaJSON 非 JSON 字节转成 JSON 字符串,方便塞进响应体。
func validMediaJSON(b []byte) []byte {
	if json.Valid(b) {
		return b
	}
	c, _ := json.Marshal(string(b))
	return c
}

// handleWebMediaModels GET /api/web/media/models:上游图像/视频模型列表(带 available 与 modes)。
func handleWebMediaModels(w http.ResponseWriter, r *http.Request) {
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	status, b, err := mediaModels(ctx, cred)
	if err != nil {
		fail(w, 502, "上游请求失败: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// handleWebMediaEntitlements GET /api/web/media/entitlements:资格与每日额度。
func handleWebMediaEntitlements(w http.ResponseWriter, r *http.Request) {
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	status, b, err := mediaEntitlements(ctx, cred)
	if err != nil {
		fail(w, 502, "上游请求失败: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// ---------------------------------------------------------------- 媒体签名(<img> 标签下载用)

// mediaSign 生成 "过期时间.HMAC(path,过期时间)" 签名:<img> 标签带不了 Authorization,
// 面板用签名 URL 让浏览器直接加载;签名只对单个路径 + 15 分钟有效。
func mediaSign(path string) string {
	exp := fmt.Sprintf("%d", time.Now().Add(15*time.Minute).Unix())
	mac := hmacSHA256(mediaSignSecret(), exp+"|"+path)
	return exp + "." + mac
}

// mediaSignVerify 校验签名:路径一致且未过期。
func mediaSignVerify(path, sig string) bool {
	dot := strings.LastIndex(sig, ".")
	if dot <= 0 {
		return false
	}
	exp, mac := sig[:dot], sig[dot+1:]
	var expInt int64
	if _, err := fmt.Sscanf(exp, "%d", &expInt); err != nil || time.Now().Unix() > expInt {
		return false
	}
	expect := hmacSHA256(mediaSignSecret(), exp+"|"+path)
	return subtleCmp(mac, expect)
}

func mediaSignSecret() string {
	if s := os.Getenv("MEDIA_SIGN_SECRET"); s != "" {
		return s
	}
	return "fish2api-media|" + os.Getenv("ACCESS_KEY") // 没单独配时从管理员密钥派生(面板里换了密钥,之前发的签名链接随之失效)
}

func hmacSHA256(secret, msg string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

func subtleCmp(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// signMediaURLs 给结果 JSON 里每个 mediaItem.url 附一个签名下载地址 sigUrl(15 分钟有效),
// 面板的 <img>/<video> 标签直接用它,绕过 Authorization 头的限制。
func signMediaURLs(body []byte) []byte {
	var d map[string]any
	if json.Unmarshal(body, &d) != nil {
		return body
	}
	results, _ := d["results"].([]any)
	for i, r := range results {
		item, ok := r.(map[string]any)
		if !ok {
			continue
		}
		mi, ok := item["mediaItem"].(map[string]any)
		if !ok {
			continue
		}
		// 签名对象 = 原始未解码的 RequestURI(guard 校验端用 r.URL.RequestURI(),两边字节一致)
		raw := "/api/web/media/file?url=" + url.QueryEscape(mi["url"].(string))
		mi["sigUrl"] = raw + "&sig=" + mediaSign(raw)
		_ = i
	}
	out, err := json.Marshal(d)
	if err != nil {
		return body
	}
	return out
}

// ---------------------------------------------------------------- OpenAI 图像接口(给 new-api 这类客户端用)

// fishImageOpts 文生图的 Fish 参数,和 /api/web/media 的 params 同义。放顶层或 extra_fields 里都行:
// 经 new-api 转发 /v1/images/generations 时只有 extra_fields 会原样保留。
type fishImageOpts struct {
	AspectRatio string         `json:"aspect_ratio"` // 不给就按 size 取最接近的比例
	ImageSize   string         `json:"image_size"`   // 1K / 2K…;不给就看 quality(high / hd 用 2K)
	Params      map[string]any `json:"params"`       // 其他计价档位参数,原样带上
}

// openAIImageRequest 是 POST /v1/images/generations 的请求体。
// 异步入口 /async/v1/images/generations 用同一份 —— 调用方只改 URL 就能从「等出图」换成「拿任务号」。
type openAIImageRequest struct {
	Model          string        `json:"model"`
	Prompt         string        `json:"prompt"`
	N              int           `json:"n"`
	Size           string        `json:"size"`
	Quality        string        `json:"quality"`
	ResponseFormat string        `json:"response_format"`
	Image          imageRefs     `json:"image"` // string | string[]:URL / data URI / 裸 base64,保序
	Mask           string        `json:"mask"`  // 上游无 mask 语义,收到即 400
	ExtraFields    fishImageOpts `json:"extra_fields"`
	fishImageOpts
}

// nativeBody 把请求折成 /api/web/media 的原生 body。wait 由入口自己定:
// 同步 240 秒等到出图,异步 0(只下单)。
func (in openAIImageRequest) nativeBody(wait int) []byte {
	imageSize := "1K"
	if in.Quality == "high" || in.Quality == "hd" {
		imageSize = "2K"
	}
	params := map[string]any{
		"aspect_ratio": cmp.Or(in.ExtraFields.AspectRatio, in.AspectRatio, aspectOf(in.Size)),
		"image_size":   cmp.Or(in.ExtraFields.ImageSize, in.ImageSize, imageSize),
	}
	maps.Copy(params, in.Params)
	maps.Copy(params, in.ExtraFields.Params)
	out := map[string]any{
		"model": strings.TrimPrefix(cmp.Or(in.Model, "nano-banana"), "fish-"), "variant": in.variantKey(), "mode": "image",
		"count": max(in.N, 1), "params": params, "prompt": in.Prompt, "wait": wait,
	}
	if len(in.Image) > 0 {
		out["image"] = []string(in.Image)
	}
	body, _ := json.Marshal(out)
	return body
}

// variantKey 有图走 edit、无图走 t2i —— 上游按变体选执行分支,给错等于丢参考图。
func (in openAIImageRequest) variantKey() string {
	if len(in.Image) > 0 {
		return "edit"
	}
	return "t2i"
}

// handleOpenAIImages POST /v1/images/generations:OpenAI 格式的文生图。内部走 /api/web/media 同一套
// (计价 → 下单 → 等结果),再换成 OpenAI 的 {created, data:[{url} | {b64_json}]}。
// model 是 Fish 的图像模型(fish- 前缀可带可不带);url 是本服务 15 分钟有效的签名下载链接。
func handleOpenAIImages(w http.ResponseWriter, r *http.Request) {
	var in openAIImageRequest
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if strings.TrimSpace(in.Mask) != "" {
		fail(w, 400, "mask unsupported by upstream:fish.audio 图像接口没有 mask 语义,请改用 image 整图编辑")
		return
	}
	body := in.nativeBody(240)
	// 借 handleWebMediaGenerate 走完整流程(选账号、错误格式、请求记录都一样),结果录下来再换格式
	rec := httptest.NewRecorder()
	inner := r.Clone(r.Context())
	inner.Body = io.NopCloser(bytes.NewReader(body))
	handleWebMediaGenerate(rec, inner)
	if rec.Code != 200 {
		w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}
	var out struct {
		GroupID string `json:"group_id"`
		Result  struct {
			Results []struct {
				FailureReason string `json:"failureReason"`
				MediaItem     *struct {
					URL    string `json:"url"`
					SigURL string `json:"sigUrl"`
				} `json:"mediaItem"`
			} `json:"results"`
		} `json:"result"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	// 走到这里已经下单扣了额度:之后出错只回 400(生成失败)或 504(超时、取不到图),
	// new-api 默认对这两个不重试,免得它再下一单、重复扣费
	data, reason := []map[string]string{}, ""
	for _, x := range out.Result.Results {
		if x.MediaItem == nil {
			reason = cmp.Or(x.FailureReason, reason)
			continue
		}
		if in.ResponseFormat != "b64_json" {
			data = append(data, map[string]string{"url": publicBase(r) + x.MediaItem.SigURL})
			continue
		}
		resp, _, err := fetchMediaFile(r.Context(), r, x.MediaItem.URL)
		if err != nil {
			fail(w, 504, "图片已生成,但取图失败: "+err.Error())
			return
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			fail(w, 504, fmt.Sprintf("图片已生成,但取图失败: HTTP %d", resp.StatusCode))
			return
		}
		data = append(data, map[string]string{"b64_json": base64.StdEncoding.EncodeToString(b)})
	}
	switch {
	case len(data) > 0:
		writeJSON(w, 200, map[string]any{"created": time.Now().Unix(), "data": data})
	case reason != "":
		fail(w, 400, "图片没生成出来: "+reason)
	default:
		fail(w, 504, "等了 4 分钟还没出图,任务号 "+out.GroupID+",可以用 GET /api/web/media/任务号 再查")
	}
}

// handleAsyncImageCreate POST /async/v1/images/generations:同步接口的异步透传。
//
// 请求体与 /v1/images/generations 完全一致(连 extra_fields / params 都一样),差别只有两处:
// 内部固定 wait=0 只下单,以及回 202 + 原生任务视图(group_id / status / credits_charged / poll)。
// 这里刻意不做 OpenAI 式 task_id 投影:上游本来就是异步任务,形状原样转给调用方最省事,
// 也不会因为多一层状态词表而与真实状态对不上。
func handleAsyncImageCreate(w http.ResponseWriter, r *http.Request) {
	var in openAIImageRequest
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	// 异步结果要被反复轮询,只交付 URL;b64 无法兑现,零成本拒单比默默忽略诚实
	if in.ResponseFormat == "b64_json" {
		fail(w, 400, "异步入口只交付 URL(没有 b64_json):去掉 response_format,或改用同步的 /v1/images/generations")
		return
	}
	if strings.TrimSpace(in.Mask) != "" {
		fail(w, 400, "mask unsupported by upstream:fish.audio 图像接口没有 mask 语义,请改用 image 整图编辑")
		return
	}
	rec := httptest.NewRecorder()
	inner := r.Clone(r.Context())
	inner.Body = io.NopCloser(bytes.NewReader(in.nativeBody(0)))
	handleWebMediaGenerate(rec, inner) // 选账号、计价、下单、错误映射全复用
	if rec.Code != http.StatusOK {
		w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}
	var view map[string]any
	if json.Unmarshal(rec.Body.Bytes(), &view) != nil {
		fail(w, 502, "下单响应解析失败: "+rec.Body.String())
		return
	}
	if id, _ := view["group_id"].(string); id != "" {
		view["poll"] = "/async/v1/images/generations/" + url.PathEscape(id)
	}
	writeJSON(w, http.StatusAccepted, view)
}

// handleAsyncImageStatus GET /async/v1/images/generations/{group_id}:查任务。
// 与 GET /api/web/media/{group_id} 同一条实现(默认 5 秒长轮询,?wait=秒 覆盖,上限 5 分钟);
// 账号由下单时记下的归属决定,见 groupOwnerOf。
func handleAsyncImageStatus(w http.ResponseWriter, r *http.Request) {
	handleWebMediaStatus(w, r)
}

// aspectOf 把 OpenAI 的 size(如 1792x1024)换成最接近的常用比例;没给或认不出就 1:1。
func aspectOf(size string) string {
	ws, hs, ok := strings.Cut(size, "x")
	sw, err1 := strconv.ParseFloat(ws, 64)
	sh, err2 := strconv.ParseFloat(hs, 64)
	if !ok || err1 != nil || err2 != nil || sw <= 0 || sh <= 0 {
		return "1:1"
	}
	best, diff := "1:1", math.Inf(1)
	for _, a := range []string{"1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3"} {
		xs, ys, _ := strings.Cut(a, ":")
		x, _ := strconv.ParseFloat(xs, 64)
		y, _ := strconv.ParseFloat(ys, 64)
		if d := math.Abs(math.Log(sw/sh) - math.Log(x/y)); d < diff {
			best, diff = a, d
		}
	}
	return best
}

// publicBase 调用方看到的本服务地址(经反代时取 X-Forwarded-Proto / X-Forwarded-Host),把下载链接写成完整网址。
func publicBase(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return cmp.Or(r.Header.Get("X-Forwarded-Proto"), scheme) + "://" + cmp.Or(r.Header.Get("X-Forwarded-Host"), r.Host)
}

var imgModels struct {
	sync.Mutex
	ids []string
	at  time.Time
}

// imageModels 账号能用的文生图模型,加 fish- 前缀(gpt-image-2 这类名字容易和 new-api 里别的渠道撞);
// 缓存 10 分钟,查不到就不列。topaz/… 这类要先给原图的工具不列。
func imageModels(r *http.Request) []string {
	imgModels.Lock()
	defer imgModels.Unlock()
	if time.Since(imgModels.at) < 10*time.Minute {
		return imgModels.ids
	}
	cred, err := resolveWebCred(r)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	status, b, err := mediaModels(ctx, cred)
	var list []struct {
		ID        string   `json:"id"`
		Available bool     `json:"available"`
		Modes     []string `json:"modes"`
	}
	if err != nil || status != 200 || json.Unmarshal(b, &list) != nil {
		return nil
	}
	ids := []string{}
	for _, m := range list {
		// 只列有档位表的模型:没有 family/参数表就折不出上游计价参数,列出来反而会 400
		if _, ok := mediaSchema[m.ID]; !ok {
			continue
		}
		if m.Available && slices.Contains(m.Modes, "image") && !strings.Contains(m.ID, "/") {
			ids = append(ids, "fish-"+m.ID)
		}
	}
	imgModels.ids, imgModels.at = ids, time.Now()
	return ids
}

// handleWebMediaSchema GET /api/web/media/schema:内嵌的参数档位表
// (每个模型的 mode、variant、参数选项、默认值;来源见 media_schema.go)。
func handleWebMediaSchema(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(mediaSchemaJSON)
}

// handleWebMediaPrice POST /api/web/media/price:计价预览(不下单不扣费)。
// 请求体与 /api/web/media 相同(model/variant/mode/count/params),返回 credits 与 pricingVersion。
func handleWebMediaPrice(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Model       string         `json:"model"`
		Variant     string         `json:"variant"`
		Mode        string         `json:"mode"`
		Count       int            `json:"count"`
		Params      map[string]any `json:"params"`
		DurationSec int            `json:"durationSec"`
		Wait        int            `json:"wait"`
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	def, ok := mediaSchema[in.Model]
	if !ok {
		fail(w, 400, "模型 "+in.Model+" 没有参数档位表;可用模型见 /api/web/media/schema")
		return
	}
	if in.Variant == "" {
		in.Variant = def.Variant
	}
	if in.Mode == "" {
		in.Mode = def.Mode
	}
	if in.Count < 1 {
		in.Count = 1
	}
	if def.MaxCount > 0 && in.Count > def.MaxCount {
		fail(w, 400, fmt.Sprintf("模型 %s 单次最多 %d 张", in.Model, def.MaxCount))
		return
	}
	params, err := buildMediaParams(in.Model, in.Variant, in.Mode, in.Params, in.DurationSec)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	body := mediaPriceBody{ModelID: in.Model, VariantKey: in.Variant, Mode: in.Mode, Count: in.Count, Params: params}
	cred, err := resolveWebCred(r)
	if err != nil {
		failCredErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	status, b, err := mediaPrice(ctx, cred, body)
	if err != nil {
		failUpErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// 图像/视频计价档位的「面板档位 → 上游 params」映射。
//
// 上游 /tools/image-video/price 是按参数精确匹配计价档位的，而各模型族的参数键并不统一
// (2026-12-01 从 fish.audio 前端 bundle 逆向并逐档实测):
//
//	nano-banana / gemini-3-pro-image   {"aspect_ratio":"16:9","image_size":"1K"}
//	seedream-4-5 / 5-0                 {"watermark":false,"image_size":"2560x1440"}
//	gpt-image-2 / 2.5 / 2.6            {"quality":"medium","image_size":"1088x608"[,"reasoning_effort":"high"]}
//	minimax-h3-image                   {"image_size":{"width":1376,"height":768},"output_format":"jpeg"}
//	视频                                duration 是数字(秒);kling-3-pro 要字符串、seedance-1.5 用 ratio
//
// 面板和 /api 调用方只需要给 UI 档位(aspect_ratio / resolution / image_size 档位 /
// quality / reasoning / duration),键名与像素串在这里统一换算。换算表来自上游前端，
// 不是猜的；未知模型或未知参数一律 400，不静默丢弃。
package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// 上游前端的像素档位表(gpt-image-2 系 / seedream / minimax 图像各一份)。
var mediaPixelTables = struct {
	GPT    map[string]map[string]string
	Seed45 map[string]map[string]string
	Seed50 map[string]map[string]string
	Mini   map[string]map[string][2]int
}{
	GPT: map[string]map[string]string{
		"1K": {"3:1": "1440x480", "21:9": "1344x576", "2:1": "1152x576", "16:9": "1088x608", "3:2": "1152x768", "4:3": "1024x768", "5:4": "960x768", "1:1": "1024x1024", "4:5": "768x960", "3:4": "768x1024", "2:3": "768x1152", "9:16": "608x1088", "1:2": "576x1152", "1:3": "480x1440"},
		"2K": {"3:1": "2016x672", "21:9": "2016x864", "2:1": "2048x1024", "16:9": "2048x1152", "3:2": "2016x1344", "4:3": "2048x1536", "5:4": "2000x1600", "1:1": "2048x2048", "4:5": "1600x2000", "3:4": "1536x2048", "2:3": "1344x2016", "9:16": "1152x2048", "1:2": "1024x2048", "1:3": "672x2016"},
		"4K": {"3:1": "3840x1280", "21:9": "3696x1584", "2:1": "3840x1920", "16:9": "3840x2160", "3:2": "3456x2304", "4:3": "3312x2496", "5:4": "3200x2560", "1:1": "2880x2880", "4:5": "2560x3200", "3:4": "2496x3312", "2:3": "2304x3456", "9:16": "2160x3840", "1:2": "1920x3840", "1:3": "1280x3840"},
	},
	Seed45: map[string]map[string]string{
		"2K": {"16:9": "2560x1440", "4:3": "2304x1728", "1:1": "2048x2048", "3:4": "1728x2304", "9:16": "1440x2560"},
		"4K": {"16:9": "4096x2304", "4:3": "4096x3072", "1:1": "4096x4096", "3:4": "3072x4096", "9:16": "2304x4096"},
	},
	Seed50: map[string]map[string]string{
		"2K": {"16:9": "2560x1440", "4:3": "2304x1728", "1:1": "2048x2048", "3:4": "1728x2304", "9:16": "1440x2560"},
		"3K": {"16:9": "3072x1728", "4:3": "3072x2304", "1:1": "3072x3072", "3:4": "2304x3072", "9:16": "1728x3072"},
	},
	Mini: map[string]map[string][2]int{
		"1K": {"21:9": {1568, 672}, "16:9": {1376, 768}, "3:2": {1248, 832}, "4:3": {1184, 896}, "5:4": {1152, 928}, "1:1": {1024, 1024}, "4:5": {928, 1152}, "3:4": {896, 1184}, "2:3": {832, 1248}, "9:16": {768, 1376}},
		"2K": {"21:9": {3136, 1344}, "16:9": {2720, 1536}, "3:2": {2496, 1664}, "4:3": {2368, 1760}, "5:4": {2304, 1824}, "1:1": {2048, 2048}, "4:5": {1824, 2304}, "3:4": {1760, 2368}, "2:3": {1664, 2496}, "9:16": {1536, 2720}},
		"4K": {"21:9": {6272, 2688}, "16:9": {5472, 3072}, "3:2": {5024, 3360}, "4:3": {4736, 3552}, "5:4": {4576, 3648}, "1:1": {4096, 4096}, "4:5": {3648, 4576}, "3:4": {3552, 4736}, "2:3": {3360, 5024}, "9:16": {3072, 5472}},
	},
}

type mediaParamInput struct {
	AspectRatio string
	Resolution  string
	Quality     string
	Reasoning   string
	Duration    string
	Explicit    any // 显式 image_size: "1088x608" 或 {width,height}，优先于档位换算
	WithAudio   *bool
}

// buildMediaParams 把面板档位折成上游计价/下单用的 params。
// 入参用 UI 档位键(aspect_ratio / resolution / image_size 档位 / quality / reasoning /
// duration / with_audio)，也接受 camelCase 别名；未知键直接报错。
func buildMediaParams(model, variant, mode string, raw map[string]any, legacyDurationSec int) (map[string]any, error) {
	def, ok := mediaSchema[model]
	if !ok {
		return nil, fmt.Errorf("模型 %s 没有参数档位表(见 /api/web/media/schema),换一个模型", model)
	}
	// 图像模型的「有图编辑」是独立变体 edit,但档位与计价键跟 t2i 完全一致
	// (model_defs 里每个图像模型都同时有 edit/t2i 两个变体,roles 只有 edit 带 ref)。
	if variant != "" && def.Variant != "" && variant != def.Variant {
		if !(def.Mode == "image" && def.Variant == "t2i" && variant == "edit") {
			return nil, fmt.Errorf("模型 %s 只支持 variant=%s,收到 %s", model, def.Variant, variant)
		}
	}
	if mode != "" && def.Mode != "" && mode != def.Mode {
		return nil, fmt.Errorf("模型 %s 的 mode 是 %s,收到 %s", model, def.Mode, mode)
	}

	in, err := parseMediaParamInput(raw, legacyDurationSec)
	if err != nil {
		return nil, err
	}
	ar, err := normalizeAspect(in.AspectRatio, def)
	if err != nil {
		return nil, err
	}
	res, err := normalizeResolution(in.Resolution, def)
	if err != nil {
		return nil, err
	}
	q, err := normalizeStrict("quality", in.Quality, "quality", def)
	if err != nil {
		return nil, err
	}
	rsn, err := normalizeStrict("reasoning", in.Reasoning, "reasoning", def)
	if err != nil {
		return nil, err
	}
	dur, err := normalizeDuration(in.Duration, def)
	if err != nil {
		return nil, err
	}

	if def.Mode == "image" {
		return buildImageParams(def.Family, ar, res, q, rsn, in.Explicit)
	}
	return buildVideoParams(def.Family, ar, res, dur, in.WithAudio)
}

func parseMediaParamInput(raw map[string]any, legacyDurationSec int) (mediaParamInput, error) {
	var in mediaParamInput
	for k, v := range raw {
		switch k {
		case "aspect_ratio", "aspectRatio":
			in.AspectRatio = anyString(v)
		case "resolution":
			in.Resolution = anyString(v)
		case "image_size", "imageSize":
			if s, ok := v.(string); ok && !strings.ContainsAny(s, "xX") {
				in.Resolution = s // image_size 也可以是档位(OpenAI 入口就是这么传的)
			} else {
				in.Explicit = v
			}
		case "quality":
			in.Quality = anyString(v)
		case "reasoning", "reasoning_effort":
			in.Reasoning = anyString(v)
		case "duration":
			in.Duration = anyString(v)
		case "duration_sec", "durationSec":
			if n, ok := anyInt(v); ok {
				in.Duration = strconv.Itoa(n)
			}
		case "with_audio", "sound", "generate_audio":
			b := anyBool(v)
			in.WithAudio = &b
		default:
			return in, fmt.Errorf("不认识的参数 %q;支持 aspect_ratio / resolution / image_size / quality / reasoning / duration / with_audio", k)
		}
	}
	if in.Duration == "" && legacyDurationSec > 0 {
		in.Duration = strconv.Itoa(legacyDurationSec)
	}
	return in, nil
}

// normalizeAspect 档位不在选项里时按最接近的比例吸附(OpenAI 入口的 size 只有常见比例)。
func normalizeAspect(v string, def mediaModelSchema) (string, error) {
	opts := def.Params["aspect_ratio"]
	if len(opts) == 0 {
		if v != "" {
			return "", fmt.Errorf("模型不支持 aspect_ratio")
		}
		return "", nil
	}
	defAR := defString(def, "aspect_ratio")
	if v == "" {
		return defAR, nil
	}
	for _, o := range opts {
		if o == v {
			return v, nil
		}
	}
	if v == "auto" || v == "adaptive" {
		return defAR, nil
	}
	best, diff := "", math.Inf(1)
	tw, th, ok := splitRatio(v)
	if !ok {
		return defAR, nil
	}
	for _, o := range opts {
		ow, oh, ok := splitRatio(o)
		if !ok {
			continue
		}
		if d := math.Abs(math.Log(tw/th) - math.Log(ow/oh)); d < diff {
			best, diff = o, d
		}
	}
	if best == "" {
		return defAR, nil
	}
	return best, nil
}

func normalizeResolution(v string, def mediaModelSchema) (string, error) {
	opts := def.Params["resolution"]
	if len(opts) == 0 {
		if v != "" {
			return "", fmt.Errorf("模型不支持 resolution")
		}
		return "", nil
	}
	defRes := defString(def, "resolution")
	if v == "" {
		return defRes, nil
	}
	for _, o := range opts {
		if strings.EqualFold(o, v) {
			return o, nil
		}
	}
	target, ok := resolutionValue(v)
	if !ok {
		return defRes, nil
	}
	best, diff := defRes, math.Inf(1)
	for _, o := range opts {
		ov, ok := resolutionValue(o)
		if !ok {
			continue
		}
		if d := math.Abs(ov - target); d < diff {
			best, diff = o, d
		}
	}
	return best, nil
}

func normalizeStrict(label, v, key string, def mediaModelSchema) (string, error) {
	opts := def.Params[key]
	if len(opts) == 0 {
		if v != "" {
			return "", fmt.Errorf("模型不支持 %s", label)
		}
		return "", nil
	}
	if v == "" {
		return defString(def, key), nil
	}
	for _, o := range opts {
		if o == v {
			return v, nil
		}
	}
	return "", fmt.Errorf("%s=%q 不在该模型的档位里(%s)", label, v, strings.Join(opts, " / "))
}

func normalizeDuration(v string, def mediaModelSchema) (string, error) {
	opts := def.Params["duration"]
	if len(opts) == 0 {
		if v != "" {
			return "", fmt.Errorf("模型不支持 duration")
		}
		return "", nil
	}
	defDur := defString(def, "duration")
	if v == "" {
		return defDur, nil
	}
	n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(v), "s"))
	if err != nil {
		return "", fmt.Errorf("duration 要写成 5 或 5s,收到 %q", v)
	}
	for _, o := range opts {
		if on, e := strconv.Atoi(strings.TrimSuffix(o, "s")); e == nil && on == n {
			return o, nil
		}
	}
	return "", fmt.Errorf("duration=%ds 不在该模型的档位里(%s)", n, strings.Join(opts, " / "))
}

func buildImageParams(family, ar, res, quality, reasoning string, explicit any) (map[string]any, error) {
	// 显式像素串/对象:高级调用方可以绕开档位表直接给像素
	if explicit != nil {
		w, h, ok := explicitDims(explicit)
		if !ok {
			return nil, fmt.Errorf("image_size 只接受档位(1K/2K/4K)、像素串(1088x608)或 {width,height}")
		}
		pixel := fmt.Sprintf("%dx%d", w, h)
		switch family {
		case "seedream-pixels-45", "seedream-pixels-50":
			return map[string]any{"watermark": false, "image_size": pixel}, nil
		case "gpt-image", "gpt-image-reasoning":
			out := map[string]any{"quality": quality, "image_size": pixel}
			if family == "gpt-image-reasoning" {
				out["reasoning_effort"] = reasoning
			}
			return out, nil
		case "minimax-image":
			return map[string]any{"image_size": map[string]any{"width": w, "height": h}, "output_format": "jpeg"}, nil
		default:
			return nil, fmt.Errorf("该模型只接受档位 %s,不接受像素尺寸", res)
		}
	}

	switch family {
	case "nano-banana":
		return map[string]any{"aspect_ratio": ar, "image_size": res}, nil
	case "nano-banana-jpeg": // nano-banana-2-1 上游默认要 jpeg
		return map[string]any{"aspect_ratio": ar, "image_size": res, "output_format": "jpeg"}, nil
	case "seedream-pixels-45":
		p, err := pixelOf(mediaPixelTables.Seed45, res, ar)
		if err != nil {
			return nil, err
		}
		return map[string]any{"watermark": false, "image_size": p}, nil
	case "seedream-pixels-50":
		p, err := pixelOf(mediaPixelTables.Seed50, res, ar)
		if err != nil {
			return nil, err
		}
		return map[string]any{"watermark": false, "image_size": p}, nil
	case "gpt-image", "gpt-image-reasoning":
		p, err := pixelOf(mediaPixelTables.GPT, res, ar)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"quality": quality, "image_size": p}
		if family == "gpt-image-reasoning" {
			out["reasoning_effort"] = reasoning
		}
		return out, nil
	case "minimax-image":
		byRes, ok := mediaPixelTables.Mini[res]
		if !ok {
			return nil, fmt.Errorf("minimax 图像没有 %s 档", res)
		}
		wh, ok := byRes[ar]
		if !ok {
			return nil, fmt.Errorf("minimax 图像没有 %s 比例", ar)
		}
		return map[string]any{
			"image_size":    map[string]any{"width": wh[0], "height": wh[1]},
			"output_format": "jpeg",
		}, nil
	}
	return nil, fmt.Errorf("未知的图像参数族 %q", family)
}

func buildVideoParams(family, ar, res, dur string, withAudio *bool) (map[string]any, error) {
	sec, err := strconv.Atoi(strings.TrimSuffix(dur, "s"))
	if err != nil || sec <= 0 {
		return nil, fmt.Errorf("视频模型需要 duration(秒),收到 %q", dur)
	}
	audio := false
	if withAudio != nil {
		audio = *withAudio
	}
	switch family {
	case "kling-2-6":
		return map[string]any{"duration": sec, "aspect_ratio": ar, "sound": audio}, nil
	case "kling-3": // kling-3-pro 要字符串时长 + on/off
		sound := "off"
		if audio {
			sound = "on"
		}
		return map[string]any{"duration": strconv.Itoa(sec), "aspect_ratio": ar, "sound": sound}, nil
	case "kling-4":
		return map[string]any{"duration": sec, "resolution": res, "aspect_ratio": ar}, nil
	case "kling-o3":
		return map[string]any{"duration": sec, "aspect_ratio": ar, "generate_audio": audio}, nil
	case "hailuo":
		return map[string]any{"duration": sec, "resolution": res}, nil
	case "minimax-h3":
		return map[string]any{"duration": sec, "resolution": res, "aspect_ratio": ar}, nil
	case "minimax-h3-balanced":
		return map[string]any{"duration": sec, "resolution": res, "aspect_ratio": ar, "prompt_expansion_mode": "balanced"}, nil
	case "minimax-sol":
		return map[string]any{"mode": "text-to-video", "duration": sec, "resolution": res, "aspect_ratio": ar, "performance_mode": "quality"}, nil
	case "wan-3":
		if withAudio == nil {
			audio = true
		}
		return map[string]any{"duration": sec, "resolution": res, "aspect_ratio": ar, "generate_audio": audio}, nil
	case "gemini-omni-1-2":
		return map[string]any{"duration": sec, "resolution": res, "aspect_ratio": ar}, nil
	case "gemini-omni":
		return map[string]any{"duration": sec, "aspect_ratio": ar}, nil
	case "generic-video":
		return map[string]any{"duration": sec, "resolution": res, "aspect_ratio": ar}, nil
	case "seedance-1-5": // seedance-1.5 的比例键叫 ratio
		return map[string]any{"duration": sec, "ratio": ar, "resolution": res}, nil
	}
	return nil, fmt.Errorf("未知的视频参数族 %q", family)
}

// ---------------------------------------------------------------- 小工具

func defString(def mediaModelSchema, key string) string {
	if v, ok := def.Defaults[key].(string); ok {
		return v
	}
	if opts := def.Params[key]; len(opts) > 0 {
		return opts[0]
	}
	return ""
}

func anyString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	}
	return ""
}

func anyInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), x == math.Trunc(x)
	case int:
		return x, true
	case string:
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(x), "s"))
		return n, err == nil
	}
	return 0, false
}

func anyBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "on" || x == "true" || x == "1"
	case float64:
		return x != 0
	}
	return false
}

func splitRatio(s string) (float64, float64, bool) {
	a, b, ok := strings.Cut(s, ":")
	if !ok {
		return 0, 0, false
	}
	x, err1 := strconv.ParseFloat(a, 64)
	y, err2 := strconv.ParseFloat(b, 64)
	return x, y, err1 == nil && err2 == nil && x > 0 && y > 0
}

func resolutionValue(s string) (float64, bool) {
	t := strings.ToUpper(strings.TrimSpace(s))
	mult := 1.0
	if strings.HasSuffix(t, "K") {
		mult = 1000
		t = strings.TrimSuffix(t, "K")
	} else if strings.HasSuffix(t, "P") {
		t = strings.TrimSuffix(t, "P")
	}
	n, err := strconv.ParseFloat(t, 64)
	return n * mult, err == nil
}

func pixelOf(table map[string]map[string]string, res, ar string) (string, error) {
	byRes, ok := table[res]
	if !ok {
		return "", fmt.Errorf("没有 %s 档的像素表", res)
	}
	p, ok := byRes[ar]
	if !ok {
		return "", fmt.Errorf("没有 %s 比例的像素档", ar)
	}
	return p, nil
}

func explicitDims(v any) (int, int, bool) {
	switch x := v.(type) {
	case string:
		a, b, ok := strings.Cut(strings.ToLower(x), "x")
		if !ok {
			return 0, 0, false
		}
		w, err1 := strconv.Atoi(strings.TrimSpace(a))
		h, err2 := strconv.Atoi(strings.TrimSpace(b))
		return w, h, err1 == nil && err2 == nil && w > 0 && h > 0
	case map[string]any:
		w, _ := anyInt(x["width"])
		h, _ := anyInt(x["height"])
		return w, h, w > 0 && h > 0
	}
	return 0, 0, false
}

// image 字段（URL / data URI / 裸 base64）+ 多图保序 + edit 变体 + 4MB 上限的回归。
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// tinyPNG 生成一张 8x8 的合法 PNG，用作三种载体的源字节。
func tinyPNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("生成测试 PNG 失败: %v", err)
	}
	return buf.Bytes()
}

func TestImageRefsUnmarshal(t *testing.T) {
	cases := []struct {
		in   string
		want []string
		bad  bool
	}{
		{`"https://a/b.png"`, []string{"https://a/b.png"}, false},
		{`["a","b","c"]`, []string{"a", "b", "c"}, false},
		{`[]`, []string{}, false},
		{`null`, nil, false},
		{`123`, nil, true},
	}
	for _, c := range cases {
		var r imageRefs
		err := json.Unmarshal([]byte(c.in), &r)
		if c.bad {
			if err == nil {
				t.Fatalf("%s 应报错", c.in)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s 解析失败: %v", c.in, err)
		}
		if len(r) != len(c.want) {
			t.Fatalf("%s 得到 %v,想要 %v", c.in, r, c.want)
		}
		for i := range c.want {
			if r[i] != c.want[i] {
				t.Fatalf("%s 第 %d 项是 %q,想要 %q", c.in, i, r[i], c.want[i])
			}
		}
	}
}

func TestNativeBodyImageVariant(t *testing.T) {
	pngBytes := tinyPNG(t, color.RGBA{255, 0, 0, 255})

	// 无图:仍是 t2i,且不带 image 键
	var plain map[string]any
	_ = json.Unmarshal(openAIImageRequest{Model: "fish-seedream-5-0", Prompt: "cat"}.nativeBody(0), &plain)
	if plain["variant"] != "t2i" {
		t.Fatalf("无图应走 t2i,得到 %v", plain["variant"])
	}
	if _, ok := plain["image"]; ok {
		t.Fatalf("无图不应带 image 键: %v", plain)
	}

	// 有图:edit + 数组保序、单元素不压平
	single := openAIImageRequest{Model: "fish-seedream-5-0", Prompt: "cat", Image: imageRefs{"https://a/b.png"}}
	var one map[string]any
	_ = json.Unmarshal(single.nativeBody(0), &one)
	if one["variant"] != "edit" {
		t.Fatalf("有图应走 edit,得到 %v", one["variant"])
	}
	arr, ok := one["image"].([]any)
	if !ok || len(arr) != 1 {
		t.Fatalf("单元素数组不能被压平: %#v", one["image"])
	}

	_ = pngBytes
}

func TestDecodeRefCarrier(t *testing.T) {
	data := tinyPNG(t, color.RGBA{0, 0, 255, 255})
	b64 := base64.StdEncoding.EncodeToString(data)

	for tag, carrier := range map[string]string{
		"dataURI": "data:image/png;base64," + b64,
		"bareB64": b64,
	} {
		got, typ, err := decodeRefCarrier(t.Context(), carrier)
		if err != nil {
			t.Fatalf("%s 解码失败: %v", tag, err)
		}
		if typ != "image/png" || !bytes.Equal(got, data) {
			t.Fatalf("%s 解码结果不对: type=%s len=%d", tag, typ, len(got))
		}
	}

	// 非图片、空串都要明确拒绝
	notImage := base64.StdEncoding.EncodeToString([]byte("hello, world"))
	for tag, carrier := range map[string]string{"文本": notImage, "空串": "  "} {
		if _, _, err := decodeRefCarrier(t.Context(), carrier); err == nil {
			t.Fatalf("%s 应被拒绝", tag)
		}
	}
}

// TestImageRefsEndToEnd 走 /api/web/media 全链路：两张图（data URI + 裸 b64）
// → 上传两次 → 计价/下单体里 refImages 保序、role=ref、变体 edit。
func TestImageRefsEndToEnd(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("FISH_WEB_TOKEN", "")
	newGroupOwnersForTest(t)

	oldAllow := cloneAllowPrivate
	cloneAllowPrivate = true
	t.Cleanup(func() { cloneAllowPrivate = oldAllow })

	var mu sync.Mutex
	var uploads []string
	var priceBody, genBody map[string]any

	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/task/upload-url":
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			mu.Lock()
			uploads = append(uploads, fmt.Sprint(in["content_type"]))
			n := len(uploads)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object_key": fmt.Sprintf("media_gen_ref/t/%d.png", n),
				"upload_url": fmt.Sprintf("%s/put/%d", fakeURL(r), n),
				"method":     "PUT",
				"headers":    map[string]string{"x-amz-content-sha256": "UNSIGNED-PAYLOAD"},
			})
		case strings.HasPrefix(r.URL.Path, "/put/"):
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/tools/image-video/price":
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			mu.Lock()
			priceBody = in
			mu.Unlock()
			_, _ = w.Write([]byte(`{"credits":7,"perItemCredits":7,"pricingVersion":"pv-1"}`))
		case r.URL.Path == "/tools/image-video/generate":
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			mu.Lock()
			genBody = in
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":"grp-1","results":[{"id":"r1","status":"pending"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()

	oldUpstream, oldStore := upstream, store
	upstream = fake.URL
	store = NewAccountStore()
	store.Accounts = []*Account{{Name: "a", Token: "tok-a", Status: "ok"}}
	t.Cleanup(func() { upstream, store = oldUpstream, oldStore })

	pngBytes := tinyPNG(t, color.RGBA{0, 255, 0, 255})
	b64 := base64.StdEncoding.EncodeToString(pngBytes)
	body, _ := json.Marshal(map[string]any{
		"model": "seedream-5-0", "prompt": "把背景改成蓝色", "wait": 0,
		"params": map[string]any{"image_size": "2560x1440"},
		"image":  []string{"data:image/png;base64," + b64, b64},
	})
	rec := httptest.NewRecorder()
	handleWebMediaGenerate(rec, httptest.NewRequest(http.MethodPost, "/api/web/media", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200,得到 %d: %s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(uploads) != 2 || uploads[0] != "image/png" || uploads[1] != "image/png" {
		t.Fatalf("应上传两张 image/png,得到 %v", uploads)
	}
	for tag, b := range map[string]map[string]any{"price": priceBody, "generate": genBody} {
		if b["variantKey"] != "edit" {
			t.Fatalf("%s 的变体应是 edit,得到 %v", tag, b["variantKey"])
		}
		// params.reference_assets 是 Gemini 系 edit 的硬要求（抓包 2026-12-01）
		pp, _ := b["params"].(map[string]any)
		assets, ok := pp["reference_assets"].([]any)
		if !ok || len(assets) != 2 {
			t.Fatalf("%s 的 params.reference_assets 应有两项,得到 %#v", tag, pp["reference_assets"])
		}
		for i, raw := range assets {
			a := raw.(map[string]any)
			if a["type"] != "image" {
				t.Fatalf("%s 第 %d 项 type 应是 image: %#v", tag, i, a)
			}
			if want := fmt.Sprintf("media_gen_ref/t/%d.png", i+1); a["objectKey"] != want {
				t.Fatalf("%s 第 %d 项 objectKey=%v,想要 %s（保序）", tag, i, a["objectKey"], want)
			}
		}
		refs, ok := b["refImages"].([]any)
		if !ok || len(refs) != 2 {
			t.Fatalf("%s 应带两张 refImages,得到 %#v", tag, b["refImages"])
		}
		for i, raw := range refs {
			ref := raw.(map[string]any)
			if ref["role"] != "ref" || ref["id"] == "" {
				t.Fatalf("%s 第 %d 张缺 role/id: %#v", tag, i, ref)
			}
			want := fmt.Sprintf("media_gen_ref/t/%d.png", i+1)
			if ref["objectKey"] != want {
				t.Fatalf("%s 第 %d 张 objectKey=%v,想要 %s（保序）", tag, i, ref["objectKey"], want)
			}
		}
	}
}

// fakeURL 从请求里拼回假上游自己的地址（httptest 的 URL 在闭包里引用不到自己）。
func fakeURL(r *http.Request) string { return "http://" + r.Host }

func TestOpenAIImageMaskRejected(t *testing.T) {
	body := `{"model":"fish-seedream-5-0","prompt":"x","mask":"data:image/png;base64,AAA"}`
	rec := httptest.NewRecorder()
	handleOpenAIImages(rec, httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("带 mask 应 400,得到 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "mask unsupported") {
		t.Fatalf("错误里应说清 mask 不支持: %s", rec.Body.String())
	}
}

// TestLoggedRejectsOversizeBody 盯住 4MB 回 400「不是合法 JSON」那条老路:
// 现在必须回 413,且文案说清是体积超限。
func TestLoggedRejectsOversizeBody(t *testing.T) {
	t.Setenv("MAX_REQUEST_BODY_MB", "1")
	called := false
	h := logged("media", func(w http.ResponseWriter, r *http.Request) { called = true })

	big := `{"prompt":"` + strings.Repeat("A", 1<<20) + `"}`
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(big)))

	if called {
		t.Fatal("超限请求不应进入 handler")
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("应 413,得到 %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "不是合法 JSON") {
		t.Fatalf("不能再把超限误报成 JSON 解析失败: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "MAX_REQUEST_BODY_MB") {
		t.Fatalf("文案里应给出上限开关: %s", rec.Body.String())
	}
}

// TestLoggedAcceptsBodyAboveOld4MB 确认 4–64MB 的请求现在能进 handler。
func TestLoggedAcceptsBodyAboveOld4MB(t *testing.T) {
	var got int
	h := logged("media", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		got = len(fmt.Sprint(in["prompt"]))
	})
	body := `{"prompt":"` + strings.Repeat("A", 5<<20) + `"}`
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(body)))
	if rec.Code != http.StatusOK || got != 5<<20 {
		t.Fatalf("5MB 的请求应能进 handler,得到 %d / %d 字节", rec.Code, got)
	}
}

// /api/tts 免费通道的回归:没配 API key 时用账号网页 token 直调官方 /v1/tts 的 -free 档,
// 成功不扣任何积分;直连失败(网页 token 被官方 API 拒等)兜底回退网页 /task。
package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newAPITTSStore(t *testing.T) {
	t.Helper()
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("FISH_API_KEY", "")
	t.Setenv("FISH_WEB_TOKEN", "")
	oldUpstream, oldStore := upstream, store
	store = NewAccountStore()
	store.Accounts = []*Account{{Name: "a", Token: "web-tok-a", Status: "ok"}}
	t.Cleanup(func() { upstream, store = oldUpstream, oldStore })
}

// 没带 API key + model=s3-pro-free:用账号网页 token 调 /v1/tts,不碰 API key,响应头标明 api-free。
func TestAPIKeyTTSFreeModelUsesWebToken(t *testing.T) {
	newAPITTSStore(t)
	var mu sync.Mutex
	var auth, model, body string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tts" {
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		auth, model, body = r.Header.Get("Authorization"), r.Header.Get("model"), string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("FAKEAUDIO"))
	}))
	defer fake.Close()
	upstream = fake.URL
	// 官方免费档不花套餐 credits,套餐余额用完(CreditOut)的号也应能用来调它。
	zero := 0.0
	store.Accounts[0].CreditOut = &zero

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/tts", strings.NewReader(`{"text":"hello","model":"s3-pro-free","voice_id":"v1","format":"mp3"}`))
	handleAPIKeyTTS(rec, req)

	if rec.Code != 200 || rec.Body.String() != "FAKEAUDIO" {
		t.Fatalf("应 200 回音频,得到 %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Fish-Channel"); got != "api-free" {
		t.Fatalf("X-Fish-Channel 应为 api-free,得到 %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if auth != "Bearer web-tok-a" {
		t.Fatalf("/v1/tts 应以账号网页 token 鉴权,得到 %q", auth)
	}
	if model != "s3-pro-free" {
		t.Fatalf("model 头应为 s3-pro-free,得到 %q", model)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatalf("发给 /v1/tts 的 body 不是 JSON: %v (%s)", err, body)
	}
	if sent["text"] != "hello" || sent["reference_id"] != "v1" {
		t.Fatalf("body 应含 text 与 reference_id,得到 %v", sent)
	}
}

// 免费直连失败(例如上游不再接受网页 token 调 /v1/tts):兜底回退网页 /task 的同名 backend。
func TestAPIKeyTTSFreeModelFallsBackToWebTask(t *testing.T) {
	newAPITTSStore(t)
	oldRC := recaptchaTokenFn
	recaptchaTokenFn = func(*WebCred, bool) (string, error) { return "rc-test", nil }
	t.Cleanup(func() { recaptchaTokenFn = oldRC })

	var mu sync.Mutex
	var taskBody map[string]any
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/tts":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"This endpoint requires a Fish Audio API key."}`))
		case "/task":
			b, _ := io.ReadAll(r.Body)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			mu.Lock()
			taskBody = m
			mu.Unlock()
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Header().Set("task-id", "task-fallback-1")
			_, _ = w.Write([]byte("WEBFALLBACK"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	upstream = fake.URL

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/tts", strings.NewReader(`{"text":"hello","model":"s2.1-pro-free","format":"mp3"}`))
	handleAPIKeyTTS(rec, req)

	if rec.Code != 200 || rec.Body.String() != "WEBFALLBACK" {
		t.Fatalf("回退应 200 回网页音频,得到 %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Fish-Channel"); got != "web-task-fallback" {
		t.Fatalf("X-Fish-Channel 应为 web-task-fallback,得到 %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if taskBody == nil {
		t.Fatal("回退没有打到 /task")
	}
	if taskBody["backend"] != "s2.1-pro" || taskBody["type"] != "tts" {
		t.Fatalf("回退 backend 应为 s2.1-pro,得到 %v", taskBody)
	}
	if taskBody["recaptcha"] != "rc-test" {
		t.Fatalf("回退应带 reCAPTCHA token,得到 %v", taskBody["recaptcha"])
	}
}

// 没带 API key 又不是 -free 档:仍是 401,且不发上游请求。
func TestAPIKeyTTSWithoutKeyPaidModelRejects(t *testing.T) {
	newAPITTSStore(t)
	called := false
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	defer fake.Close()
	upstream = fake.URL

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/tts", strings.NewReader(`{"text":"hi","model":"s2.1-pro"}`))
	handleAPIKeyTTS(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("缺 API key 的付费模型应 401,得到 %d: %s", rec.Code, rec.Body.String())
	}
	if called {
		t.Fatal("缺 API key 时不应请求上游")
	}
}

// 带了 API key 时行为不变:走 API key 通道,不再用网页 token,也不打 api-free 标记。
func TestAPIKeyTTSWithKeyStillUsesAPIKey(t *testing.T) {
	newAPITTSStore(t)
	var auth string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("APIKEYAUDIO"))
	}))
	defer fake.Close()
	upstream = fake.URL

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/tts", strings.NewReader(`{"text":"hi","model":"s3-pro-free"}`))
	req.Header.Set("X-Fish-Key", "sk-test-key")
	handleAPIKeyTTS(rec, req)
	if rec.Code != 200 || rec.Body.String() != "APIKEYAUDIO" {
		t.Fatalf("带 API key 应走 key 通道,得到 %d %q", rec.Code, rec.Body.String())
	}
	if auth != "Bearer sk-test-key" {
		t.Fatalf("应使用 X-Fish-Key,得到 %q", auth)
	}
	if rec.Header().Get("X-Fish-Channel") != "" {
		t.Fatalf("API key 通道不应打 X-Fish-Channel,得到 %q", rec.Header().Get("X-Fish-Channel"))
	}
}

// 模型清单:网页 /api/models 与 OpenAI /v1/models 都要露出 s3-pro;s3-pro-free 在 /api/models。
func TestModelsExposeS3Pro(t *testing.T) {
	rec := httptest.NewRecorder()
	handleModels(rec, httptest.NewRequest(http.MethodGet, "/api/models", nil))
	var body struct {
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, m := range body.Models {
		got[m.ID] = true
	}
	for _, id := range []string{"s3-pro", "s3-pro-free", "s2.1-pro-free", "drama-3"} {
		if !got[id] {
			t.Errorf("/api/models 缺少 %s,实际 %v", id, got)
		}
	}

	rec2 := httptest.NewRecorder()
	handleOpenAIModels(rec2, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var oai struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &oai); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range oai.Data {
		if m.ID == "s3-pro" {
			found = true
		}
	}
	if !found {
		t.Fatalf("/v1/models 应包含 s3-pro,实际 %s", rec2.Body.String())
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestCloneVoiceFromAudioURL 覆盖:下载 → 上传 → 预检 → 建 public/fast 声音 → 缓存命中。
func TestCloneVoiceFromAudioURL(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	resetCloneCacheForTest()
	oldAllow := cloneAllowPrivate
	cloneAllowPrivate = true
	t.Cleanup(func() { cloneAllowPrivate = oldAllow; resetCloneCacheForTest() })

	audioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("fake-audio-bytes"))
	}))
	defer audioSrv.Close()

	var mu sync.Mutex
	creates := 0
	var form map[string]string
	var coverLen int
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/model/web/upload-url":
			_, _ = w.Write([]byte(`{"object_key":"model-web-uploads/test/voice.mp3","upload_url":"` + "http://" + r.Host + `/put/voice.mp3","method":"PUT"}`))
		case strings.HasPrefix(r.URL.Path, "/put/"):
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/model/web/preflight":
			_, _ = w.Write([]byte(`{"_id":"pf1","state":"awaiting_verification","verification_required":false,"audios":[{"quality_passed":true,"quality_reason":""}]}`))
		case r.URL.Path == "/model/web/preflight/create":
			_ = r.ParseMultipartForm(8 << 20)
			mu.Lock()
			creates++
			form = map[string]string{
				"visibility":           r.FormValue("visibility"),
				"train_mode":           r.FormValue("train_mode"),
				"confirm_voice_rights": r.FormValue("confirm_voice_rights"),
				"generate_sample":      r.FormValue("generate_sample"),
				"preflight_id":         r.FormValue("preflight_id"),
			}
			if fh, _, err := r.FormFile("cover_image"); err == nil {
				b, _ := io.ReadAll(fh)
				coverLen = len(b)
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`{"_id":"m1","state":"trained","visibility":"public","train_mode":"fast"}`))
		case r.URL.Path == "/model/m1":
			_, _ = w.Write([]byte(`{"_id":"m1","state":"trained","visibility":"public"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()

	oldUpstream := upstream
	upstream = fake.URL
	t.Cleanup(func() { upstream = oldUpstream })

	cred := &WebCred{Token: "tok"}
	id, err := voiceFromAudioURL(context.Background(), cred, audioSrv.URL+"/voice.mp3")
	if err != nil {
		t.Fatalf("克隆应成功,得到 %v", err)
	}
	if id != "m1" {
		t.Fatalf("应返回上游 model id m1,得到 %q", id)
	}
	mu.Lock()
	if creates != 1 {
		t.Fatalf("应创建 1 次声音,得到 %d", creates)
	}
	if form["visibility"] != "public" || form["train_mode"] != "fast" {
		t.Fatalf("创建表单应为 public/fast,得到 %#v", form)
	}
	if form["confirm_voice_rights"] != "true" || form["generate_sample"] != "true" {
		t.Fatalf("创建表单应带授权与 sample,得到 %#v", form)
	}
	if form["preflight_id"] != "pf1" {
		t.Fatalf("preflight_id 应透传,得到 %q", form["preflight_id"])
	}
	if coverLen == 0 {
		t.Fatalf("public 声音必须带 cover_image")
	}
	mu.Unlock()

	// 第二次同 URL:命中缓存,不再建声音。
	id2, err := voiceFromAudioURL(context.Background(), cred, audioSrv.URL+"/voice.mp3")
	if err != nil || id2 != "m1" {
		t.Fatalf("缓存命中应返回 m1,得到 %q / %v", id2, err)
	}
	mu.Lock()
	if creates != 1 {
		t.Fatalf("缓存命中不应重复创建,得到 %d 次", creates)
	}
	mu.Unlock()
}

// TestCloneVoiceRequiresConsent 缺 consent 必须在本地拒绝,不碰上游。
func TestCloneVoiceRequiresConsent(t *testing.T) {
	resetCloneCacheForTest()
	oldStrict := cloneRequireConsent
	cloneRequireConsent = true
	t.Cleanup(func() { cloneRequireConsent = oldStrict; resetCloneCacheForTest() })
	cred := &WebCred{Token: "tok"}
	r := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
	_, err := cloneVoiceForRequest(context.Background(), r, cred, "https://example.com/a.mp3", false)
	if !errors.Is(err, errCloneConsent) {
		t.Fatalf("应返回 errCloneConsent,得到 %v", err)
	}
}

// TestCloneVoiceRejectsPrivateURL 私网/回环地址必须被 SSRF 防护挡掉。
func TestCloneVoiceRejectsPrivateURL(t *testing.T) {
	resetCloneCacheForTest()
	oldAllow := cloneAllowPrivate
	cloneAllowPrivate = false
	t.Cleanup(func() { cloneAllowPrivate = oldAllow; resetCloneCacheForTest() })

	for _, u := range []string{
		"http://127.0.0.1:9/a.mp3",
		"http://localhost:9/a.mp3",
		"http://10.0.0.1/a.mp3",
		"http://192.168.1.1/a.mp3",
		"file:///etc/passwd",
	} {
		_, err := voiceFromAudioURL(context.Background(), &WebCred{Token: "tok"}, u)
		if err == nil {
			t.Fatalf("%s 应被拒绝", u)
		}
	}
}

// TestCloneVoiceQualityFailure 预检不通过时不能建声音。
func TestCloneVoiceQualityFailure(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	resetCloneCacheForTest()
	oldAllow := cloneAllowPrivate
	cloneAllowPrivate = true
	t.Cleanup(func() { cloneAllowPrivate = oldAllow; resetCloneCacheForTest() })

	audioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("bad"))
	}))
	defer audioSrv.Close()

	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/model/web/upload-url":
			_, _ = w.Write([]byte(`{"object_key":"k","upload_url":"http://` + r.Host + `/put","method":"PUT"}`))
		case "/put":
			w.WriteHeader(http.StatusOK)
		case "/model/web/preflight":
			_, _ = w.Write([]byte(`{"_id":"pf1","verification_required":false,"audios":[{"quality_passed":false,"quality_reason":"too short"}]}`))
		case "/model/web/preflight/create":
			t.Errorf("质量不通过时不应创建声音")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer fake.Close()

	oldUpstream := upstream
	upstream = fake.URL
	t.Cleanup(func() { upstream = oldUpstream })

	_, err := voiceFromAudioURL(context.Background(), &WebCred{Token: "tok"}, audioSrv.URL+"/a.mp3")
	if !errors.Is(err, errCloneQuality) {
		t.Fatalf("应返回 errCloneQuality,得到 %v", err)
	}
}

// TestCloneVoiceVerificationRequired 上游要求人工验证时必须停下。
func TestCloneVoiceVerificationRequired(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	resetCloneCacheForTest()
	oldAllow := cloneAllowPrivate
	cloneAllowPrivate = true
	t.Cleanup(func() { cloneAllowPrivate = oldAllow; resetCloneCacheForTest() })

	audioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("audio"))
	}))
	defer audioSrv.Close()

	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/model/web/upload-url":
			_, _ = w.Write([]byte(`{"object_key":"k","upload_url":"http://` + r.Host + `/put","method":"PUT"}`))
		case "/put":
			w.WriteHeader(http.StatusOK)
		case "/model/web/preflight":
			_, _ = w.Write([]byte(`{"_id":"pf1","verification_required":true,"audios":[{"quality_passed":true}]}`))
		case "/model/web/preflight/create":
			t.Errorf("需要验证时不应创建声音")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer fake.Close()

	oldUpstream := upstream
	upstream = fake.URL
	t.Cleanup(func() { upstream = oldUpstream })

	_, err := voiceFromAudioURL(context.Background(), &WebCred{Token: "tok"}, audioSrv.URL+"/a.mp3")
	if !errors.Is(err, errCloneVerification) {
		t.Fatalf("应返回 errCloneVerification,得到 %v", err)
	}
}

// TestPrepareCloneVoiceConsent400 入口层缺 consent 必须直接 400。
func TestPrepareCloneVoiceConsent400(t *testing.T) {
	oldStrict := cloneRequireConsent
	cloneRequireConsent = true
	t.Cleanup(func() { cloneRequireConsent = oldStrict })
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
	in := webDefaults()
	in.AudioURL = "https://example.com/a.mp3"
	if prepareCloneVoice(rec, r, &in) {
		t.Fatal("缺 consent 不应继续")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("应回 400,得到 %d: %s", rec.Code, rec.Body.String())
	}
}

// TestSpeechAudioURLSynchronous 覆盖同步入口全链路：audio_url → 公开克隆 → /task → 音频字节。
func TestSpeechAudioURLSynchronous(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("FISH_WEB_TOKEN", "tok-e2e")
	resetCloneCacheForTest()
	ttsCache.clear()
	oldAllow := cloneAllowPrivate
	oldStrict := cloneRequireConsent
	cloneAllowPrivate = true
	cloneRequireConsent = false
	t.Cleanup(func() {
		cloneAllowPrivate = oldAllow
		cloneRequireConsent = oldStrict
		resetCloneCacheForTest()
		ttsCache.clear()
	})

	audioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("fake-audio"))
	}))
	defer audioSrv.Close()

	var mu sync.Mutex
	var taskModel string
	creates := 0
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/model/web/upload-url":
			_, _ = w.Write([]byte(`{"object_key":"k","upload_url":"http://` + r.Host + `/put","method":"PUT"}`))
		case r.URL.Path == "/put":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/model/web/preflight":
			_, _ = w.Write([]byte(`{"_id":"pf1","verification_required":false,"audios":[{"quality_passed":true}]}`))
		case r.URL.Path == "/model/web/preflight/create":
			_ = r.ParseMultipartForm(8 << 20)
			mu.Lock()
			creates++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"_id":"m1","state":"trained","visibility":"public"}`))
		case r.URL.Path == "/model/m1":
			_, _ = w.Write([]byte(`{"_id":"m1","state":"trained"}`))
		case r.URL.Path == "/task":
			b, _ := io.ReadAll(r.Body)
			var body struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(b, &body)
			mu.Lock()
			taskModel = body.Model
			mu.Unlock()
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("AUDIO-BYTES"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()

	oldUpstream, oldStore, oldRe := upstream, store, recaptchaTokenFn
	upstream = fake.URL
	store = NewAccountStore()
	recaptchaTokenFn = func(*WebCred, bool) (string, error) { return "test-token", nil }
	t.Cleanup(func() { upstream, store, recaptchaTokenFn = oldUpstream, oldStore, oldRe })

	body := fmt.Sprintf(`{"model":"s2.1-pro","input":"同步克隆测试","audio_url":%q,"consent":true,"response_format":"mp3"}`, audioSrv.URL+"/v.mp3")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	handleOpenAISpeech(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("同步接口应 200,得到 %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "AUDIO-BYTES" {
		t.Fatalf("应回上游音频,得到 %q", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "audio/") {
		t.Fatalf("Content-Type 应为 audio/*,得到 %q", ct)
	}
	if got := rec.Header().Get("X-Clone-Voice-Id"); got != "m1" {
		t.Fatalf("响应头应暴露克隆 voice id m1,得到 %q", got)
	}
	mu.Lock()
	if creates != 1 {
		t.Fatalf("应建 1 次声音,得到 %d", creates)
	}
	if taskModel != "m1" {
		t.Fatalf("TTS 应使用克隆出的 voice_id m1,得到 %q", taskModel)
	}
	mu.Unlock()

	// 兼容只暴露 voice 的客户端：clone:<url>，同一 URL 应命中克隆缓存。
	body2 := fmt.Sprintf(`{"model":"s2.1-pro","input":"同步克隆测试2","voice":%q,"response_format":"mp3"}`, "clone:"+audioSrv.URL+"/v.mp3")
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(body2))
	req2.Header.Set("Content-Type", "application/json")
	handleOpenAISpeech(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("voice=clone:<url> 应 200,得到 %d: %s", rec2.Code, rec2.Body.String())
	}
	if rec2.Body.String() != "AUDIO-BYTES" {
		t.Fatalf("voice=clone:<url> 应回音频,得到 %q", rec2.Body.String())
	}
	if got := rec2.Header().Get("X-Clone-Voice-Id"); got != "m1" {
		t.Fatalf("voice=clone 响应头应暴露 m1,得到 %q", got)
	}
	mu.Lock()
	if creates != 1 {
		t.Fatalf("同 URL 的 voice=clone 不应重复建声,得到 %d", creates)
	}
	mu.Unlock()

	// 默认（cloneRequireConsent=false）裸 URL 也允许，仍需命中同一缓存。
	body3 := fmt.Sprintf(`{"model":"s2.1-pro","input":"同步克隆测试3","voice":%q,"response_format":"mp3"}`, audioSrv.URL+"/v.mp3")
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(body3))
	req3.Header.Set("Content-Type", "application/json")
	handleOpenAISpeech(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("裸 voice URL 默认应 200,得到 %d: %s", rec3.Code, rec3.Body.String())
	}
	if rec3.Body.String() != "AUDIO-BYTES" {
		t.Fatalf("裸 voice URL 应回音频,得到 %q", rec3.Body.String())
	}
	if got := rec3.Header().Get("X-Clone-Voice-Id"); got != "m1" {
		t.Fatalf("裸 voice URL 响应头应暴露 m1,得到 %q", got)
	}
	mu.Lock()
	if creates != 1 {
		t.Fatalf("同 URL 的裸 voice 不应重复建声,得到 %d", creates)
	}
	mu.Unlock()
}

func TestVoiceFieldCloneParsing(t *testing.T) {
	cases := []struct {
		in       string
		wantURL  string
		wantCons bool
	}{
		{"clone:https://x/a.mp3", "https://x/a.mp3", true},
		{"CLONE:http://x/a.mp3", "http://x/a.mp3", true},
		{"https://x/a.mp3", "https://x/a.mp3", false},
		{"default", "", false},
		{"voice-id-1", "", false},
		{"a,b", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		u, cons := voiceFieldClone(c.in)
		if u != c.wantURL || cons != c.wantCons {
			t.Fatalf("voiceFieldClone(%q) = (%q,%v), want (%q,%v)", c.in, u, cons, c.wantURL, c.wantCons)
		}
	}
}

func TestSpeechVoiceURLRequiresConsent(t *testing.T) {
	oldStrict := cloneRequireConsent
	cloneRequireConsent = true
	t.Cleanup(func() { cloneRequireConsent = oldStrict })
	t.Setenv("FISH_WEB_TOKEN", "tok")
	oldStore := store
	store = NewAccountStore()
	t.Cleanup(func() { store = oldStore })

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech",
		strings.NewReader(`{"model":"s2.1-pro","input":"x","voice":"https://example.com/a.mp3"}`))
	req.Header.Set("Content-Type", "application/json")
	handleOpenAISpeech(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("voice 裸 URL 缺 consent 应 400,得到 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "consent") && !strings.Contains(rec.Body.String(), "clone:") {
		t.Fatalf("错误信息应提示 consent 或 clone:,得到 %s", rec.Body.String())
	}
}

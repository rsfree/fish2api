// 网页工具(语音转文字 / 音轨拆分 / 变声器 / 音效 / 音乐生成 / Voice Design)的回归:
// 对着假上游跑完整链路,确认上传、任务提交、轮询、结果聚合与参数校验。
package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newToolTestStore(t *testing.T) {
	t.Helper()
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("FISH_WEB_TOKEN", "")
	oldUp, oldStore := upstream, store
	store = NewAccountStore()
	store.Accounts = []*Account{{Name: "a", Token: "web-tok-a", Status: "ok"}}
	oldPoll, oldMusic := toolPollInterval, musicDiscoverInterval
	toolPollInterval, musicDiscoverInterval = 5*time.Millisecond, 5*time.Millisecond
	allowLoopback(t) // 上传分片/音频走 cloneHTTPClient,测试放行假上游的回环地址
	t.Cleanup(func() {
		upstream, store = oldUp, oldStore
		toolPollInterval, musicDiscoverInterval = oldPoll, oldMusic
	})
}

func audioURI(data []byte) string {
	return "data:audio/mpeg;base64," + base64.StdEncoding.EncodeToString(data)
}

func TestWebSTTFlow(t *testing.T) {
	newToolTestStore(t)
	data := []byte("fake audio bytes for stt")
	var uploaded []byte
	var mu sync.Mutex
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/task/multipart-upload" && r.Method == "POST":
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			if m["purpose"] != "stt_input" {
				t.Errorf("purpose 应为 stt_input,得到 %v", m["purpose"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object_key": "stt_input/u/a.mp3", "upload_id": "up-1", "part_size": 8 << 20,
				"parts": []map[string]any{{"part_number": 1, "upload_url": "http://" + r.Host + "/upload/stt-part-1"}},
			})
		case r.URL.Path == "/upload/stt-part-1" && r.Method == "PUT":
			uploaded, _ = io.ReadAll(r.Body)
			w.WriteHeader(200)
		case r.URL.Path == "/task/multipart-upload/complete":
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			if m["object_key"] != "stt_input/u/a.mp3" || m["upload_id"] != "up-1" {
				t.Errorf("complete 参数不对: %v", m)
			}
			w.WriteHeader(204)
		case r.URL.Path == "/task" && r.Method == "POST":
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			if m["type"] != "stt" || m["uploaded_object_key"] != "stt_input/u/a.mp3" {
				t.Errorf("stt 任务体不对: %v", m)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"_id": "stt-1", "state": "pending"})
		case r.URL.Path == "/task/stt-1" && r.Method == "GET":
			mu.Lock()
			n := 0
			if uploaded != nil {
				n = 1
			}
			mu.Unlock()
			_ = n
			_ = json.NewEncoder(w).Encode(map[string]any{"_id": "stt-1", "state": "finished", "credit_count": 218})
		case r.URL.Path == "/task/stt-1/stt-result":
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"segments": []map[string]any{{"text": "hello"}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	upstream = fake.URL

	rec := httptest.NewRecorder()
	body := `{"audio":"` + audioURI(data) + `","content_type":"audio/mpeg","file_name":"a.mp3","wait":1}`
	handleWebSTT(rec, httptest.NewRequest(http.MethodPost, "/api/web/stt", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("STT 应 200,得到 %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		TaskID string         `json:"task_id"`
		Status string         `json:"status"`
		Task   map[string]any `json:"task"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.TaskID != "stt-1" || out.Status != "finished" {
		t.Fatalf("同步返回不对: %s", rec.Body.String())
	}
	if string(uploaded) != string(data) {
		t.Fatalf("分片上传内容不一致: %q", uploaded)
	}
	if out.Task["stt_result"] == nil {
		t.Fatalf("finished 任务应带 stt_result: %s", rec.Body.String())
	}
}

func TestWebAudioSeparationFlow(t *testing.T) {
	newToolTestStore(t)
	sepType := ""
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/task/upload-url":
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			if m["purpose"] != "audio_separation_input" {
				t.Errorf("purpose 不对: %v", m["purpose"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object_key": "audio_separation_input/u/a.mp3",
				"upload_url": "http://" + r.Host + "/upload/sep", "method": "PUT",
			})
		case r.URL.Path == "/upload/sep":
			_, _ = io.ReadAll(r.Body)
			w.WriteHeader(200)
		case r.URL.Path == "/task" && r.Method == "POST":
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			sepType, _ = m["audio_separation_type"].(string)
			if m["type"] != "audio-separation" {
				t.Errorf("type 不对: %v", m["type"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"_id": "sep-1", "state": "pending"})
		case r.URL.Path == "/task/sep-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"_id": "sep-1", "state": "finished", "credit_count": 218})
		case r.URL.Path == "/task/sep-1/audio-separation-result":
			_ = json.NewEncoder(w).Encode(map[string]any{"target_file_url": "https://x/target.mp3", "residual_file_url": "https://x/residual.mp3"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	upstream = fake.URL

	rec := httptest.NewRecorder()
	body := `{"audio":"` + audioURI([]byte("audio")) + `","type":"drums","wait":1}`
	handleWebAudioSeparation(rec, httptest.NewRequest(http.MethodPost, "/api/web/audio-separation", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("拆分应 200,得到 %d: %s", rec.Code, rec.Body.String())
	}
	if sepType != "Drums" {
		t.Fatalf("类型应规范成 Drums,得到 %q", sepType)
	}
	if !strings.Contains(rec.Body.String(), "audio_separation_result") || !strings.Contains(rec.Body.String(), "target.mp3") {
		t.Fatalf("结果应带 audio_separation_result: %s", rec.Body.String())
	}

	// 不支持的 type 400,不碰上游
	rec2 := httptest.NewRecorder()
	handleWebAudioSeparation(rec2, httptest.NewRequest(http.MethodPost, "/api/web/audio-separation", strings.NewReader(`{"audio":"`+audioURI([]byte("a"))+`","type":"bogus"}`)))
	if rec2.Code != 400 {
		t.Fatalf("非法 type 应 400,得到 %d", rec2.Code)
	}
}

func TestWebVoiceChangerFlow(t *testing.T) {
	newToolTestStore(t)
	var got map[string]any
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/task/upload-url":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object_key": "voice_changer_input/u/a.mp3",
				"upload_url": "http://" + r.Host + "/upload/vc",
			})
		case r.URL.Path == "/upload/vc":
			_, _ = io.ReadAll(r.Body)
			w.WriteHeader(200)
		case r.URL.Path == "/task" && r.Method == "POST":
			_ = json.NewDecoder(r.Body).Decode(&got)
			_ = json.NewEncoder(w).Encode(map[string]any{"_id": "vc-1", "state": "pending"})
		case r.URL.Path == "/task/vc-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"_id": "vc-1", "state": "finished"})
		case r.URL.Path == "/task/vc-1/voice-changer-result":
			_ = json.NewEncoder(w).Encode(map[string]any{"output_audio_url": "https://x/out.mp3"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	upstream = fake.URL

	rec := httptest.NewRecorder()
	body := `{"audio":"` + audioURI([]byte("audio")) + `","voice_id":"vid-1","noise_scale":0.6,"wait":1}`
	handleWebVoiceChanger(rec, httptest.NewRequest(http.MethodPost, "/api/web/voice-changer", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("变声应 200,得到 %d: %s", rec.Code, rec.Body.String())
	}
	if got["type"] != "voice-changer" || got["ref_model_id"] != "vid-1" || got["noise_scale"].(float64) != 0.6 {
		t.Fatalf("变声任务体不对: %v", got)
	}
	if !strings.Contains(rec.Body.String(), "voice_changer_result") {
		t.Fatalf("结果应带 voice_changer_result: %s", rec.Body.String())
	}

	// 既没 voice_id 又没 ref_audio:400
	rec2 := httptest.NewRecorder()
	handleWebVoiceChanger(rec2, httptest.NewRequest(http.MethodPost, "/api/web/voice-changer", strings.NewReader(`{"audio":"`+audioURI([]byte("a"))+`"}`)))
	if rec2.Code != 400 {
		t.Fatalf("缺参考音色应 400,得到 %d", rec2.Code)
	}
}

func TestWebSoundEffectsFlow(t *testing.T) {
	newToolTestStore(t)
	var got map[string]any
	priceCalls := 0
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tools/sound-effects/price":
			priceCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"method": "creative", "credits": 5000, "usd": nil, "confirmation": nil})
		case r.URL.Path == "/task" && r.Method == "POST":
			_ = json.NewDecoder(r.Body).Decode(&got)
			_ = json.NewEncoder(w).Encode(map[string]any{"_id": "sfx-1", "state": "pending"})
		case r.URL.Path == "/task/sfx-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"_id": "sfx-1", "state": "finished", "result": "https://x/sfx.wav", "credit_count": 5000})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	upstream = fake.URL

	// 计价预览
	recP := httptest.NewRecorder()
	handleWebSoundEffectsPrice(recP, httptest.NewRequest(http.MethodPost, "/api/web/sound-effects/price", strings.NewReader(`{"prompt":"a click"}`)))
	if recP.Code != 200 || !strings.Contains(recP.Body.String(), "5000") {
		t.Fatalf("计价应回 5000: %d %s", recP.Code, recP.Body.String())
	}

	rec := httptest.NewRecorder()
	handleWebSoundEffects(rec, httptest.NewRequest(http.MethodPost, "/api/web/sound-effects", strings.NewReader(`{"prompt":"a wooden click","duration":5,"steps":30,"guidance":5,"wait":1}`)))
	if rec.Code != 200 {
		t.Fatalf("音效应 200,得到 %d: %s", rec.Code, rec.Body.String())
	}
	if got["type"] != "sound-effect-generation" || got["duration"].(float64) != 5 || got["sound_effect_request_id"] == "" {
		t.Fatalf("音效任务体不对: %v", got)
	}
	if !strings.Contains(rec.Body.String(), "sfx.wav") || priceCalls != 2 {
		t.Fatalf("音效应带结果且调用计价两次(一次预览请求一次真实下单),实际 priceCalls=%d body=%s", priceCalls, rec.Body.String())
	}

	// duration 超范围:400
	rec2 := httptest.NewRecorder()
	handleWebSoundEffects(rec2, httptest.NewRequest(http.MethodPost, "/api/web/sound-effects", strings.NewReader(`{"prompt":"x","duration":61}`)))
	if rec2.Code != 400 {
		t.Fatalf("duration 61 应 400,得到 %d", rec2.Code)
	}
}

func TestWebMusicFlow(t *testing.T) {
	newToolTestStore(t)
	var mu sync.Mutex
	generated := false
	historyAfter := 0
	var genQuery string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tools/music-generation/generate/history/v2":
			mu.Lock()
			g := generated
			n := historyAfter
			if g {
				historyAfter++
			}
			mu.Unlock()
			if !g {
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
				return
			}
			if n == 0 {
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{{"_id": "music-1", "state": "pending"}}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{{"_id": "music-1", "state": "finished", "file_url": "https://x/music.wav"}}})
		case r.URL.Path == "/tools/music-generation/generate" && r.Method == "POST":
			mu.Lock()
			genQuery = r.URL.RawQuery
			generated = true
			mu.Unlock()
			w.Write([]byte("200"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	upstream = fake.URL

	rec := httptest.NewRecorder()
	handleWebMusic(rec, httptest.NewRequest(http.MethodPost, "/api/web/music", strings.NewReader(`{"prompt":"calm piano","duration":30,"inference_steps":8,"guidance_scale":3,"wait":1}`)))
	if rec.Code != 200 {
		t.Fatalf("音乐应 200,得到 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "music-1") || !strings.Contains(rec.Body.String(), "music.wav") {
		t.Fatalf("音乐结果不对: %s", rec.Body.String())
	}
	if !strings.Contains(genQuery, "prompt=calm+piano") || !strings.Contains(genQuery, "duration=30") {
		t.Fatalf("音乐生成参数应走 query: %s", genQuery)
	}
}

func TestWebVoiceDesignFlow(t *testing.T) {
	newToolTestStore(t)
	var batchBody map[string]any
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/voice-design/config":
			_, _ = w.Write([]byte(`{"free_promo":true}`))
		case r.URL.Path == "/voice-design/batches" && r.Method == "POST":
			_ = json.NewDecoder(r.Body).Decode(&batchBody)
			_, _ = w.Write([]byte(`{"id":"batch-1","samples":[{"id":"s1"},{"id":"s2"}]}`))
		case r.URL.Path == "/voice-design/voices" && r.Method == "POST":
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			if m["sample_id"] != "s1" {
				t.Errorf("voices 请求体不对: %v", m)
			}
			_, _ = w.Write([]byte(`{"voice_id":"v-new"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	upstream = fake.URL

	rec := httptest.NewRecorder()
	handleWebVoiceDesignConfig(rec, httptest.NewRequest(http.MethodGet, "/api/web/voice-design/config", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "free_promo") {
		t.Fatalf("config 不对: %d %s", rec.Code, rec.Body.String())
	}

	rec2 := httptest.NewRecorder()
	handleWebVoiceDesign(rec2, httptest.NewRequest(http.MethodPost, "/api/web/voice-design", strings.NewReader(`{"prompt":"warm narrator","preview_text":"hello"}`)))
	if rec2.Code != 200 || !strings.Contains(rec2.Body.String(), "batch-1") {
		t.Fatalf("设计应 200: %d %s", rec2.Code, rec2.Body.String())
	}
	if batchBody["language"] != "en" || batchBody["prompt"] != "warm narrator" {
		t.Fatalf("设计请求体不对: %v", batchBody)
	}

	rec3 := httptest.NewRecorder()
	handleWebVoiceDesignVoice(rec3, httptest.NewRequest(http.MethodPost, "/api/web/voice-design/voices", strings.NewReader(`{"sample_id":"s1","name":"my voice"}`)))
	if rec3.Code != 200 || !strings.Contains(rec3.Body.String(), "v-new") {
		t.Fatalf("保存音色应 200: %d %s", rec3.Code, rec3.Body.String())
	}
}

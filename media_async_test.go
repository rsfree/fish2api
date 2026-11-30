// 异步透传入口的回归:请求体折算、任务归属、鉴权白名单。
// 不发上游请求(端到端那条在 media_async_e2e_test.go,用假上游),也不消耗额度。
package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// newGroupOwnersForTest 把归属表换成空的、并把落盘路径指到临时目录,避免污染工作区。
func newGroupOwnersForTest(t *testing.T) {
	t.Helper()
	t.Setenv("MEDIA_TASKS_FILE", filepath.Join(t.TempDir(), "media_tasks.json"))
	groupOwners = &groupOwnerStore{m: map[string]groupOwner{}}
}

func TestNativeBodyForcesWait(t *testing.T) {
	in := openAIImageRequest{Model: "fish-seedream-5-0", Prompt: "a cat", N: 2, Size: "1792x1024", Quality: "high"}
	var got map[string]any
	if err := json.Unmarshal(in.nativeBody(0), &got); err != nil {
		t.Fatalf("nativeBody 不是合法 JSON: %v", err)
	}
	if got["wait"] != float64(0) {
		t.Fatalf("异步入口必须 wait=0,得到 %v", got["wait"])
	}
	if got["model"] != "seedream-5-0" {
		t.Fatalf("fish- 前缀应被剥掉,得到 %v", got["model"])
	}
	if got["variant"] != "t2i" || got["mode"] != "image" {
		t.Fatalf("variant/mode 固定 t2i/image,得到 %v/%v", got["variant"], got["mode"])
	}
	if got["count"] != float64(2) {
		t.Fatalf("count 应取 n=2,得到 %v", got["count"])
	}
	params, _ := got["params"].(map[string]any)
	if params["aspect_ratio"] != "16:9" || params["image_size"] != "2K" {
		t.Fatalf("size/quality 折算错了: %v", params)
	}
}

func TestNativeBodyDefaults(t *testing.T) {
	var got map[string]any
	if err := json.Unmarshal(openAIImageRequest{Prompt: "x"}.nativeBody(240), &got); err != nil {
		t.Fatalf("nativeBody 不是合法 JSON: %v", err)
	}
	if got["wait"] != float64(240) {
		t.Fatalf("同步入口应 wait=240,得到 %v", got["wait"])
	}
	if got["model"] != "nano-banana" || got["count"] != float64(1) {
		t.Fatalf("缺省 model/count 错了: %v / %v", got["model"], got["count"])
	}
}

func TestGroupOwnerBinding(t *testing.T) {
	newGroupOwnersForTest(t)
	setGroupOwner("g-1", "acct-a")
	if got := groupOwnerOf("g-1"); got != "acct-a" {
		t.Fatalf("任务归属应记成 acct-a,得到 %q", got)
	}
	if got := groupOwnerOf("missing"); got != "" {
		t.Fatalf("没记过的任务应返回空,得到 %q", got)
	}
	setGroupOwner("g-2", "")
	if got := groupOwnerOf("g-2"); got != "" {
		t.Fatalf("空账号不应写入,得到 %q", got)
	}
}

// 重启后归属表要能从盘上读回来(否则部署一次就把跑着的任务弄丢)。
func TestGroupOwnerSurvivesRestart(t *testing.T) {
	newGroupOwnersForTest(t)
	setGroupOwner("g-persist", "acct-a")
	groupOwners = &groupOwnerStore{m: map[string]groupOwner{}} // 模拟进程重启:内存清空,文件还在
	if got := groupOwnerOf("g-persist"); got != "acct-a" {
		t.Fatalf("重启后应从盘上读回归属,得到 %q", got)
	}
}

func TestAsyncImageCreateRejectsBadJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/async/v1/images/generations", strings.NewReader(`{"prompt":`))
	handleAsyncImageCreate(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("坏 JSON 应回 400,得到 %d", rec.Code)
	}
}

func TestAsyncImageCreateRejectsB64(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/async/v1/images/generations",
		strings.NewReader(`{"prompt":"a cat","response_format":"b64_json"}`))
	handleAsyncImageCreate(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("异步入口收到 b64_json 应 400(下单前拒绝),得到 %d", rec.Code)
	}
}

func TestAsyncPathAllowedForUserKey(t *testing.T) {
	if !userAllowed("/async/v1/images/generations") || !userAllowed("/async/v1/images/generations/g-1") {
		t.Fatal("异步入口必须允许使用者 key(否则在线实例上只有管理员能调)")
	}
}

// 异步生图入口的端到端回归:计价 → 下单 → 202 → 轮询,全程对着假上游跑。
// 重点盯一件事:多账号轮询下,查任务必须问回下单的那个号(否则上游按用户隔离会查不到)。
package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestAsyncImageEndToEnd(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("IMAGE_DAILY_LIMIT", "3")
	t.Setenv("FISH_WEB_TOKEN", "")
	newGroupOwnersForTest(t)

	var mu sync.Mutex
	var createToken, pollToken string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch r.URL.Path {
		case "/tools/image-video/price":
			_, _ = w.Write([]byte(`{"credits":8,"perItemCredits":8,"pricingVersion":"pv-1","contract":{}}`))
		case "/tools/image-video/generate":
			mu.Lock()
			createToken = tok
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":"grp-1","results":[{"id":"r1","status":"pending"}]}`))
		case "/task/group/grp-1":
			mu.Lock()
			pollToken = tok
			want := createToken
			mu.Unlock()
			if tok != want { // 上游按用户隔离:换号查就是查不到
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"task not found"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"completed","results":[{"status":"done","mediaItem":{"url":"https://cdn.example.com/a.png","type":"image"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()

	oldUpstream, oldStore := upstream, store
	upstream = fake.URL
	store = NewAccountStore()
	store.Accounts = []*Account{
		{Name: "a", Token: "tok-a", Status: "ok"},
		{Name: "b", Token: "tok-b", Status: "ok"},
	}
	t.Cleanup(func() { upstream, store = oldUpstream, oldStore })

	// 1) 下单:必须 202 + 原生任务视图
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/async/v1/images/generations",
		strings.NewReader(`{"model":"fish-nano-banana","prompt":"a cat","n":1}`))
	handleAsyncImageCreate(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("下单应回 202,得到 %d: %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("下单响应不是合法 JSON: %v", err)
	}
	if created["group_id"] != "grp-1" {
		t.Fatalf("group_id 应透传上游 id,得到 %v", created["group_id"])
	}
	if created["status"] != "generating" {
		t.Fatalf("status 应为 generating,得到 %v", created["status"])
	}
	if created["credits_charged"] != float64(8) {
		t.Fatalf("credits_charged 应透传计价结果 8,得到 %v", created["credits_charged"])
	}
	if created["poll"] != "/async/v1/images/generations/grp-1" {
		t.Fatalf("poll 应指向异步入口,得到 %v", created["poll"])
	}

	// 归属必须落在下单用的那个号上(两个号轮询,不能靠运气)
	mu.Lock()
	used := createToken
	mu.Unlock()
	owner := groupOwnerOf("grp-1")
	if owner != "a" && owner != "b" {
		t.Fatalf("归属应记成账号名,得到 %q", owner)
	}
	if want := "tok-" + owner; used != want {
		t.Fatalf("归属 %q 与下单 token %q 不一致", owner, used)
	}

	// 2) 轮询:走真实路由(PathValue 才有值),账号要自动回到下单那个
	mux := http.NewServeMux()
	mux.HandleFunc("GET /async/v1/images/generations/{group_id}", handleAsyncImageStatus)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/async/v1/images/generations/grp-1?wait=1", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("轮询应回 200,得到 %d: %s", rr.Code, rr.Body.String())
	}
	var polled struct {
		Results []struct {
			Status    string `json:"status"`
			MediaItem *struct {
				URL    string `json:"url"`
				SigURL string `json:"sigUrl"`
			} `json:"mediaItem"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &polled); err != nil {
		t.Fatalf("轮询响应不是合法 JSON: %v", err)
	}
	if len(polled.Results) != 1 || polled.Results[0].Status != "done" {
		t.Fatalf("应拿到 done 的结果,得到 %s", rr.Body.String())
	}
	if polled.Results[0].MediaItem == nil || polled.Results[0].MediaItem.SigURL == "" {
		t.Fatalf("结果里应有本服务的签名地址 sigUrl,得到 %s", rr.Body.String())
	}
	mu.Lock()
	polled2 := pollToken
	mu.Unlock()
	if polled2 != used {
		t.Fatalf("轮询用了 %q,下单用的是 %q —— 查错号了", polled2, used)
	}
}

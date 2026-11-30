package main

import (
	"context"
	"net/http"
	"os"
	"testing"
)

// TestRealCloneFromURL 需要真实环境变量才跑；默认 skip。
// REAL_CLONE_URL 用一段 ≥10s 的公网音频；REAL_FISH_TOKEN 用 fish1 的网页 token。
func TestRealCloneFromURL(t *testing.T) {
	audioURL, tok := os.Getenv("REAL_CLONE_URL"), os.Getenv("REAL_FISH_TOKEN")
	if audioURL == "" || tok == "" {
		t.Skip("REAL_CLONE_URL / REAL_FISH_TOKEN not set")
	}
	id, err := voiceFromAudioURL(context.Background(), &WebCred{Token: tok}, audioURL)
	if err != nil {
		t.Fatalf("real clone failed: %v", err)
	}
	t.Logf("created public voice: %s", id)
	req, _ := http.NewRequest(http.MethodDelete, upstream+"/model/"+id, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", browserUA)
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Logf("cleanup delete: %d", resp.StatusCode)
	}
}

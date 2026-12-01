// 上游偶发故障的容错回归测试。
//
// 线上依据(2026-12-01 请求记录):
//   - 1 次「获取参考图上传地址失败 … Service Unavailable」直接让整单 502;
//   - 2 次 4 分钟等待里拿不到结果(其中含轮询途中的网络抖动)。
//
// 契约:
//   - 轮询:4xx/调用方断开/出口熔断立即返回;网络错误与 5xx 容忍连错 3 次,期间继续等;
//     拿到一次 200 就清零计数;到点仍未终态才报"等待超时"。
//   - 参考图上传:申请 upload-url 与 PUT 都是幂等重发,网络错误/5xx 重试一次(300ms 退避);
//     4xx 立即返回,不浪费往返。
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// withFakeUpstream 把上游指到假服务,并把轮询间隔调到毫秒级。
func withFakeUpstream(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	fake := httptest.NewServer(h)
	t.Cleanup(fake.Close)

	oldUpstream, oldInterval := upstream, mediaPollInterval
	upstream = fake.URL
	mediaPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { upstream, mediaPollInterval = oldUpstream, oldInterval })
}

// allowLoopback 上传的 PUT 走 cloneHTTPClient,生产禁止私网/回环;测试要显式放行。
func allowLoopback(t *testing.T) {
	t.Helper()
	old := cloneAllowPrivate
	cloneAllowPrivate = true
	t.Cleanup(func() { cloneAllowPrivate = old })
}

func TestPollToleratesTransientFailures(t *testing.T) {
	var hits atomic.Int32
	withFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1, 2: // 两次抖动
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"code":"UPSTREAM_ERROR"}`))
		default:
			_, _ = w.Write([]byte(`{"status":"done","results":[{"status":"done","mediaItem":{"url":"https://platform.r2.fish.audio/a.png","type":"image"}}]}`))
		}
	})

	out := pollMediaGroup(context.Background(), &WebCred{Token: "tok"}, "grp-1", 2*time.Second)
	raw, ok := out.(json.RawMessage)
	if !ok {
		t.Fatalf("抖动后应拿到最终结果,得到 %T: %v", out, out)
	}
	if !strings.Contains(string(raw), "platform.r2.fish.audio") {
		t.Fatalf("结果里应有产物地址,得到 %s", raw)
	}
	if hits.Load() != 3 {
		t.Fatalf("应重试到第 3 次,实际请求 %d 次", hits.Load())
	}
}

func TestPollGivesUpAfterThreeConsecutiveFailures(t *testing.T) {
	var hits atomic.Int32
	withFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code":"UNAVAILABLE"}`))
	})

	out := pollMediaGroup(context.Background(), &WebCred{Token: "tok"}, "grp-1", 2*time.Second)
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("连续 5xx 应返回错误视图,得到 %T", out)
	}
	if m["status"] != http.StatusServiceUnavailable {
		t.Fatalf("应回传上游状态码,得到 %v", m["status"])
	}
	if hits.Load() != 3 {
		t.Fatalf("应连错 3 次才放弃,实际 %d 次", hits.Load())
	}
}

func TestPollDoesNotRetryClientErrors(t *testing.T) {
	var hits atomic.Int32
	withFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"NOT_FOUND"}`))
	})

	out := pollMediaGroup(context.Background(), &WebCred{Token: "tok"}, "grp-1", 2*time.Second)
	m, _ := out.(map[string]any)
	if m["status"] != http.StatusNotFound {
		t.Fatalf("4xx 应原样返回,得到 %v", out)
	}
	if hits.Load() != 1 {
		t.Fatalf("4xx 不该重试,实际 %d 次", hits.Load())
	}
}

// 轮询中途拿到 200 但还没终态:计数清零,后面再抖一次也不该提前放弃。
func TestPollResetsFailureCountOnSuccess(t *testing.T) {
	var hits atomic.Int32
	withFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
		case 2, 4:
			_, _ = w.Write([]byte(`{"status":"pending","results":[{"status":"pending"}]}`))
		case 3:
			w.WriteHeader(http.StatusBadGateway)
		default:
			_, _ = w.Write([]byte(`{"status":"done","results":[{"status":"done","mediaItem":{"url":"https://platform.r2.fish.audio/b.png","type":"image"}}]}`))
		}
	})

	out := pollMediaGroup(context.Background(), &WebCred{Token: "tok"}, "grp-1", 3*time.Second)
	if _, ok := out.(json.RawMessage); !ok {
		t.Fatalf("成功一次后应清零计数、继续等到结果,得到 %T: %v", out, out)
	}
	if hits.Load() < 5 {
		t.Fatalf("应一直轮询到终态,实际只有 %d 次", hits.Load())
	}
}

// 参考图上传:申请地址 5xx → 重试一次成功。
func TestUploadRefRetriesTransientFailure(t *testing.T) {
	allowLoopback(t)
	var urlHits atomic.Int32
	withFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/task/upload-url":
			if urlHits.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("Service Unavailable"))
				return
			}
			_, _ = w.Write([]byte(`{"object_key":"media_ref_image/x.png","upload_url":"http://` + r.Host + `/put/x","method":"PUT"}`))
		case strings.HasPrefix(r.URL.Path, "/put/"):
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	key, err := uploadRefImage(context.Background(), &WebCred{Token: "tok"},
		refBlob{Name: "a.png", Type: "image/png", Data: []byte("png")})
	if err != nil {
		t.Fatalf("5xx 重试后应成功: %v", err)
	}
	if key != "media_ref_image/x.png" || urlHits.Load() != 2 {
		t.Fatalf("应重试一次并拿到 object_key,得到 key=%q hits=%d", key, urlHits.Load())
	}
}

// 参考图上传:4xx 不重试,直接失败。
func TestUploadRefDoesNotRetryClientError(t *testing.T) {
	allowLoopback(t)
	var urlHits atomic.Int32
	withFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		urlHits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"bad file_name"}`))
	})

	if _, err := uploadRefImage(context.Background(), &WebCred{Token: "tok"},
		refBlob{Name: "a.png", Type: "image/png", Data: []byte("png")}); err == nil {
		t.Fatal("4xx 应失败")
	}
	if urlHits.Load() != 1 {
		t.Fatalf("4xx 不该重试,实际 %d 次", urlHits.Load())
	}
}

// PUT 阶段 5xx 也要重试:两次申请 upload-url 都成功,第一次 PUT 失败。
func TestUploadRefRetriesPutFailure(t *testing.T) {
	allowLoopback(t)
	var urlHits, putHits atomic.Int32
	withFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/task/upload-url":
			n := urlHits.Add(1)
			_, _ = w.Write([]byte(`{"object_key":"media_ref_image/` + string(rune('0'+n)) + `.png","upload_url":"http://` + r.Host + `/put/x","method":"PUT"}`))
		case strings.HasPrefix(r.URL.Path, "/put/"):
			if putHits.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	key, err := uploadRefImage(context.Background(), &WebCred{Token: "tok"},
		refBlob{Name: "a.png", Type: "image/png", Data: []byte("png")})
	if err != nil {
		t.Fatalf("PUT 抖动后应重试成功: %v", err)
	}
	if key == "" || urlHits.Load() != 2 || putHits.Load() != 2 {
		t.Fatalf("应重新申请地址并重传,得到 key=%q urlHits=%d putHits=%d", key, urlHits.Load(), putHits.Load())
	}
}

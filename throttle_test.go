// P0 反封控的回归测试:并发闸门、指数退避、账号粘性、冷却语义、挑战页识别。
// 这些行为一旦退化,症状是"能跑但账号被封",不会在普通接口测试里暴露出来。
package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGateSerializesAndSpaces(t *testing.T) {
	g := newAccountGate(1)
	g.interval = 10 * time.Millisecond
	g.jitter = -1 // 关掉抖动,便于断言
	g.queue = time.Second

	var active, peak atomic.Int32
	var wg sync.WaitGroup
	start := time.Now()
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := g.acquire(context.Background())
			if err != nil {
				t.Errorf("acquire: %v", err)
				return
			}
			n := active.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			active.Add(-1)
			release()
		}()
	}
	wg.Wait()
	if got := peak.Load(); got != 1 {
		t.Fatalf("并发上限应为 1,实际峰值 %d", got)
	}
	// 5 个请求至少跨 4 个间隔(第一个立即发),允许调度误差。
	if elapsed := time.Since(start); elapsed < 35*time.Millisecond {
		t.Fatalf("请求之间没有拉开间隔,总耗时仅 %s", elapsed)
	}
}

func TestGateQueueTimeout(t *testing.T) {
	g := newAccountGate(1)
	g.interval = time.Millisecond
	g.jitter = -1
	g.queue = 20 * time.Millisecond

	g.sem <- struct{}{} // 手动占住唯一名额
	defer func() { <-g.sem }()

	if _, err := g.acquire(context.Background()); err == nil {
		t.Fatal("名额被占满且排队超时,应返回错误")
	} else {
		var busy *errAccountBusy
		if !errors.As(err, &busy) {
			t.Fatalf("应是 errAccountBusy,得到 %T: %v", err, err)
		}
	}
}

func TestGateRespectsContext(t *testing.T) {
	g := newAccountGate(1)
	g.queue = time.Minute
	g.sem <- struct{}{}
	defer func() { <-g.sem }()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := g.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应返回 context 超时,得到 %v", err)
	}
}

func TestPenalizeBackoffAndReset(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("ACCOUNT_COOLDOWN_SECONDS", "10")
	s := NewAccountStore()
	s.Accounts = []*Account{{Name: "a", Token: "tok", Status: "ok"}}

	d1 := s.Penalize("a", 0, true)
	d2 := s.Penalize("a", 0, true)
	d3 := s.Penalize("a", 0, true)
	// 10s 基数,±20% 抖动:8~12 / 16~24 / 32~48
	if d1 < 8*time.Second || d1 > 12*time.Second {
		t.Fatalf("第一次退避应约 10s,得到 %s", d1)
	}
	if d2 < 15*time.Second || d2 > 25*time.Second {
		t.Fatalf("第二次退避应约 20s,得到 %s", d2)
	}
	if d3 < 30*time.Second || d3 > 50*time.Second {
		t.Fatalf("第三次退避应约 40s,得到 %s", d3)
	}

	s.Success("a")
	if d := s.Penalize("a", 0, true); d > 12*time.Second {
		t.Fatalf("成功后应回到最短档,得到 %s", d)
	}
}

func TestPenalizeDoesNotEscalateOn5xx(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("ACCOUNT_COOLDOWN_SECONDS", "10")
	s := NewAccountStore()
	s.Accounts = []*Account{{Name: "a", Token: "tok", Status: "ok"}}

	// 5xx 是上游故障,不是这个号被限流:冷却保持基础档,不应该越退越久。
	for i := range 3 {
		if d := s.Penalize("a", 0, false); d > 12*time.Second {
			t.Fatalf("第 %d 次 5xx 冷却不应升级,得到 %s", i+1, d)
		}
	}
}

func TestPenalizeHonorsRetryAfter(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("ACCOUNT_COOLDOWN_SECONDS", "5")
	s := NewAccountStore()
	s.Accounts = []*Account{{Name: "a", Token: "tok", Status: "ok"}}

	if d := s.Penalize("a", 90*time.Second, true); d < 90*time.Second {
		t.Fatalf("上游 Retry-After 是下限,得到 %s", d)
	}
}

func TestAllCoolingReturnsRetryHint(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("ACCOUNT_COOLDOWN_SECONDS", "30")
	s := NewAccountStore()
	s.Accounts = []*Account{{Name: "a", Token: "tok", Status: "ok"}}
	s.Penalize("a", time.Minute, true)

	_, err := s.Pick("", true)
	var cool *coolingError
	if !errors.As(err, &cool) {
		t.Fatalf("全冷却时应返回 coolingError,得到 %T: %v", err, err)
	}
	if cool.retryAfter <= 0 {
		t.Fatalf("应给出正的重试间隔,得到 %s", cool.retryAfter)
	}
	if _, err := s.Pick("a", true); err != nil {
		t.Fatalf("显式指定账号时应放行: %v", err)
	}
}

func TestStickyAccountSelection(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	s := NewAccountStore()
	s.Accounts = []*Account{
		{Name: "a", Token: "tok-a", Status: "ok"},
		{Name: "b", Token: "tok-b", Status: "ok"},
	}

	first, err := s.PickFor("caller-1", "", true, false)
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		c, err := s.PickFor("caller-1", "", true, false)
		if err != nil {
			t.Fatal(err)
		}
		if c.Account.Name != first.Account.Name {
			t.Fatalf("同一调用方应粘在同一账号,从 %s 漂到了 %s", first.Account.Name, c.Account.Name)
		}
	}

	// 账号失效后必须能切走,不能把请求困在死号上
	s.Invalidate(first.Account.Name, "test")
	next, err := s.PickFor("caller-1", "", true, false)
	if err != nil {
		t.Fatal(err)
	}
	if next.Account.Name == first.Account.Name {
		t.Fatal("粘住的账号失效后仍被选中")
	}
}

func TestStickyExpires(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	s := NewAccountStore()
	s.Accounts = []*Account{
		{Name: "a", Token: "tok-a", Status: "ok"},
		{Name: "b", Token: "tok-b", Status: "ok"},
	}
	s.sticky["k"] = stickyPick{name: "a", until: time.Now().Add(-time.Second)}
	if _, err := s.PickFor("k", "", true, false); err != nil {
		t.Fatal(err)
	}
	if v := s.sticky["k"]; !v.until.After(time.Now()) {
		t.Fatalf("过期后应重新绑定并刷新 TTL,得到 %+v", v)
	}
}

func TestAffinityKey(t *testing.T) {
	mk := func(auth, xff string) string {
		r := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return affinityOf(r)
	}
	if a, b := mk("sk-one", ""), mk("sk-one", ""); a != b || !strings.HasPrefix(a, "key:") {
		t.Fatalf("同一把 key 应得到相同 affinity: %q vs %q", a, b)
	}
	if a, b := mk("sk-one", ""), mk("sk-two", ""); a == b {
		t.Fatal("不同 key 不应共享 affinity")
	}
	if got := mk("", "203.0.113.9, 10.0.0.1"); got != "ip:203.0.113.9" {
		t.Fatalf("应取 X-Forwarded-For 的第一跳,得到 %q", got)
	}
}

func TestFailCredErrStatusMapping(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		retry  string
	}{
		{"忙", &errAccountBusy{retryAfter: 2 * time.Second}, http.StatusTooManyRequests, "2"},
		{"全冷却", &coolingError{retryAfter: 1500 * time.Millisecond}, http.StatusTooManyRequests, "2"},
		{"出口暂停", errEgressBlocked, http.StatusServiceUnavailable, ""},
		{"没账号", errors.New("没有可用账号"), http.StatusUnauthorized, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			failCredErr(rec, c.err)
			if rec.Code != c.status {
				t.Fatalf("状态码应为 %d,得到 %d", c.status, rec.Code)
			}
			if c.retry != "" && rec.Header().Get("Retry-After") != c.retry {
				t.Fatalf("Retry-After 应为 %s,得到 %q", c.retry, rec.Header().Get("Retry-After"))
			}
		})
	}
}

func TestChallengeDetection(t *testing.T) {
	h := http.Header{"Cf-Mitigated": []string{"challenge"}}
	if !looksLikeChallenge(http.StatusForbidden, h, nil) {
		t.Fatal("cf-mitigated: challenge 应识别为挑战页")
	}
	if !looksLikeChallenge(http.StatusForbidden, http.Header{}, []byte("<html><title>Just a moment...</title></html>")) {
		t.Fatal("Just a moment 页面应识别为挑战页")
	}
	if looksLikeChallenge(http.StatusForbidden, http.Header{}, []byte(`{"code":"NO_ENTITLEMENT"}`)) {
		t.Fatal("业务 403 不应误判成挑战页")
	}
	if looksLikeChallenge(http.StatusOK, h, nil) {
		t.Fatal("200 不应识别为挑战页")
	}
}

func TestChallengeResponseKeepsBody(t *testing.T) {
	body := "<html>Just a moment...</html>"
	resp := &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{"Content-Type": []string{"text/html"}},
		Body:       http.NoBody,
	}
	resp.Body = &readCloser{strings.NewReader(body)}
	if !challengeResponse(resp) {
		t.Fatal("应识别为挑战页")
	}
	buf := make([]byte, len(body))
	n, _ := resp.Body.Read(buf)
	if string(buf[:n]) != body {
		t.Fatalf("探测后 body 应可继续读取,得到 %q", string(buf[:n]))
	}
}

func TestEgressBlockRejectsUpstreamCalls(t *testing.T) {
	old := egressUntil.Swap(0)
	defer egressUntil.Store(old) // 全局状态,测完恢复,别影响其他用例

	d := blockEgress(300 * time.Millisecond)
	if d <= 0 || egressBlocked() <= 0 {
		t.Fatalf("blockEgress 后应处于暂停状态,d=%s blocked=%s", d, egressBlocked())
	}
	if _, err := upRequest(context.Background(), "GET", "/user/self", nil, nil); !errors.Is(err, errEgressBlocked) {
		t.Fatalf("暂停期间不应发出上游请求,得到 %v", err)
	}
}

func TestRetryAfterParsing(t *testing.T) {
	resp := &http.Response{Header: http.Header{"Retry-After": []string{"7"}}}
	if d := retryAfter(resp); d != 7*time.Second {
		t.Fatalf("秒数应解析成 7s,得到 %s", d)
	}
	resp.Header.Set("Retry-After", time.Now().Add(30*time.Second).UTC().Format(http.TimeFormat))
	if d := retryAfter(resp); d < 25*time.Second || d > 30*time.Second {
		t.Fatalf("HTTP 日期应解析成约 30s,得到 %s", d)
	}
	resp.Header.Del("Retry-After")
	if d := retryAfter(resp); d != 0 {
		t.Fatalf("没有 Retry-After 应返回 0,得到 %s", d)
	}
}

type readCloser struct{ *strings.Reader }

func (readCloser) Close() error { return nil }

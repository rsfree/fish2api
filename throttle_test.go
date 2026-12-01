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

	first, err := s.PickFor("caller-1", "", true, false, "")
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		c, err := s.PickFor("caller-1", "", true, false, "")
		if err != nil {
			t.Fatal(err)
		}
		if c.Account.Name != first.Account.Name {
			t.Fatalf("同一调用方应粘在同一账号,从 %s 漂到了 %s", first.Account.Name, c.Account.Name)
		}
	}

	// 账号失效后必须能切走,不能把请求困在死号上
	s.Invalidate(first.Account.Name, "test")
	next, err := s.PickFor("caller-1", "", true, false, "")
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
	if _, err := s.PickFor("k", "", true, false, ""); err != nil {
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
	if _, err := upRequest(context.Background(), nil, "GET", "/user/self", nil, nil); !errors.Is(err, errEgressBlocked) {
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

// 放开限制后的默认行为:并发上限 0 表示不排队,由冷却兜底。
func TestGateUnlimitedWhenConcurrencyZero(t *testing.T) {
	g := newAccountGate(0)
	g.interval = 0 // 不排间隔
	g.jitter = -1

	var active, peak atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			release, err := g.acquire(context.Background())
			if err != nil {
				t.Errorf("不限并发时 acquire 不应失败: %v", err)
				return
			}
			n := active.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			active.Add(-1)
			release()
		}()
	}
	close(start)
	wg.Wait()
	if peak.Load() < 2 {
		t.Fatalf("并发上限为 0 时应放行并发,实际峰值 %d", peak.Load())
	}
}

// 本地指数退避要封顶,否则一次 429 就能让账号在高峰期缺席十几分钟。
func TestPenalizeCapsLocalBackoff(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("ACCOUNT_COOLDOWN_SECONDS", "10")
	t.Setenv("ACCOUNT_COOLDOWN_MAX_SECONDS", "60")
	s := NewAccountStore()
	s.Accounts = []*Account{{Name: "a", Token: "tok", Status: "ok"}}

	for i := range 8 {
		if d := s.Penalize("a", 0, true); d > 60*time.Second {
			t.Fatalf("第 %d 次退避超过封顶: %s", i+1, d)
		}
	}
}

func TestClearCooldown(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("ACCOUNT_COOLDOWN_SECONDS", "10")
	s := NewAccountStore()
	s.Accounts = []*Account{{Name: "a", Token: "tok", Status: "ok"}}

	s.Penalize("a", time.Minute, true)
	if s.ClearCooldown("missing") {
		t.Fatal("不存在的账号不应返回 true")
	}
	if !s.ClearCooldown("a") {
		t.Fatal("存在的账号应清除成功")
	}
	// 清除后退避档位也应归零,下一次回到最短档
	if d := s.Penalize("a", 0, true); d > 12*time.Second {
		t.Fatalf("清除冷却后应回到最短档,得到 %s", d)
	}
}

func TestIsQuotaCode(t *testing.T) {
	for _, c := range []string{"FREE_IMAGE_DAILY_LIMIT_REACHED", "RISK_DAILY_LIMIT"} {
		if !isQuotaCode(c) {
			t.Fatalf("%s 应识别为日配额类", c)
		}
	}
	for _, c := range []string{"", "RATE_LIMITED", "INSUFFICIENT_CREDITS", "quota_limited"} {
		if isQuotaCode(c) {
			t.Fatalf("%s 不应识别为日配额类", c)
		}
	}
}

// 免费号当天额度用完后,选号应给出"额度用完"而不是鉴权失败。
func TestPickImageReportsQuotaExhausted(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("IMAGE_DAILY_LIMIT", "1")
	s := NewAccountStore()
	s.Accounts = []*Account{{
		Name: "a", Token: "tok", Status: "ok",
		ImageDay: time.Now().Format("2006-01-02"), ImageUsed: 1,
	}}

	if _, err := s.PickImage(""); !errors.Is(err, errNoImageQuota) {
		t.Fatalf("应返回 errNoImageQuota,得到 %v", err)
	}

	// 同一个号仍然可以做 TTS(合成不走生图额度)
	if _, err := s.Pick("", true); err != nil {
		t.Fatalf("生图额度用完不应影响合成选号: %v", err)
	}

	// failCredErr 应把它映射成 429,而不是 401
	rec := httptest.NewRecorder()
	failCredErr(rec, errNoImageQuota)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("额度用完应回 429,得到 %d", rec.Code)
	}
}

// 会员号(plus/pro)上游 dailyImage.limit=null:本地不能拿 3 张/天去卡它。
func TestMemberImageQuotaUnlimited(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("IMAGE_DAILY_LIMIT", "3")
	s := NewAccountStore()
	today := time.Now().Format("2006-01-02")
	s.Accounts = []*Account{{
		Name: "vip", Token: "tok", Status: "ok", Plan: "plus",
		EntSync: float64(time.Now().Unix()), ImageDay: today, ImageUsed: 99,
	}}

	if got := s.Accounts[0].imageLeft(); got != -1 {
		t.Fatalf("会员应不限每日张数(-1),得到 %d", got)
	}
	s.MarkImageExhausted("vip")
	if s.Accounts[0].ImageUsed != 99 {
		t.Fatalf("会员不该被 FREE_IMAGE_DAILY_LIMIT 记满,得到 %d", s.Accounts[0].ImageUsed)
	}
	if _, err := s.PickImage(""); err != nil {
		t.Fatalf("会员应始终可选: %v", err)
	}

	// 同一规则下免费号仍是 3 张/天
	free := &Account{Name: "free", Token: "tok", Status: "ok", Plan: "free"}
	if got := free.imageLeft(); got != 3 {
		t.Fatalf("免费号应剩 3 张,得到 %d", got)
	}
}

// RISK_DAILY_LIMIT 挡的是生图,不能连带停掉合成。
func TestRiskDailyLimitBlocksImageOnly(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	s := NewAccountStore()
	s.Accounts = []*Account{{Name: "a", Token: "tok", Status: "ok", Plan: "plus", EntSync: float64(time.Now().Unix())}}

	until := s.BlockImageToday("a")
	if !until.After(time.Now()) {
		t.Fatalf("风控日限额应挡到未来,得到 %s", until)
	}
	if _, err := s.PickImage(""); !errors.Is(err, errNoImageQuota) {
		t.Fatalf("被风控限额的号不应被生图选中,得到 %v", err)
	}
	if _, err := s.Pick("", true); err != nil {
		t.Fatalf("风控限额不应影响合成选号: %v", err)
	}
}

// 手动解冻要清掉所有"被跳过"的状态。
func TestThawClearsAllFreezeState(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("ACCOUNT_COOLDOWN_SECONDS", "30")
	s := NewAccountStore()
	bal := 10.0
	s.Accounts = []*Account{{
		Name: "a", Token: "tok", Status: "ok",
		ImageDay: time.Now().Format("2006-01-02"), ImageUsed: 3, CreditOut: &bal,
	}}
	s.Penalize("a", time.Minute, true)
	s.BlockImageToday("a")

	if !s.Thaw("a") {
		t.Fatal("存在的账号应解冻成功")
	}
	a := s.Accounts[0]
	if !a.cooldownUntil.IsZero() || a.failStreak != 0 {
		t.Fatalf("冷却/退避应清零,得到 %+v", a)
	}
	if a.ImageUsed != 0 || !a.ImageBlockedUntil.IsZero() {
		t.Fatalf("生图计数/风控限额应清零,得到 used=%d blocked=%s", a.ImageUsed, a.ImageBlockedUntil)
	}
	if a.CreditOut != nil {
		t.Fatalf("额度用完标记应清除,得到 %v", *a.CreditOut)
	}
	if s.Thaw("missing") {
		t.Fatal("不存在的账号不应返回 true")
	}
}

// 面板手动套餐优先于上游识别;会员上限可通过 MEMBER_IMAGE_DAILY_LIMIT 调整。
func TestPlanOverrideAndMemberLimit(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("IMAGE_DAILY_LIMIT", "3")
	lim := 3
	s := NewAccountStore()
	s.Accounts = []*Account{{
		Name: "a", Token: "tok", Status: "ok", Plan: "free",
		ImageLimit: &lim, EntSync: float64(time.Now().Unix()),
	}}

	if got := s.Accounts[0].imageLeft(); got != 3 {
		t.Fatalf("自动模式应取上游 limit=3,得到 %d", got)
	}
	s.SetPlan("a", "plus")
	if got := s.Accounts[0].imageLeft(); got != -1 {
		t.Fatalf("手动标为会员后应不限,得到 %d", got)
	}
	t.Setenv("MEMBER_IMAGE_DAILY_LIMIT", "5")
	if got := s.Accounts[0].imageLeft(); got != 5 {
		t.Fatalf("会员软上限应生效为 5,得到 %d", got)
	}
	s.SetPlan("a", "free")
	if got := s.Accounts[0].imageLeft(); got != 3 {
		t.Fatalf("手动标回免费应回到 3,得到 %d", got)
	}
}

// 强制生图:忽略当天额度与风控挡板,让指定号每次都参与生图轮询。
func TestForceImageIgnoresQuotaAndRisk(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("IMAGE_DAILY_LIMIT", "3")
	s := NewAccountStore()
	s.Accounts = []*Account{{
		Name: "vip", Token: "tok", Status: "ok", Plan: "free",
		ImageDay: time.Now().Format("2006-01-02"), ImageUsed: 3,
		ImageBlockedUntil: time.Now().Add(time.Hour),
	}}

	if _, err := s.PickImage(""); !errors.Is(err, errNoImageQuota) {
		t.Fatalf("默认应被额度+风控挡板跳过,得到 %v", err)
	}
	if !s.SetForceImage("vip", true) {
		t.Fatal("SetForceImage 应成功")
	}
	if _, err := s.PickImage(""); err != nil {
		t.Fatalf("强制后应参与生图: %v", err)
	}
	s.SetForceImage("vip", false)
	if _, err := s.PickImage(""); !errors.Is(err, errNoImageQuota) {
		t.Fatalf("关闭强制后应回到跳过,得到 %v", err)
	}
}

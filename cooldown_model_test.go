// 按模型/能力隔离冷却的回归测试。
//
// 要锁死的契约(用户明确要求):一个号"不能生图"不等于"不能干别的"。
//   - 429/5xx 只冷却出事的那一个模型,同一账号的 TTS、其他生图模型照常可选;
//   - 成功只清自己那一档 —— 生图成功不该把"合成正被限流"的记忆抹掉;
//   - 退避档位按维度独立累计,互不放大;
//   - 账号级冷却(显式调用)仍然停所有维度,是"号本身不能用"的语义;
//   - 面板能看到每个维度的剩余时间。
package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newCoolStore 建一个不受生图日额度干扰的号池(会员号,每日张数不限)。
func newCoolStore(t *testing.T, n int) *AccountStore {
	t.Helper()
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("ACCOUNT_COOLDOWN_SECONDS", "10")
	t.Setenv("ACCOUNT_COOLDOWN_MAX_SECONDS", "300")
	s := NewAccountStore()
	now := float64(time.Now().Unix())
	for i := range n {
		s.Accounts = append(s.Accounts, &Account{
			Name: fmt.Sprintf("a%d", i+1), Token: "tok", Status: "ok",
			Plan: "plus", EntSync: now,
		})
	}
	return s
}

// 核心:生图被限流不影响合成;不同生图模型之间也互不影响。
func TestModelCooldownIsolatesCapabilities(t *testing.T) {
	s := newCoolStore(t, 1)
	name := s.Accounts[0].Name
	imageKey := mediaCoolKey("image", "nano-banana")

	if d := s.PenalizeFor(name, imageKey, 0, true, "HTTP 429"); d <= 0 {
		t.Fatalf("应记下冷却,得到 %s", d)
	}

	// 生图:池里唯一的号正在这个模型上冷却 → 明确报错,文案点名模型
	_, err := s.PickFor("", "", true, true, imageKey)
	var cool *coolingError
	if !errors.As(err, &cool) {
		t.Fatalf("应返回 coolingError,得到 %T: %v", err, err)
	}
	if cool.key != imageKey {
		t.Fatalf("冷却错误应带上维度,得到 %q", cool.key)
	}
	if !strings.Contains(err.Error(), "nano-banana") {
		t.Fatalf("文案应点名是哪个模型在冷却,得到 %q", err.Error())
	}

	// 合成:同一时刻必须照常可用
	cred, err := s.PickFor("", "", true, false, ttsCoolKey("drama-3"))
	if err != nil {
		t.Fatalf("生图冷却不该挡住合成: %v", err)
	}
	if cred.Account.Name != name {
		t.Fatalf("应选中唯一的号 %s,得到 %s", name, cred.Account.Name)
	}

	// 另一个生图模型:按模型记账,不是一个"生图"大档
	if _, err := s.PickFor("", "", true, true, mediaCoolKey("image", "gpt-image-2")); err != nil {
		t.Fatalf("别的生图模型不该被连带冷却: %v", err)
	}

	// 生视频同理
	if _, err := s.PickFor("", "", true, true, mediaCoolKey("video", "seedance-5-0")); err != nil {
		t.Fatalf("生视频不该被生图冷却连带: %v", err)
	}
}

// 成功只清自己那一档:生图成功不能抹掉合成的限流记忆。
func TestModelCooldownSuccessScoped(t *testing.T) {
	s := newCoolStore(t, 1)
	name := s.Accounts[0].Name
	drama, pro := ttsCoolKey("drama-3"), ttsCoolKey("s2.1-pro")
	imageKey := mediaCoolKey("image", "nano-banana")

	s.PenalizeFor(name, drama, 0, true, "HTTP 429")
	s.PenalizeFor(name, pro, 0, true, "HTTP 429")
	s.PenalizeFor(name, imageKey, 0, true, "HTTP 429")

	s.SuccessFor(name, imageKey)
	if _, err := s.PickFor("", "", true, false, drama); !isCooling(err) {
		t.Fatalf("生图成功不该解开合成的冷却,得到 %v", err)
	}

	s.SuccessFor(name, drama)
	if _, err := s.PickFor("", "", true, false, drama); err != nil {
		t.Fatalf("本档成功后应立即可用: %v", err)
	}
	if _, err := s.PickFor("", "", true, false, pro); !isCooling(err) {
		t.Fatalf("其他档的冷却应保留,得到 %v", err)
	}

	// 账号级成功 = 这个号确实能用,全清
	s.Success(name)
	if _, err := s.PickFor("", "", true, false, pro); err != nil {
		t.Fatalf("账号级成功应清掉全部维度: %v", err)
	}
}

// 退避档位按维度独立累计:A 连撞 3 次不该把 B 的第一次冷却也放大。
func TestModelCooldownBackoffIsPerKey(t *testing.T) {
	s := newCoolStore(t, 1)
	name := s.Accounts[0].Name
	hot := mediaCoolKey("image", "nano-banana")

	for i := range 3 {
		s.PenalizeFor(name, hot, 0, true, "HTTP 429")
		_ = i
	}
	if d := s.PenalizeFor(name, hot, 0, true, "HTTP 429"); d < 30*time.Second {
		t.Fatalf("同一维度连续 429 应指数退避,得到 %s", d)
	}
	if d := s.PenalizeFor(name, mediaCoolKey("image", "gpt-image-2"), 0, true, "HTTP 429"); d > 12*time.Second {
		t.Fatalf("另一维度应回到最短档,得到 %s", d)
	}
}

// 5xx 不升级档位这条既有语义,在维度冷却里也要成立。
func TestModelCooldown5xxDoesNotEscalate(t *testing.T) {
	s := newCoolStore(t, 1)
	name := s.Accounts[0].Name
	key := ttsCoolKey("drama-3")
	for i := range 4 {
		if d := s.PenalizeFor(name, key, 0, false, "HTTP 502"); d > 12*time.Second {
			t.Fatalf("第 %d 次 5xx 不应升级,得到 %s", i+1, d)
		}
	}
}

// 上游 Retry-After 是下限,按维度各自生效。
func TestModelCooldownHonorsRetryAfter(t *testing.T) {
	s := newCoolStore(t, 1)
	name := s.Accounts[0].Name
	key := mediaCoolKey("image", "nano-banana")
	if d := s.PenalizeFor(name, key, 90*time.Second, true, "HTTP 429"); d < 90*time.Second {
		t.Fatalf("Retry-After 应作为下限,得到 %s", d)
	}
	if got := s.Accounts[0].modelCool[key].until; time.Until(got) < 85*time.Second {
		t.Fatalf("该维度的截止时间应至少 90s,得到 %s", time.Until(got))
	}
}

// 账号级冷却仍然是"全停",否则"号本身不能用"就没有表达方式了。
func TestAccountWideCooldownBlocksEveryKey(t *testing.T) {
	s := newCoolStore(t, 1)
	name := s.Accounts[0].Name
	s.Penalize(name, 0, true)

	for _, key := range []string{"", ttsCoolKey("drama-3"), mediaCoolKey("image", "nano-banana"), cloneCoolKey} {
		if _, err := s.PickFor("", "", false, false, key); !isCooling(err) {
			t.Fatalf("账号级冷却下 %q 也应被挡,得到 %v", key, err)
		}
	}
	// 原因必须归到账号级:账号级冷却换模型也没用,不能误导成"这个模型在冷却"
	_, err := s.PickFor("", "", false, false, ttsCoolKey("drama-3"))
	if strings.Contains(err.Error(), "drama-3") {
		t.Fatalf("账号级冷却不该说成某个模型在冷却: %q", err.Error())
	}
	if _, err := s.Pick(name, true); err != nil {
		t.Fatalf("显式指定账号仍应放行: %v", err)
	}
}

// 冷却到期后自动恢复,并清掉过期条目(map 不无限膨胀)。
func TestModelCooldownExpiresAndPrunes(t *testing.T) {
	s := newCoolStore(t, 1)
	name := s.Accounts[0].Name
	key := ttsCoolKey("drama-3")
	s.PenalizeFor(name, key, 10*time.Second, true, "HTTP 429")

	s.Accounts[0].modelCool[key].until = time.Now().Add(-time.Second) // 手动拨到过期
	if _, err := s.PickFor("", "", true, false, key); err != nil {
		t.Fatalf("冷却到期后应恢复: %v", err)
	}
	if s.Accounts[0].modelCool != nil {
		t.Fatalf("过期条目应被清掉,得到 %+v", s.Accounts[0].modelCool)
	}
	// 恢复后从最短档重来,不该继承之前的退避档位
	if d := s.PenalizeFor(name, key, 0, true, "HTTP 429"); d > 12*time.Second {
		t.Fatalf("过期后应从最短档重来,得到 %s", d)
	}
}

// 模型级冷却不该解除调用方粘性:换个模型还应该留在原号上。
func TestModelCooldownKeepsStickyForOtherModels(t *testing.T) {
	s := newCoolStore(t, 2)
	first, err := s.PickFor("caller", "", true, false, ttsCoolKey("drama-3"))
	if err != nil {
		t.Fatal(err)
	}
	s.PenalizeFor(first.Account.Name, mediaCoolKey("image", "nano-banana"), 0, true, "HTTP 429")

	again, err := s.PickFor("caller", "", true, false, ttsCoolKey("drama-3"))
	if err != nil {
		t.Fatal(err)
	}
	if again.Account.Name != first.Account.Name {
		t.Fatalf("合成应仍粘在原号 %s,得到 %s", first.Account.Name, again.Account.Name)
	}

	// 生图则必须换到另一个号
	img, err := s.PickFor("caller", "", true, true, mediaCoolKey("image", "nano-banana"))
	if err != nil {
		t.Fatal(err)
	}
	if img.Account.Name == first.Account.Name {
		t.Fatal("生图应跳过正在冷却这个模型的号")
	}
}

// 全池在同维度冷却时,Retry-After 取最早恢复的那个。
func TestModelCoolingErrorUsesEarliest(t *testing.T) {
	s := newCoolStore(t, 2)
	key := ttsCoolKey("drama-3")
	s.PenalizeFor("a1", key, 300*time.Second, true, "HTTP 429")
	s.PenalizeFor("a2", key, 30*time.Second, true, "HTTP 429")

	_, err := s.PickFor("", "", true, false, key)
	var cool *coolingError
	if !errors.As(err, &cool) {
		t.Fatalf("应返回 coolingError,得到 %T: %v", err, err)
	}
	if cool.retryAfter < 25*time.Second || cool.retryAfter > 31*time.Second {
		t.Fatalf("应取最早恢复的那个(约 30s),得到 %s", cool.retryAfter)
	}
}

// 面板契约:每个维度一行,带中文名与剩余秒数;过期的不显示。
func TestViewExposesModelCooldowns(t *testing.T) {
	s := newCoolStore(t, 1)
	name := s.Accounts[0].Name
	s.PenalizeFor(name, mediaCoolKey("image", "nano-banana"), time.Minute, true, "HTTP 429")
	s.PenalizeFor(name, ttsCoolKey("drama-3"), time.Minute, true, "HTTP 429")
	s.Accounts[0].modelCool[ttsCoolKey("drama-3")].until = time.Now().Add(-time.Second) // 过期项

	v := s.View(name)
	if secs, _ := v["cooldown_seconds"].(int); secs != 0 {
		t.Fatalf("账号级冷却应为 0,得到 %v", v["cooldown_seconds"])
	}
	rows, _ := v["model_cooldowns"].([]map[string]any)
	if len(rows) != 1 {
		t.Fatalf("只应剩 1 个有效维度,得到 %+v", rows)
	}
	if rows[0]["key"] != mediaCoolKey("image", "nano-banana") || rows[0]["label"] != "生图 nano-banana" {
		t.Fatalf("维度展示不对: %+v", rows)
	}
	if secs, _ := rows[0]["seconds"].(int); secs <= 0 || secs > 60 {
		t.Fatalf("剩余秒数不对: %+v", rows[0])
	}
}

// 解冻/清冷却要能一次清掉所有维度,面板的"人工出口"不能漏。
func TestThawAndClearClearEveryDimension(t *testing.T) {
	s := newCoolStore(t, 1)
	name := s.Accounts[0].Name
	s.PenalizeFor(name, ttsCoolKey("drama-3"), time.Minute, true, "HTTP 429")
	s.Penalize(name, time.Minute, true)
	if !s.ClearCooldown(name) {
		t.Fatal("ClearCooldown 应成功")
	}
	if s.Accounts[0].modelCool != nil || !s.Accounts[0].cooldownUntil.IsZero() {
		t.Fatalf("清冷却后应全清,得到 %+v", s.Accounts[0])
	}

	s.PenalizeFor(name, mediaCoolKey("image", "nano-banana"), time.Minute, true, "HTTP 429")
	if !s.Thaw(name) {
		t.Fatal("Thaw 应成功")
	}
	if s.Accounts[0].modelCool != nil {
		t.Fatalf("解冻后维度冷却应清空,得到 %+v", s.Accounts[0].modelCool)
	}
}

// 冷却键的两种形状(能力 + 模型 / 只有能力)都要有可读文案。
func TestCoolLabel(t *testing.T) {
	cases := map[string]string{
		"":                                    "账号",
		cloneCoolKey:                          "克隆声音",
		ttsCoolKey("drama-3"):                 "合成 drama-3",
		ttsCoolKey(""):                        "合成 drama-3",
		ttsCoolKey("no-such-back"):            "合成 (其他模型)",
		mediaCoolKey("image", ""):             "生图",
		mediaCoolKey("image", "nano-banana"):  "生图 nano-banana",
		mediaCoolKey("video", "seedance-5-0"): "生视频 seedance-5-0",
	}
	for key, want := range cases {
		if got := coolLabel(key); got != want {
			t.Fatalf("coolLabel(%q) = %q,想要 %q", key, got, want)
		}
	}
}

// 未知 backend 必须归到同一个封闭档,否则客户端传什么名字,冷却表就长什么条目。
func TestTTSCoolKeyClosesKeySpace(t *testing.T) {
	if got := ttsCoolKey(""); got != "tts:drama-3" {
		t.Fatalf("空 backend 应按默认 drama-3,得到 %q", got)
	}
	for _, b := range []string{"drama-3", "s2.1-pro", "s2-pro", "s1"} {
		if got := ttsCoolKey(b); got != "tts:"+b {
			t.Fatalf("%s 应单独成档,得到 %q", b, got)
		}
	}
	if a, b := ttsCoolKey("whatever"), ttsCoolKey("another-garbage"); a != b {
		t.Fatalf("未知 backend 应共用一档,得到 %q vs %q", a, b)
	}
}

func isCooling(err error) bool {
	var cool *coolingError
	return errors.As(err, &cool)
}

// 端到端:上游对生图回 429 之后,同一个号做 TTS 必须照常 200。
// 单元测试只能证明选号逻辑,这条盯的是 handler 有没有把冷却维度传对 ——
// 漏传 / 传成同一个 key,这里立刻会变成 TTS 429。
func TestImageThrottleDoesNotBlockTTS(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("ACCOUNT_COOLDOWN_SECONDS", "30")

	var imageHits atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tools/image-video/price":
			_, _ = w.Write([]byte(`{"credits":7,"pricingVersion":"pv"}`))
		case "/tools/image-video/generate":
			imageHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":"RATE_LIMITED","message":"slow down"}`))
		case "/task":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("ID3fake"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()

	oldUpstream, oldStore, oldRe := upstream, store, recaptchaTokenFn
	upstream = fake.URL
	recaptchaTokenFn = func(*WebCred, bool) (string, error) { return "rc", nil }
	store = NewAccountStore()
	store.Accounts = []*Account{{
		Name: "a", Token: "tok", Status: "ok",
		Plan: "plus", EntSync: float64(time.Now().Unix()),
	}}
	t.Cleanup(func() { upstream, store, recaptchaTokenFn = oldUpstream, oldStore, oldRe })

	// 1) 生图撞 429:只撞一次,第二次选号就该被这个模型的冷却挡住
	imgBody := `{"model":"gpt-image-2","prompt":"cat","wait":0,"params":{"image_size":"1K"}}`
	rec := httptest.NewRecorder()
	handleWebMediaGenerate(rec, httptest.NewRequest(http.MethodPost, "/api/web/media", strings.NewReader(imgBody)))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("生图撞 429 应回 429,得到 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "gpt-image-2") {
		t.Fatalf("错误文案应点名冷却中的模型: %s", rec.Body.String())
	}
	if got := imageHits.Load(); got != 1 {
		t.Fatalf("第二次选号应直接被冷却挡住,不该再打上游;实际 %d 次", got)
	}

	// 2) 同一个号合成:必须 200
	ttsBody := `{"model":"tts-1","input":"你好","voice":"default"}`
	rec2 := httptest.NewRecorder()
	handleOpenAISpeech(rec2, httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(ttsBody)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("生图冷却不该挡住合成,得到 %d: %s", rec2.Code, rec2.Body.String())
	}
	if rec2.Body.String() != "ID3fake" {
		t.Fatalf("合成音频应原样返回,得到 %q", rec2.Body.String())
	}

	// 3) 合成成功只清自己的档:生图的冷却还在
	if _, err := store.PickFor("", "", true, true, mediaCoolKey("image", "gpt-image-2")); !isCooling(err) {
		t.Fatalf("合成成功不该解开生图冷却,得到 %v", err)
	}
	if _, err := store.PickFor("", "", true, false, ttsCoolKey("drama-3")); err != nil {
		t.Fatalf("合成维度应可正常选号: %v", err)
	}
}

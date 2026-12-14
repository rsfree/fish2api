// 多账号管理与网页 token 的获取/续期。
//
// 登录态机制(逆向 fish.audio 前端 + 实测得到):
//   - 网页登录态 = localStorage["token"](同时镜像到同名 cookie),是一个不透明的会话串(UUID),
//     不是 JWT,里面没有过期时间;只能定期调 /user/self 看它还认不认(401 = 失效);
//   - 登录接口 POST /user/token 强制要求 Google reCAPTCHA Enterprise 分数,自动化浏览器几乎必被拒;
//     Google / GitHub / Apple 登录走 /user/oauth-*,不要 reCAPTCHA;
//   - 没有任何续签接口,token 失效只能重新登录(见 login.go);
//   - 没有浏览器的机器(服务器)上登录功能关闭,只接收 token:本地实例登录后推送(PUSH_URL),或面板/书签送来。
package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 账号粘性:同一个调用方固定用同一个号多久。太短等于每请求换号,太长则故障切换慢。
const stickyTTL = 10 * time.Minute

// stickyPick 一个调用方当前绑定的账号;只在内存里,重启后重新分布。
type stickyPick struct {
	name  string
	until time.Time
}

// ---------------------------------------------------------------- 环境配置

func envInt(key string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(key)); err == nil && n > 0 {
		return n
	}
	return def
}

// envIntZero 和 envInt 类似,但允许 0(用于"设 0 表示关闭"的数值配置)。
func envIntZero(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

var (
	refreshMargin      = envInt("TOKEN_REFRESH_MARGIN_SECONDS", 1800)     // 带过期时间的 token 剩余多少秒触发重登
	checkInterval      = envInt("TOKEN_CHECK_INTERVAL_SECONDS", 60)       // 后台巡检周期
	loginTimeout       = envInt("LOGIN_TIMEOUT_SECONDS", 90)              // 自动登录超时
	interactiveTimeout = envInt("LOGIN_INTERACTIVE_TIMEOUT_SECONDS", 300) // 交互登录等待人工操作的超时
)

// verifyEvery 多久向上游验证一次 token 还有效。面板「设置」里能改、保存即生效(见 admin.go),所以现读。
func verifyEvery() int { return envInt("TOKEN_VERIFY_INTERVAL_SECONDS", 600) }

// 额度用完的账号隔多久去看一眼余额有没有涨回来
const creditProbeEvery = 6 * time.Hour

// 自动登录失败后隔多久才再试,否则每轮巡检都会弹一次浏览器
const retryGap = 10 * time.Minute

// ---------------------------------------------------------------- JWT 工具(fish 现在发的是不透明 token,这里只是兼容万一是 JWT 的情况)

func jwtExp(token string) float64 {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return 0
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return 0
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	exp, _ := m["exp"].(float64)
	return exp
}

// ---------------------------------------------------------------- 账号存储

type Account struct {
	Name         string   `json:"name"`
	Email        string   `json:"email"`
	Password     string   `json:"password,omitempty"`
	Token        string   `json:"token,omitempty"`
	Exp          float64  `json:"exp,omitempty"` // 只有 JWT 才有;0 = 不透明 token,有效性靠上游验证
	UserID       string   `json:"user_id,omitempty"`
	TeamID       string   `json:"team_id,omitempty"`
	WorkspaceID  string   `json:"workspace_id,omitempty"`
	Status       string   `json:"status"`             // ok / no_token / login_failed
	Provider     string   `json:"provider,omitempty"` // 自动续期方式:"" 密码 / github / google
	LastLogin    float64  `json:"last_login,omitempty"`
	LastCheck    float64  `json:"last_check,omitempty"` // 上次向上游验证通过的时间
	LastError    string   `json:"last_error,omitempty"`
	CreditOut    *float64 `json:"credit_out,omitempty"`    // 额度用完那一刻的余额;非空 = 合成的轮询跳过它,余额涨回来才放回(见 RefreshLoop)
	ImageDay     string   `json:"image_day,omitempty"`     // 生图计数的本地日期 YYYY-MM-DD;跨天自动归零
	ImageUsed    int      `json:"image_used,omitempty"`    // 当天已下单的图片张数;非会员号 fish 免费档每天 3 张
	Plan         string   `json:"plan,omitempty"`          // free / plus / pro;来自上游 entitlements
	PlanOverride string   `json:"plan_override,omitempty"` // 面板手动指定套餐;空 = 用上游识别结果
	// EgressID 绑定的出口；空 = 未绑定，沿用旧的共享出口。绑定后所有上游流量
	// （HTTP、reCAPTCHA、登录浏览器、结果下载）都强制走它，出口不可用即离线。
	EgressID string `json:"egress_id,omitempty"`
	// Identity 设备身份外壳；生成后固定，迁移时跟 browser-profile/<name> 一起搬。
	Identity   *Identity `json:"identity,omitempty"`
	ImageLimit *int      `json:"image_limit,omitempty"` // 上游给的每日图片上限;nil 且 EntSync>0 表示不限(会员)
	EntSync    float64   `json:"ent_sync,omitempty"`    // 上次同步 entitlements 的时间(unix 秒)
	// ImageBlockedUntil 上游 RISK_DAILY_LIMIT 风控日限额的截止(UTC 次日 0 点);
	// 在此之前生图轮询跳过它。这不是"免费额度用完",不能记进 ImageUsed。
	ImageBlockedUntil time.Time `json:"image_blocked_until,omitempty"`
	// ForceImage 强制参与生图轮询:忽略本地额度与风控挡板。用于"这个号只管生图,
	// 上游拒也让它每次试"的场景(面板「生图:强制」)。
	ForceImage bool `json:"force_image,omitempty"`
	// Quarantine 人工隔离:不进轮询，但保留 token/密码/profile，方便过一段时间再放回。
	// P0 实测 11 个免费号是账号维度低分，换 IP 也救不回来；隔离它们，别占新出口。
	Quarantine bool `json:"quarantine,omitempty"`
	// Weight 加权轮询的权重,1..100,空/0 按 1 处理(平权)。只影响新分配,
	// 不改粘性窗口:同一调用方 10 分钟内仍固定一个号,要让权重真正生效得多调用方。
	// 权重别设太悬殊(建议 2:1~3:1):多号的价值在分散额度与指纹,不是把流量压给单号。
	Weight        int       `json:"weight,omitempty"`
	curWeight     int       // SWRR 的累计值,仅内存;不进 json、重启从 0 开始
	lastAttempt   time.Time // 上次自动登录失败的时间,用于退避
	cooldownUntil time.Time // 账号级冷却:所有能力一起停。只有账号本身失效才该用,日常 429/5xx 走 modelCool
	failStreak    int       // 账号级连续失败次数,决定指数退避档位;一次成功就清零
	// modelCool 按「能力/模型」维度记的冷却(键见 ttsCoolKey / mediaCoolKey)。
	// 这是 429/5xx 的默认落点:上游对某个模型的限流不该把一个还能做别的事的号
	// 整个踢出池子 —— 不能生图,不影响 TTS。
	modelCool   map[string]*modelCool
	creditProbe time.Time // 上次去看它余额有没有恢复的时间
	loginHour   int64     // 自动重登计数的自然小时(unix/3600);跨小时归零
	loginCount  int       // 本小时已尝试的自动重登次数,防止登录接口被反复打
}

// modelCool 一个能力/模型维度上的冷却,与账号级 cooldownUntil 正交。
type modelCool struct {
	until  time.Time // 该维度的冷却截止
	reason string    // 触发原因,面板直接展示
	streak int       // 该维度连续 429 的次数,决定指数退避档位;一次成功清零
}

// ---------------------------------------------------------------- 冷却维度

// ttsBackends 网页 /task 认的合成 backend(见 handleModels)。新增模型记得补这里。
// 目的不是校验(上游会自己拒),而是给冷却键一个封闭的键空间:客户端随手传的
// backend 名不能让冷却表长出无数条目。
// 2026-12-15 上游新增 s3-pro(网页 UI 标"最新");speech-1.5/1.6 虽也接受,但 UI 不展示,先不纳入。
var ttsBackends = map[string]bool{"drama-3": true, "s2.1-pro": true, "s2-pro": true, "s1": true, "s3-pro": true}

// ttsCoolKey 合成按 backend(真实模型)分档:账号在 drama-3 上被限流,
// s2.1-pro 仍可单独试一次,不像账号级冷却那样一刀切。
func ttsCoolKey(backend string) string {
	b := cmp.Or(backend, "drama-3")
	if !ttsBackends[b] {
		b = "other"
	}
	return "tts:" + b
}

// mediaCoolKey 生图/生视频的冷却键:同一账号下每个模型独立计时。
func mediaCoolKey(mode, model string) string {
	mode = cmp.Or(mode, "image")
	if model == "" {
		return mode
	}
	return mode + ":" + model
}

// cloneCoolKey 声音克隆:走的是 /model 与克隆接口,和合成/生图的额度都不是一回事。
const cloneCoolKey = "clone"

// coolLabel 把冷却键写成面板与错误文案里能直接看的中文。
func coolLabel(key string) string {
	switch key {
	case "":
		return "账号"
	case cloneCoolKey:
		return "克隆声音"
	case coolSTT:
		return "语音转文字"
	case coolSep:
		return "音轨拆分"
	case coolVC:
		return "变声"
	case coolSFX:
		return "音效"
	case coolMusic:
		return "音乐生成"
	case coolVD:
		return "声音设计"
	}
	capability, model, ok := strings.Cut(key, ":")
	if !ok {
		capability, model = key, ""
	}
	if model == "other" { // ttsCoolKey 对未知 backend 的归并档
		model = "(其他模型)"
	}
	name := cmp.Or(map[string]string{"tts": "合成", "image": "生图", "video": "生视频"}[capability], capability)
	if model == "" {
		return name
	}
	return name + " " + model
}

// coolingFor 该维度现在是否在冷却。空 key 只判账号级。
func (a *Account) coolingFor(key string, now time.Time) bool {
	if now.Before(a.cooldownUntil) {
		return true
	}
	if key == "" {
		return false
	}
	c := a.modelCool[key]
	return c != nil && now.Before(c.until)
}

// cooldownExpiry 该维度要到什么时候才恢复;零值 = 现在就能用。
// 账号级与该维度同时冷却时取较晚的那个:两个都得等到期。
func (a *Account) cooldownExpiry(key string, now time.Time) time.Time {
	var t time.Time
	if now.Before(a.cooldownUntil) {
		t = a.cooldownUntil
	}
	if key == "" {
		return t
	}
	if c := a.modelCool[key]; c != nil && now.Before(c.until) && (t.IsZero() || c.until.After(t)) {
		t = c.until
	}
	return t
}

// pruneModelCoolLocked 删掉已过期的维度冷却(需持锁)。
// 过期即删的副作用是退避档位一起归零 —— 正是想要的:隔了一天再被限流,从最短档重来。
func (a *Account) pruneModelCoolLocked(now time.Time) {
	for k, c := range a.modelCool {
		if c == nil || !now.Before(c.until) {
			delete(a.modelCool, k)
		}
	}
	if len(a.modelCool) == 0 {
		a.modelCool = nil
	}
}

// modelCoolViews 面板用的维度冷却视图(需持锁);按 key 稳定排序,方便对着日志看。
func (a *Account) modelCoolViews(now time.Time) []map[string]any {
	if len(a.modelCool) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(a.modelCool))
	for k, c := range a.modelCool {
		if c == nil || !now.Before(c.until) {
			continue
		}
		out = append(out, map[string]any{
			"key":     k,
			"label":   coolLabel(k),
			"seconds": max(0, int(time.Until(c.until).Seconds())),
			"reason":  c.reason,
		})
	}
	slices.SortFunc(out, func(x, y map[string]any) int {
		return strings.Compare(x["key"].(string), y["key"].(string))
	})
	return out
}

// WebCred 一次请求用的网页凭证快照;Account 非 nil 表示来自账号库(上游 401 时可重登)。
type WebCred struct {
	Token       string
	UserID      string
	TeamID      string
	WorkspaceID string
	Account     *Account
	// 出口/身份在建快照时一起拷出来：请求期间账号被重新绑定也不会读到半套状态。
	EgressID string
	Identity *Identity
}

// AccountStore 账号库。账号字段的读写都在 mu 内进行,对外只给快照/视图。
type AccountStore struct {
	mu       sync.Mutex
	loginMu  sync.Mutex // 同一时间只开一个登录浏览器
	path     string
	sticky   map[string]stickyPick // 调用方 → 当前账号(见 stickyTTL)
	Accounts []*Account            `json:"accounts"`
}

func NewAccountStore() *AccountStore {
	s := &AccountStore{path: cmp.Or(os.Getenv("ACCOUNTS_FILE"), "accounts.json"), sticky: map[string]stickyPick{}}
	if b, err := os.ReadFile(s.path); err == nil {
		_ = json.Unmarshal(b, s)
	}
	return s
}

func (s *AccountStore) Save() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveLocked()
}

func (s *AccountStore) saveLocked() {
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := s.path + ".tmp"
	err := os.WriteFile(tmp, b, 0o600)
	if err == nil {
		err = os.Rename(tmp, s.path)
	}
	if err != nil {
		logf("保存账号库失败: %v", err)
	}
}

// find 按名字找账号(需持锁)。
func (s *AccountStore) find(name string) *Account {
	for _, a := range s.Accounts {
		if a.Name == name {
			return a
		}
	}
	return nil
}

func (s *AccountStore) Get(name string) *Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.find(name)
}

// Bind 给账号绑定出口并生成/校正身份外壳；egressID 为空表示解绑。
// 一个出口只能绑一个账号：两个账号共用一个 IP，等于替上游建立账号关联，
// 这正是这次改造要切断的东西。绑定前还会检查身份与出口的地理位置是否自洽。
func (s *AccountStore) Bind(name, egressID string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a == nil {
		return nil, fmt.Errorf("账号不存在: %s", name)
	}
	if egressID == "" {
		a.EgressID = ""
		a.Identity = nil
		s.saveLocked()
		return s.view(a), nil
	}
	e := egresses.get(egressID)
	if e == nil {
		return nil, fmt.Errorf("出口不存在: %s", egressID)
	}
	if !e.Enabled {
		return nil, fmt.Errorf("出口 %s 已停用", egressID)
	}
	for _, x := range s.Accounts {
		if x != a && x.EgressID == egressID {
			return nil, fmt.Errorf("出口 %s 已绑定账号 %s；一个出口只能给一个账号", egressID, x.Name)
		}
	}
	if a.Identity == nil {
		a.Identity = newIdentity(a.Name, e)
	} else {
		// 不原地改：并发请求可能正持有旧指针，整体换一份保持一致。
		cp := *a.Identity
		cp.refreshGeolocation(e)
		a.Identity = &cp
	}
	if err := validateIdentity(a.Identity, e); err != nil {
		return nil, err
	}
	a.EgressID = egressID
	s.saveLocked()
	logf("账号 %s 已绑定出口 %s（身份 %s）", name, egressID, identityDigest(a.Identity))
	return s.view(a), nil
}

// Add 新增账号,只取 a 的基础字段:name 为空取邮箱前缀;给了 token 则直接可用。返回存下的快照。
func (s *AccountStore) Add(a Account) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.add(a)
}

func (s *AccountStore) add(a Account) (Account, error) {
	n := &Account{
		Name: cmp.Or(a.Name, strings.SplitN(a.Email, "@", 2)[0]), Email: a.Email, Password: a.Password,
		Provider: a.Provider, TeamID: a.TeamID, WorkspaceID: a.WorkspaceID, Status: "no_token",
	}
	if s.find(n.Name) != nil {
		return Account{}, fmt.Errorf("账号名已存在: %s", n.Name)
	}
	if a.Token != "" {
		setToken(n, a.Token)
	}
	s.Accounts = append(s.Accounts, n)
	return *n, nil
}

// Upsert 用新 token 更新账号,不存在就新建。面板粘贴、书签、本地实例推送都走这里。
func (s *AccountStore) Upsert(a Account) (Account, error) {
	if a.Token == "" {
		return Account{}, errors.New("token 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.find(a.Name)
	if n == nil {
		return s.add(a)
	}
	n.Email, n.TeamID, n.WorkspaceID = cmp.Or(a.Email, n.Email), cmp.Or(a.TeamID, n.TeamID), cmp.Or(a.WorkspaceID, n.WorkspaceID)
	setToken(n, a.Token)
	return *n, nil
}

// Usable 所有可用账号的快照(本地实例启动时整体推送给服务器用)。
func (s *AccountStore) Usable() []Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Account
	for _, a := range s.Accounts {
		if s.usable(a) {
			out = append(out, *a)
		}
	}
	return out
}

func (s *AccountStore) Remove(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := len(s.Accounts)
	s.Accounts = slices.DeleteFunc(s.Accounts, func(a *Account) bool { return a.Name == name })
	s.dropStickyLocked(name)
	return len(s.Accounts) < before
}

// SetProvider 改账号的自动续期方式;账号不存在返回 false。
func (s *AccountStore) SetProvider(name, provider string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a != nil {
		a.Provider = provider
	}
	return a != nil
}

// SetPlan 面板手动指定账号套餐("" = 跟随上游识别, free/plus/pro = 强制)。
// 改完清掉 EntSync,让下一轮刷新重新拉上游额度,避免旧的 ImageLimit 立刻覆盖手选结果。
func (s *AccountStore) SetPlan(name, plan string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a == nil {
		return false
	}
	a.PlanOverride = plan
	a.EntSync = 0
	return true
}

// SetForceImage 强制该号参与生图轮询(忽略额度/风控挡板);账号不存在返回 false。
func (s *AccountStore) SetForceImage(name string, on bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a == nil {
		return false
	}
	a.ForceImage = on
	return true
}

func (s *AccountStore) SetQuarantine(name string, on bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a == nil {
		return false
	}
	a.Quarantine = on
	return true
}

// SetWeight 设置账号在加权轮询里的权重;1 = 平权,最大 100(见 handleAccountPatch 的校验)。
// 权重只影响"下一次分配到谁",不会打断已有的粘性绑定。
func (s *AccountStore) SetWeight(name string, w int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a == nil {
		return false
	}
	a.Weight = w
	return true
}

// Invalidate 上游明确拒绝(401)后丢掉 token,让轮询不再选到它。
func (s *AccountStore) Invalidate(name, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.find(name); a != nil {
		a.Token, a.Exp, a.Status, a.LastError = "", 0, "login_failed", reason
	}
	s.dropStickyLocked(name)
}

// imageDailyLimit 未知套餐的兜底每日图片上限(fish 免费档 3 张/天);上游规则变了改环境变量即可。
func imageDailyLimit() int { return envInt("IMAGE_DAILY_LIMIT", 3) }

// memberImageDailyLimit 会员号(plus/pro)的每日生图上限;0 = 不限。
// 上游 entitlements 对会员给的是 dailyImage.limit=null,默认就按不限走;
// 想给会员号也设一个软上限,面板「设置」里填正数即可。
func memberImageDailyLimit() int { return envIntZero("MEMBER_IMAGE_DAILY_LIMIT", 0) }

// imageLimit 该账号的每日图片上限;0 = 不限。优先级:
//  1. 面板手动指定的套餐(PlanOverride)优先,用于纠正上游识别错误;
//  2. 自动模式以上游 entitlements 为准(免费 3 张 / 会员 null 即不限);
//  3. 还没同步过时按本地兜底:会员不限,其余走 IMAGE_DAILY_LIMIT。
func (a *Account) imageLimit() int {
	switch a.PlanOverride {
	case "free":
		return imageDailyLimit()
	case "plus", "pro":
		return memberImageDailyLimit()
	}
	if a.ImageLimit != nil {
		return *a.ImageLimit
	}
	if a.EntSync > 0 { // 同步过、limit 仍为 null:上游明确不限
		return memberImageDailyLimit()
	}
	if a.Plan == "plus" || a.Plan == "pro" {
		return memberImageDailyLimit()
	}
	return imageDailyLimit()
}

// paidPlan 是否是付费套餐(plus/pro/max)。面板手动指定的 PlanOverride 优先于上游识别结果。
// 生图选号时用来把会员号排在免费号前面:免费号 entitlements 虽标着 3 张/天,
// 但 2026-12-15 实测两个 free 号都被上游 429 RISK_DAILY_LIMIT(complete_payment) 拦在
// generate,先挑会员号能少一轮必然失败的下单。
func (a *Account) paidPlan() bool {
	plan := cmp.Or(a.PlanOverride, a.Plan)
	switch plan {
	case "plus", "pro", "max":
		return true
	}
	return false
}

// dayKey 生图计数的"今天"。固定 UTC,不用容器本地时区。
//
// 理由:上游的日配额与风控限额都按 UTC 日界结算(见 BlockImageToday),本地记账必须
// 用同一把尺子。容器 TZ 是给浏览器指纹用的(跟随出口 IP 所在国),拿它当日界会让
// 额度重置时间随出口漂移 —— 实测 TZ=America/Los_Angeles 时免费额度被推迟到北京
// 16:00 才恢复,比上游晚了 8 小时。
func dayKey(t time.Time) string { return t.UTC().Format("2006-01-02") }

// imageLeft 今天还剩几张;-1 = 不限。只读:跨天时按日期过滤,不改字段(写盘发生在 NoteImageGenerated)。
func (a *Account) imageLeft() int {
	lim := a.imageLimit()
	if lim <= 0 {
		return -1
	}
	used := 0
	if a.ImageDay == dayKey(time.Now()) {
		used = a.ImageUsed
	}
	if left := lim - used; left > 0 {
		return left
	}
	return 0
}

// NoteImageGenerated 成功下单后按张数累计今天的用量;跨天自动重新计数。
func (s *AccountStore) NoteImageGenerated(name string, n int) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a == nil {
		return
	}
	today := dayKey(time.Now())
	if a.ImageDay != today {
		a.ImageDay, a.ImageUsed = today, 0
	}
	a.ImageUsed += n
}

// MarkImageExhausted 上游明确回「今日免费额度用完」时调用:直接把今天记满,
// 生图轮询不再选它(TTS 不受影响 —— 两条额度的口径不同)。
// 会员号(imageLimit=0)不受这个码影响:上游对会员的 dailyImage.limit 是 null。
func (s *AccountStore) MarkImageExhausted(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a == nil {
		return
	}
	lim := a.imageLimit()
	if lim <= 0 {
		return
	}
	a.ImageDay, a.ImageUsed = dayKey(time.Now()), lim
}

// BlockImageToday 上游回 RISK_DAILY_LIMIT(风控日限额)时调用:挡到 UTC 次日 0 点。
// 这个码对会员也会出现(zero-pay 订阅 / IP 聚集),它不占免费额度,不能记 ImageUsed。
func (s *AccountStore) BlockImageToday(name string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a == nil {
		return time.Time{}
	}
	now := time.Now().UTC()
	a.ImageBlockedUntil = time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	return a.ImageBlockedUntil
}

// Penalize 账号级冷却:所有能力一起停。只在"这个号本身不能用了"时才用;
// 上游对某个模型的 429/5xx 请走 PenalizeFor —— 那才是日常路径。
func (s *AccountStore) Penalize(name string, upstream time.Duration, escalate bool) time.Duration {
	return s.penalize(name, "", upstream, escalate, "")
}

// PenalizeFor 只冷却某个能力/模型(键见 ttsCoolKey / mediaCoolKey),其余维度照常可选。
// 语义与 Penalize 一致:基数 ACCOUNT_COOLDOWN_SECONDS,连续 429 指数退避、5xx 不升级档位,
// 上游 Retry-After 是下限,本地封顶 ACCOUNT_COOLDOWN_MAX_SECONDS / 24h。
// reason 只用于面板展示,可以给上游状态码或错误码。
func (s *AccountStore) PenalizeFor(name, key string, upstream time.Duration, escalate bool, reason string) time.Duration {
	return s.penalize(name, key, upstream, escalate, reason)
}

func (s *AccountStore) penalize(name, key string, upstream time.Duration, escalate bool, reason string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a == nil {
		return 0
	}
	now := time.Now()
	ceiling := accountCooldownMax()
	d := accountCooldown()

	// 选定要记在哪一档:空 key 是账号级,其余是对应模型自己的台账。
	until, streak := &a.cooldownUntil, &a.failStreak
	var cool *modelCool
	if key != "" {
		a.pruneModelCoolLocked(now) // 上一轮冷却若已过期,档位随之归零,这次从最短档重来
		if a.modelCool == nil {
			a.modelCool = map[string]*modelCool{}
		}
		if cool = a.modelCool[key]; cool == nil {
			cool = &modelCool{}
			a.modelCool[key] = cool
		}
		until, streak = &cool.until, &cool.streak
		cool.reason = reason
	}

	if escalate && *streak < 6 {
		*streak = *streak + 1
	}
	for i := 1; i < *streak; i++ {
		d *= 2
		if d >= ceiling {
			d = ceiling
			break
		}
	}
	// 抖动只加在本地退避上;上游给的 Retry-After 是下限,不能被抖短。
	d = jitterDuration(d, 20)
	if d > ceiling {
		d = ceiling
	}
	if upstream > d {
		d = upstream
	}
	if d > 24*time.Hour { // 兜底,防止异常的超长 Retry-After 把账号停死
		d = 24 * time.Hour
	}
	*until = now.Add(d)
	if key == "" {
		// 账号级冷却要解除所有绑定;模型级不解除 —— 同一个调用方下次换个模型
		// 仍可留在原号上,选号时会因为 pool 里没有这个号而自动改投(见 pick)。
		s.dropStickyLocked(name)
	}
	return d
}

// Success 账号级成功:账号确实能用,账号级冷却、退避档位与所有维度冷却一并清零。
func (s *AccountStore) Success(name string) { s.success(name, "") }

// SuccessFor 某个维度成功:只清这一档(以及账号级档位),不动其他维度 ——
// 生图成功不该把"合成正被限流"的记忆抹掉,否则下一次合成还要再撞一次 429。
func (s *AccountStore) SuccessFor(name, key string) { s.success(name, key) }

func (s *AccountStore) success(name, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a == nil {
		return
	}
	a.failStreak = 0
	a.cooldownUntil = time.Time{}
	if key == "" {
		a.modelCool = nil
		return
	}
	delete(a.modelCool, key)
}

// ClearCooldown 手动解除一个账号的冷却与退避档位(面板「清除冷却」)。
// 账号不存在返回 false。冷却只存内存,重启也会清,但面板不该逼用户重启。
func (s *AccountStore) ClearCooldown(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a == nil {
		return false
	}
	a.failStreak = 0
	a.cooldownUntil = time.Time{}
	a.modelCool = nil
	return true
}

// Thaw 手动解冻:清冷却(账号级 + 所有模型级)、退避档位、当天生图计数、风控日限额与"额度用完"标记。
// 面板「解冻」用 —— 号池里任何一个"被跳过"的状态都该有一个人工出口。
func (s *AccountStore) Thaw(name string) bool {
	s.mu.Lock()
	a := s.find(name)
	if a == nil {
		s.mu.Unlock()
		return false
	}
	a.failStreak = 0
	a.cooldownUntil = time.Time{}
	a.modelCool = nil
	a.ImageDay, a.ImageUsed = "", 0
	a.ImageBlockedUntil = time.Time{}
	a.CreditOut = nil
	a.EntSync = 0 // 下次刷新重新拉上游真实额度
	s.mu.Unlock()
	s.Save()
	return true
}

// SetCreditOut 上游说额度用完(402)时调用:记下此刻余额,合成的轮询从此跳过它;用 X-Account 指定名字的请求不受影响。
func (s *AccountStore) SetCreditOut(name string, bal float64) {
	s.mu.Lock()
	if a := s.find(name); a != nil {
		a.CreditOut, a.creditProbe = &bal, time.Now()
	}
	s.dropStickyLocked(name)
	s.mu.Unlock()
	s.Save()
}

// CreditBack 余额比用完时多了(下个月发了额度,或充了值)就把账号放回轮询;放回了返回 true。
func (s *AccountStore) CreditBack(name string, bal float64) bool {
	s.mu.Lock()
	a := s.find(name)
	back := a != nil && a.CreditOut != nil && bal > *a.CreditOut
	if back {
		a.CreditOut = nil
	}
	s.mu.Unlock()
	if back {
		s.Save()
	}
	return back
}

// entSyncEvery 上游套餐/额度同步周期。每日额度变化不频繁,一小时一次足够。
const entSyncEvery = time.Hour

// entDue 距上次同步超过周期的可用账号凭证快照;取出即记为已同步。
func (s *AccountStore) entDue() []*WebCred {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := float64(time.Now().Unix())
	var out []*WebCred
	for _, a := range s.Accounts {
		if a.Quarantine || !s.usable(a) || (a.EntSync > 0 && now-a.EntSync < entSyncEvery.Seconds()) {
			continue
		}
		a.EntSync = now
		out = append(out, s.credOf(a))
	}
	return out
}

// SyncEntitlements 拉上游的套餐与每日图片额度写回账号。会员的 dailyImage.limit 是 null,
// 表示不限 —— 不能再用本地写死的 3 张去卡它;免费号以 limit=3 为准。
func (s *AccountStore) SyncEntitlements(cred *WebCred) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	status, body, err := mediaEntitlements(ctx, cred)
	if err != nil {
		return err
	}
	if status != 200 {
		return fmt.Errorf("HTTP %d", status)
	}
	var d struct {
		Plan       string `json:"plan"`
		DailyImage struct {
			Limit *int `json:"limit"`
			Used  int  `json:"used"`
		} `json:"dailyImage"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(cred.Account.Name)
	if a == nil {
		return nil
	}
	if d.Plan == "free" && d.DailyImage.Limit == nil {
		// 接口没给 limit:免费号按本地兜底,不能误判成不限
		lim := imageDailyLimit()
		a.ImageLimit = &lim
	} else {
		a.ImageLimit = d.DailyImage.Limit
	}
	a.Plan = d.Plan
	a.ImageDay = dayKey(time.Now())
	a.ImageUsed = d.DailyImage.Used
	return nil
}

// creditProbes 额度用完、且距上次看余额已过 creditProbeEvery 的账号的凭证快照;取出即记为已看。
func (s *AccountStore) creditProbes() []*WebCred {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*WebCred
	for _, a := range s.Accounts {
		if a.Quarantine {
			continue
		}
		if a.CreditOut != nil && a.Token != "" && time.Since(a.creditProbe) >= creditProbeEvery {
			a.creditProbe = time.Now()
			out = append(out, &WebCred{Token: a.Token, UserID: a.UserID, TeamID: a.TeamID, WorkspaceID: a.WorkspaceID, Account: a})
		}
	}
	return out
}

// setToken 写入新 token 并标记可用(需持锁)。
func setToken(a *Account, token string) {
	a.Token, a.Exp, a.Status = token, jwtExp(token), "ok"
	a.LastLogin, a.LastCheck, a.LastError = float64(time.Now().Unix()), 0, ""
}

// usable 有 token 且(带过期时间的话)还没到期(需持锁);不透明 token 失效时由 Verify/401 处理清掉。
func (s *AccountStore) usable(a *Account) bool {
	return a.Token != "" && (a.Exp == 0 || a.Exp-float64(time.Now().Unix()) > 30)
}

// egressReady 绑定的出口现在能不能用。未绑定的账号返回 true（沿用默认出口）。
// 与 forCred 的严格判定保持一致：缺失/停用/探针失败都不参与轮询。
func (s *AccountStore) egressReady(a *Account) bool {
	if a.EgressID == "" {
		return true
	}
	e := egresses.Get(a.EgressID)
	if e == nil || !e.Enabled {
		return false
	}
	return e.LastCheck == 0 || e.Healthy
}

// errNoEgressAccount 有账号，但它们绑定的出口都不可用。与“没账号”区分开，
// 让调用方知道是出口侧故障而不是密钥/账号问题。
var errNoEgressAccount = errors.New("可用账号绑定的出口都不可用，检查出口探针或先解绑")

// Pick 选择账号:指定名字 > 可用账号轮询;spend=true(合成这种花套餐额度的请求)时轮询跳过额度用完的。
// 返回的是快照,可在锁外使用。不带冷却维度 key:只受账号级冷却影响。
func (s *AccountStore) Pick(name string, spend bool) (*WebCred, error) {
	return s.pick("", name, spend, false, "")
}

// PickImage 给生图用:在 Pick 基础上再跳过「今天免费额度用完」的号。
// 显式指定 name 时不拦(可能是会员号,额度口径不同,交给上游判)。
func (s *AccountStore) PickImage(name string) (*WebCred, error) {
	return s.pick("", name, true, true, "")
}

// PickFor 带调用方粘性 + 冷却维度:同一个 affinity 在 stickyTTL 内固定用同一个号,
// 只有它不可用/在该维度冷却/被换掉时才重新分配。key 为空时只看账号级冷却(只读查询用)。
func (s *AccountStore) PickFor(affinity, name string, spend, image bool, key string) (*WebCred, error) {
	return s.pick(affinity, name, spend, image, key)
}

// coolingError 所有账号都在冷却:告诉调用方最早什么时候能恢复,而不是硬挑一个继续打。
// key 非空表示挡路的是"这个模型对这个号都限流",而不是整池没号 —— 换模型可能立刻可用。
type coolingError struct {
	retryAfter time.Duration
	key        string
}

func (e *coolingError) Error() string {
	what := "所有账号都在冷却"
	if e.key != "" {
		what = fmt.Sprintf("所有可用账号都在「%s」上冷却(其他模型不受影响)", coolLabel(e.key))
	}
	if e.retryAfter <= 0 {
		return what + ",稍后再试"
	}
	return fmt.Sprintf("%s,约 %s 后恢复", what, e.retryAfter.Round(time.Second))
}

// errNoImageQuota 所有可用账号今天的生图额度都已用完。这是当日确定性事实,重试无用,
// 也不该按鉴权失败(401)回给调用方。文案由 poolEmptyError 现拼(要带上其他阻塞原因),
// 这里只用于分类。
var errNoImageQuota = errors.New("可用账号今天的生图额度都用完了")

// errAllQuarantined 池子空是因为号都被人工隔离 —— 不会自动恢复,必须人点「放回」。
var errAllQuarantined = errors.New("可用账号都被人工隔离了")

// errNoUsableAccount 池子里一个能用的号都没有,且不是隔离/出口/额度能解释的
// (通常是没登录、token 失效或套餐余额用完)。
var errNoUsableAccount = errors.New("没有可用账号:用 X-Account 指定账号、X-Fish-Web-Token 直接给 token,或先添加账号并登录")

// poolEmptyError 池子为空的完整解释。kind 决定 errors.Is 的分类与 HTTP 状态码,
// causes 把每个阻塞原因和数量都列出来。
//
// 为什么不能只报一个数字:线上出现过 16 个号里 13 个被人工隔离、1 个套餐余额用完,
// 却回「生图额度都用完了」——调用方按额度去等第二天,真正该做的是点「放回」。
type poolEmptyError struct {
	kind   error
	causes []string
}

func (e *poolEmptyError) Error() string {
	var head string
	switch e.kind {
	case errAllQuarantined:
		head = "可用账号都被人工隔离了;在面板「放回」或加新号"
	case errNoEgressAccount:
		head = "可用账号绑定的出口都不可用,检查出口探针或先解绑"
	case errNoUsableAccount:
		head = errNoUsableAccount.Error()
	default:
		head = fmt.Sprintf("可用账号今天的生图额度都用完了(当前上限 %d 张/天/号);用 X-Account 指定会员号,或明天再试", imageDailyLimit())
	}
	if len(e.causes) == 0 {
		return head
	}
	return head + "。当前阻塞:" + strings.Join(e.causes, "、")
}

// Unwrap 让老的 errors.Is(err, errNoImageQuota) 判断继续成立,不必逐个改调用点。
func (e *poolEmptyError) Unwrap() error { return e.kind }

func findAccount(pool []*Account, name string) *Account {
	for _, a := range pool {
		if a.Name == name {
			return a
		}
	}
	return nil
}

func (s *AccountStore) credOf(a *Account) *WebCred {
	return &WebCred{
		Token: a.Token, UserID: a.UserID, TeamID: a.TeamID, WorkspaceID: a.WorkspaceID,
		Account: a, EgressID: a.EgressID, Identity: a.Identity,
	}
}

// swrrPick 平滑加权轮询(nginx 的 smooth weighted round-robin):
// 每轮 current += weight,选 current 最大的,选中者 current -= 总权重。
// 权重全为 1 时退化成顺序轮转,与旧的纯 RR 等价。
//
// 与纯 RR 的差别只在"分配到谁":冷却/隔离/额度/出口这些过滤仍由 pick 先做完,
// 被过滤掉的号不在 pool 里,它的权重自然不参与本轮分配 —— 不需要额外重新归一。
// 池成员变化后比例会在若干次选号内收敛,长期比例仍等于权重比。
//
// 调用方必须持有 AccountStore.mu;pool 必须非空。
func swrrPick(pool []*Account) *Account {
	total := 0
	var best *Account
	for _, x := range pool {
		w := x.Weight
		if w <= 0 { // 账号库被手改成 0/负数时按平权处理,不能让它永远选不中
			w = 1
		}
		x.curWeight += w
		total += w
		if best == nil || x.curWeight > best.curWeight {
			best = x
		}
	}
	best.curWeight -= total
	return best
}

func (s *AccountStore) pick(affinity, name string, spend, image bool, key string) (*WebCred, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var a *Account
	if name != "" {
		if a = s.find(name); a == nil {
			return nil, fmt.Errorf("账号不存在: %s", name)
		}
		if a.Token == "" {
			return nil, fmt.Errorf("账号 %s 还没有 token,先登录或粘贴一个", name)
		}
		return s.credOf(a), nil
	}

	var pool, cooling []*Account
	// 每个过滤维度单独计数:空池时全部列出来。只报一个原因会把排障方向带偏。
	var quotaOut, egressOut, quarantined, creditOut, unusable int
	now := time.Now()
	for _, x := range s.Accounts {
		if !s.usable(x) {
			unusable++
			continue
		}
		if spend && x.CreditOut != nil {
			creditOut++
			continue
		}
		if x.Quarantine {
			quarantined++
			continue
		}
		if !s.egressReady(x) {
			// 绑定的出口缺失/停用/探针失败：这个号现在打不通，先跳过，
			// 别让它把整次请求变成 503（其他出口的号还在）。
			egressOut++
			continue
		}
		if image && !x.ForceImage && (x.imageLeft() == 0 || now.Before(x.ImageBlockedUntil)) {
			// 今天免费张数已用完,或上游风控日限额未解:留给 TTS 和其他号
			quotaOut++
			continue
		}
		x.pruneModelCoolLocked(now) // 顺手清过期条目,map 不会只增不减
		if x.coolingFor(key, now) {
			cooling = append(cooling, x)
		} else {
			pool = append(pool, x)
		}
	}
	if len(pool) == 0 {
		if len(cooling) > 0 {
			// 都在冷却就硬挑一个等于冷却形同虚设,还会继续打刚被拒的号;让调用方按 Retry-After 退避。
			earliest := cooling[0].cooldownExpiry(key, now)
			// 原因归属:只要有一个号是被账号级冷却挡的,就不能把结论说成"这个模型在冷却"
			// —— 那种情况下换模型也没用,文案必须让调用方等,而不是换模型重试。
			onlyAccountLevel := true
			for _, x := range cooling {
				if !now.Before(x.cooldownUntil) {
					onlyAccountLevel = false
				}
				if t := x.cooldownExpiry(key, now); t.Before(earliest) {
					earliest = t
				}
			}
			errKey := key
			if onlyAccountLevel {
				errKey = ""
			}
			return nil, &coolingError{retryAfter: time.Until(earliest), key: errKey}
		}
		// 主因按"最需要人手动处理"排序:隔离(必须点放回)> 出口(修探针或解绑)
		// > 当天额度(等 UTC 日界)> 通用(补 token / 充值)。
		var causes []string
		add := func(n int, what string) {
			if n > 0 {
				causes = append(causes, fmt.Sprintf("%d 个%s", n, what))
			}
		}
		add(unusable, "未登录或 token 失效")
		add(creditOut, "套餐余额用完")
		add(quarantined, "被人工隔离")
		add(egressOut, "绑定的出口不可用")
		add(quotaOut, "当天生图额度用完")

		kind := errNoUsableAccount
		switch {
		case quarantined > 0:
			kind = errAllQuarantined
		case egressOut > 0:
			kind = errNoEgressAccount
		case quotaOut > 0:
			kind = errNoImageQuota
		}
		return nil, &poolEmptyError{kind: kind, causes: causes}
	}

	// 生图优先用会员号(plus/pro/max):免费号的 entitlements 虽然写着 3 张/天,
	// 但 2026-12-15 实测两个 free 号都被上游 RISK_DAILY_LIMIT(complete_payment) 拦在
	// generate 阶段。池里只要有可用会员号就先选会员号;没有会员号时才退回免费号
	// (此时上游多半仍会拒,但错误语义由 media.go 照实透传/挡当天)。
	// ForceImage 的号是明确要求"只管生图、被拒也每次试"的,不参与这个收窄。
	if image && len(pool) > 1 {
		paid := make([]*Account, 0, len(pool))
		for _, x := range pool {
			if x.ForceImage || x.paidPlan() {
				paid = append(paid, x)
			}
		}
		if len(paid) > 0 {
			pool = paid
		}
	}

	// 账号粘性:同一个调用方沿用上次的号,避免"每请求换号"这种非真人模式。
	// TTL 是绝对的(命中不续期),到点就重新轮询,免得多账号里只有一个长期干活。
	if affinity != "" {
		if v, ok := s.sticky[affinity]; ok && now.Before(v.until) {
			if a = findAccount(pool, v.name); a != nil {
				return s.credOf(a), nil
			}
		}
	}

	a = swrrPick(pool)
	if affinity != "" {
		if s.sticky == nil {
			s.sticky = map[string]stickyPick{}
		}
		if len(s.sticky) >= 1024 { // 顺手清掉过期的,防止长期运行无限增长
			for k, v := range s.sticky {
				if now.After(v.until) {
					delete(s.sticky, k)
				}
			}
		}
		s.sticky[affinity] = stickyPick{name: a.Name, until: now.Add(stickyTTL)}
	}
	return s.credOf(a), nil
}

// dropStickyLocked 把绑定到某个账号的调用方全部解绑(需持锁);账号被冷却/失效/删除时用。
func (s *AccountStore) dropStickyLocked(name string) {
	for k, v := range s.sticky {
		if v.name == name {
			delete(s.sticky, k)
		}
	}
}

// Stats 账号总数与可用数。
func (s *AccountStore) Stats() (total, usable int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.Accounts {
		if s.usable(a) {
			usable++
		}
	}
	return len(s.Accounts), usable
}

// View 单个账号的对外视图(不暴露密码和 token 明文);账号不存在时返回空视图。
func (s *AccountStore) View(name string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.find(name); a != nil {
		return s.view(a)
	}
	return map[string]any{}
}

func (s *AccountStore) Views() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, 0, len(s.Accounts))
	for _, a := range s.Accounts {
		out = append(out, s.view(a))
	}
	return out
}

func (s *AccountStore) view(a *Account) map[string]any {
	now := time.Now()
	a.pruneModelCoolLocked(now)
	v := map[string]any{
		"name": a.Name, "email": a.Email, "has_password": a.Password != "", "provider": a.Provider,
		"status": a.Status, "usable": s.usable(a), "credit_out": a.CreditOut != nil, "last_error": a.LastError, "user_id": a.UserID,
		"image_left": a.imageLeft(), "image_limit": a.imageLimit(), // image_limit=0 表示不限(会员)
		"plan": a.Plan, "plan_override": a.PlanOverride,
		"force_image":           a.ForceImage,
		"weight":                max(1, a.Weight),                                   // 面板/接口统一看到有效权重,0 也显示 1
		"cooldown_seconds":      max(0, int(time.Until(a.cooldownUntil).Seconds())), // 账号级:所有能力一起停
		"model_cooldowns":       a.modelCoolViews(now),                              // 按模型/能力隔离的冷却
		"image_blocked_seconds": max(0, int(time.Until(a.ImageBlockedUntil).Seconds())),
		"team_id":               a.TeamID, "workspace_id": a.WorkspaceID,
		"expires_at": rfc3339(a.Exp), "last_login": rfc3339(a.LastLogin), "last_check": rfc3339(a.LastCheck),
		"egress_id": a.EgressID, "identity": identityDigest(a.Identity), "egress_ok": s.egressReady(a),
		"quarantine":   a.Quarantine,
		"seconds_left": nil, "token_preview": "",
	}
	if a.Token != "" {
		v["token_preview"] = a.Token[:min(8, len(a.Token))] + "…"
	}
	if a.Token != "" && a.Exp > 0 {
		v["seconds_left"] = int(a.Exp - float64(time.Now().Unix())) // 负数 = 已过期
	}
	return v
}

// rfc3339 把 unix 秒转成 UTC 时间串;0 返回 nil。
func rfc3339(ts float64) any {
	if ts <= 0 {
		return nil
	}
	return time.Unix(int64(ts), 0).UTC().Format(time.RFC3339)
}

// ---------------------------------------------------------------- 验证 / 登录 / 续期

// Verify 向上游验证账号的 token:通过就记下 user_id、邮箱和验证时间;上游 401 就丢掉 token。
// 网络错误不改状态。返回验证后的快照。
func (s *AccountStore) Verify(name string) (Account, error) {
	a := s.Get(name)
	if a == nil {
		return Account{}, fmt.Errorf("账号不存在: %s", name)
	}
	s.mu.Lock()
	cred := &WebCred{Token: a.Token, TeamID: a.TeamID, WorkspaceID: a.WorkspaceID}
	s.mu.Unlock()
	if cred.Token == "" {
		return *a, errors.New("没有 token")
	}
	id, email, err := whoami(cred)
	s.mu.Lock()
	switch {
	case err == nil:
		a.UserID, a.LastCheck, a.Status, a.LastError = id, float64(time.Now().Unix()), "ok", ""
		if a.Email == "" || strings.HasPrefix(a.Email, "manual-") {
			a.Email = email
		}
	case errors.Is(err, errTokenInvalid):
		a.Token, a.Exp, a.Status, a.LastError = "", 0, "login_failed", "token 已失效(上游 401)"
	}
	snap := *a
	s.mu.Unlock()
	if err == nil || errors.Is(err, errTokenInvalid) {
		s.Save()
	}
	return snap, err
}

// Login 登录并把结果写回账号库:interactive=true 弹窗人工,否则按账号的续期方式/密码自动登录。
func (s *AccountStore) Login(name string, interactive bool) (string, error) {
	a := s.Get(name)
	if a == nil {
		return "", fmt.Errorf("账号不存在: %s", name)
	}
	s.mu.Lock()
	acc := *a // 快照,锁外用
	s.mu.Unlock()
	var token string
	var err error
	switch {
	case !hasBrowser:
		err = errors.New("这台机器没有 Chrome/Edge,不能登录;请在本地电脑登录后把 token 推送或粘贴过来")
	case loginDisabled && interactive:
		// 容器里没有显示器,弹窗登录开不了;但 OAuth 无头续期(default 分支)仍然可用
		err = errors.New("服务器模式(DISABLE_LOGIN=1)没有显示器,打不开登录窗口;" +
			"请用面板的书签更新 token,或在本地电脑登录一次后把 browser-profile/<账号名> 拷到服务器," +
			"并把账号续期方式设为 github/google,之后服务器就能自动续期")
	case !interactive && loginDisabled && acc.Provider == "" && acc.Password == "":
		err = errors.New("没有 token 也没有续期方式:先用面板书签更新 token," +
			"或在本地电脑登录一次并把 browser-profile/<账号名> 拷过来、把续期方式设为 github/google")
	case !interactive && acc.Password == "" && acc.Provider == "":
		err = errors.New("没有密码也没设续期方式,无法自动登录,请改用弹窗登录")
	default:
		// 自动重登是风控评分最严的动作,不能因为 token 反复被拒就无限重试:
		// 每号每小时最多 3 次,失败后还要过 retryGap 才再排队(见 due)。
		// interactive(面板里人点「远程登录」)不受这个上限约束。
		if !interactive && !s.noteLoginAttempt(acc.Name) {
			err = errors.New("本小时自动重登次数已达上限(3 次),先停一会儿;确认账号/密码/代理没问题后再试")
			break
		}
		s.loginMu.Lock()
		token, err = loginViaBrowser(acc, interactive)
		s.loginMu.Unlock()
	}
	s.mu.Lock()
	if err != nil {
		a.Status, a.LastError, a.lastAttempt = "login_failed", err.Error(), time.Now()
	} else {
		setToken(a, token)
	}
	s.mu.Unlock()
	if err != nil {
		s.Save()
		return "", err
	}
	snap, _ := s.Verify(name) // 顺便拿 user_id;Verify 自己会 Save
	go pushToken(snap)
	return token, nil
}

// due 需要自动重登的账号:能自动登录(有密码或设了续期方式)、没有 token 或(JWT)临期、且距上次失败已过退避时间。
func (s *AccountStore) due() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for _, a := range s.Accounts {
		if a.Quarantine {
			continue
		}
		if (a.Password != "" || a.Provider != "") && time.Since(a.lastAttempt) >= retryGap &&
			(a.Token == "" || (a.Exp > 0 && a.Exp-float64(time.Now().Unix()) <= float64(refreshMargin))) {
			names = append(names, a.Name)
		}
	}
	return names
}

// noteLoginAttempt 记一次自动重登;超过每小时上限返回 false(需自行持有 s.mu 之外的调用点)。
func (s *AccountStore) noteLoginAttempt(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.find(name)
	if a == nil {
		return false
	}
	hour := time.Now().Unix() / 3600
	if a.loginHour != hour {
		a.loginHour, a.loginCount = hour, 0
	}
	if a.loginCount >= 3 {
		return false
	}
	a.loginCount++
	return true
}

// stableJitter 由名字派生一个稳定的偏移量,用来错开各账号的巡检时间;
// 用哈希而不是随机数,是为了让同一个号每次偏移一致,不会因为反复随机而迟迟轮不到。
func stableJitter(name string, span int64) int64 {
	if span <= 0 {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return int64(h.Sum32() % uint32(span))
}

// staleChecks 有 token 但太久没向上游验证过的账号。
func (s *AccountStore) staleChecks() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	now := time.Now().Unix()
	for _, a := range s.Accounts {
		if a.Quarantine {
			continue
		}
		every := int64(verifyEvery())
		// 每个号错开最多 1/6 个周期:避免每 10 分钟同一秒齐刷刷打一波 /user/self。
		every += stableJitter(a.Name, max(every/6, 1))
		if a.Token != "" && float64(now)-a.LastCheck >= float64(every) {
			names = append(names, a.Name)
		}
	}
	return names
}

// RefreshLoop 后台协程:定期验证 token 是否还有效,失效/缺失的账号能自动登录的就重登。
func (s *AccountStore) RefreshLoop() {
	for range time.Tick(time.Duration(checkInterval) * time.Second) {
		// 出口熔断改成按账号各自的出口判断：被挑战的号这次验证自然失败并记日志，
		// 其他出口的号照常巡检，不再被一个坏出口连坐。

		for _, name := range s.staleChecks() {
			if _, err := s.Verify(name); err != nil {
				logf("账号 %s 的 token 验证: %v", name, err)
			}
		}
		for _, c := range s.creditProbes() { // 额度用完的号:看一眼余额,涨回来了就放回轮询
			if bal, ok := packageBalance(c); ok && s.CreditBack(c.Account.Name, bal) {
				logf("账号 %s 余额涨回 %.0f,放回轮询", c.Account.Name, bal)
			}
		}
		for _, c := range s.entDue() { // 同步套餐与每日生图额度:会员 limit=null 不限,免费号 limit=3
			if err := s.SyncEntitlements(c); err != nil {
				logf("账号 %s 同步生图额度失败: %v", c.Account.Name, err)
			}
		}
		if !hasBrowser {
			continue // 服务器(没浏览器)只做验证、踢掉死 token,不自动登录
		}
		for _, name := range s.due() {
			logf("账号 %s 没有可用 token,自动重登", name)
			if _, err := s.Login(name, false); err != nil {
				logf("账号 %s 自动登录失败: %v", name, err)
			}
		}
	}
}

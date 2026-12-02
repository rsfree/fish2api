// 请求节奏与出口保护(P0 反封控)。
//
// 三件事:
//  1. throttle:每个账号一个闸门 —— 并发上限 + 最小请求间隔 + 抖动 + 有界排队。
//     目的不是"限速"本身,而是把"同一 token 瞬间并发"改成接近真人的节奏;
//  2. egress:上游回 Cloudflare 挑战页时全局暂停出站,避免继续撞已经盯上我们的出口;
//  3. retryAfter:冷却时长优先听上游的 Retry-After,再按本地指数退避兜底。
//
// 可调参数(环境变量,现读):
//
//	ACCOUNT_MAX_CONCURRENCY      每账号同时在途请求数,默认 0(不限)
//	ACCOUNT_MIN_INTERVAL_MS      同一账号两次请求的最小间隔,默认 0(不间隔)
//	ACCOUNT_JITTER_PCT           间隔抖动百分比,默认 30(仅当间隔 > 0 时生效)
//	ACCOUNT_QUEUE_TIMEOUT_SECONDS 排队超过多久直接回 429,默认 25s
//	ACCOUNT_STICKY               1=同一调用方 10 分钟内固定用同一个号;0=纯轮询
//	EGRESS_PAUSE_SECONDS         遇到挑战页后全局暂停多久,默认 60s
//
// 默认放开的理由:线上真实瓶颈是上游的日配额(FREE_IMAGE_DAILY_LIMIT_REACHED /
// RISK_DAILY_LIMIT),不是瞬时并发;事先限速挡不住日配额,只会把吞吐压到单号
// ~25 单/分钟。放开后由冷却(accounts.go 的 PenalizeFor,按模型维度)在上游真回
// 429 时兜底 —— 只停出事的那一个模型,同号的其他能力照常。
// 需要恢复旧节奏时把两个环境变量设回 1 / 1200 即可,不用改代码。
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------------------------------------------------------------- 节奏闸门

// accountMaxConcurrency 0 = 不限并发(闸门退化为空操作)。
func accountMaxConcurrency() int { return envIntZero("ACCOUNT_MAX_CONCURRENCY", 0) }

// accountMinInterval 0 = 不排间隔;非 0 时恢复"先占时间片再睡"的节奏控制。
func accountMinInterval() time.Duration {
	return time.Duration(envIntZero("ACCOUNT_MIN_INTERVAL_MS", 0)) * time.Millisecond
}

func accountJitterPct() int { return envIntZero("ACCOUNT_JITTER_PCT", 30) }

func accountQueueTimeout() time.Duration {
	return time.Duration(envInt("ACCOUNT_QUEUE_TIMEOUT_SECONDS", 25)) * time.Second
}

// errAccountBusy 排队超过上限。调用方应回 429 + Retry-After,而不是继续往上打。
type errAccountBusy struct{ retryAfter time.Duration }

func (e *errAccountBusy) Error() string {
	return "账号请求排队超时,稍后再试"
}

// accountGate 一个账号(或一个裸 token)的节奏闸门。
// sem 控制同时在途数,sem == nil 表示不限并发;next 记录下一个可发起请求的时间点,
// 间隔为 0 时不排队,直接放行。
type accountGate struct {
	sem      chan struct{}
	mu       sync.Mutex
	next     time.Time
	interval time.Duration // 0 = 读环境变量;测试用
	jitter   int           // 0 = 读环境变量;测试用
	queue    time.Duration // 0 = 读环境变量;测试用
}

func newAccountGate(concurrency int) *accountGate {
	if concurrency < 1 {
		return &accountGate{} // 不限并发
	}
	return &accountGate{sem: make(chan struct{}, concurrency)}
}

func (g *accountGate) step() time.Duration {
	d, p := g.interval, g.jitter
	if d == 0 {
		d = accountMinInterval()
	}
	if p == 0 {
		p = accountJitterPct()
	}
	return jitterDuration(d, p)
}

// acquire 拿到一个在途名额,并把本次请求排到合适的发起时间;release 必须调用且可重复调用。
// 不限并发且不排间隔时是无锁空操作,由冷却负责阻挡真正被上游拒绝的账号。
func (g *accountGate) acquire(ctx context.Context) (release func(), err error) {
	if g.sem == nil && g.step() <= 0 {
		return func() {}, nil
	}
	if g.sem != nil {
		queue := g.queue
		if queue == 0 {
			queue = accountQueueTimeout()
		}
		timer := time.NewTimer(queue)
		defer timer.Stop()
		select {
		case g.sem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, &errAccountBusy{retryAfter: time.Second}
		}
	}

	// 先占时间片再睡:并发进来的请求会依次得到 now、now+step、now+2*step……,
	// 不会因为同时醒来而一起打出去。
	g.mu.Lock()
	at := g.next
	if now := time.Now(); at.Before(now) {
		at = now
	}
	g.next = at.Add(g.step())
	g.mu.Unlock()

	if wait := time.Until(at); wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			if g.sem != nil {
				<-g.sem // 还没返回 release,自己把名额还回去
			}
			return nil, ctx.Err()
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if g.sem != nil {
				<-g.sem
			}
		})
	}, nil
}

type gateRegistry struct {
	mu sync.Mutex
	m  map[string]*accountGate
}

var gates = &gateRegistry{m: map[string]*accountGate{}}

func (r *gateRegistry) forKey(key string) *accountGate {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[string]*accountGate{}
	}
	g := r.m[key]
	if g == nil {
		g = newAccountGate(accountMaxConcurrency())
		r.m[key] = g
	}
	return g
}

// gateKey 闸门按账号名隔离;裸 token(X-Fish-Web-Token)按 token 哈希隔离,避免同一把 token 绕过节奏。
func gateKey(cred *WebCred) string {
	if cred.Account != nil {
		return "acct:" + cred.Account.Name
	}
	sum := sha256.Sum256([]byte(cred.Token))
	return "token:" + hex.EncodeToString(sum[:6])
}

// affinityOf 账号粘性的键:优先用调用方 API key,没有就退回来源 IP。
// 同一把 key 在一段时间内固定用同一个号,避免"一个客户端每请求换一个账号"这种非真人模式。
func affinityOf(r *http.Request) string {
	if k := requestKey(r); k != "" {
		sum := sha256.Sum256([]byte(k))
		return "key:" + hex.EncodeToString(sum[:8])
	}
	ip := r.Header.Get("X-Forwarded-For")
	if i := strings.IndexByte(ip, ','); i >= 0 {
		ip = ip[:i]
	}
	ip = strings.TrimSpace(ip)
	if ip == "" {
		ip, _, _ = net.SplitHostPort(r.RemoteAddr)
	}
	if ip == "" {
		return ""
	}
	return "ip:" + ip
}

// jitterDuration 给 d 加 ±pct% 的随机抖动;pct<=0 或 d<=0 时原样返回。
func jitterDuration(d time.Duration, pct int) time.Duration {
	if d <= 0 || pct <= 0 {
		return d
	}
	delta := int64(d) * int64(pct) / 100
	if delta <= 0 {
		return d
	}
	return d + time.Duration(rand.Int64N(2*delta+1)-delta)
}

// ---------------------------------------------------------------- 出口保护

var (
	egressUntil atomic.Int64 // unix nano;之前一律不发上游请求
)

func egressPause() time.Duration {
	return time.Duration(envInt("EGRESS_PAUSE_SECONDS", 60)) * time.Second
}

// egressBlocked 距离恢复还有多久;0 表示可以发。
func egressBlocked() time.Duration {
	if d := time.Until(time.Unix(0, egressUntil.Load())); d > 0 {
		return d
	}
	return 0
}

// blockEgress 暂停出站,返回实际剩余时长;已有更晚的截止时间时不缩短。
func blockEgress(d time.Duration) time.Duration {
	if d <= 0 {
		d = egressPause()
	}
	until := time.Now().Add(d).UnixNano()
	for {
		old := egressUntil.Load()
		if old >= until {
			return time.Until(time.Unix(0, old))
		}
		if egressUntil.CompareAndSwap(old, until) {
			return d
		}
	}
}

var errEgressBlocked = errors.New("上游正在风控挑战,本机暂停出站")

// looksLikeChallenge 判断一个响应是不是 Cloudflare 的挑战页(而不是业务 403)。
// 有 cf-mitigated: challenge 直接认;否则只对 403/503 的 HTML 正文看特征。
func looksLikeChallenge(status int, header http.Header, body []byte) bool {
	if status == http.StatusOK {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(header.Get("cf-mitigated")), "challenge") {
		return true
	}
	if status != http.StatusForbidden && status != http.StatusServiceUnavailable {
		return false
	}
	s := strings.ToLower(string(body))
	return strings.Contains(s, "just a moment") ||
		strings.Contains(s, "cf-chl") ||
		strings.Contains(s, "challenge-platform")
}

// challengeResponse 不改动调用方后续读取的 body(peek 后放回)。
func challengeResponse(resp *http.Response) bool {
	if resp.StatusCode == http.StatusOK {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("cf-mitigated")), "challenge") {
		return true
	}
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusServiceUnavailable {
		return false
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
		return false
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	return looksLikeChallenge(resp.StatusCode, resp.Header, b)
}

// retryAfter 解析上游的 Retry-After(秒数或 HTTP 日期);没有/非法返回 0。
func retryAfter(resp *http.Response) time.Duration {
	v := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// ---------------------------------------------------------------- HTTP 错误映射

// failRetry 带上 Retry-After 的失败响应,让 new-api / 脚本知道该退避多久。
func failRetry(w http.ResponseWriter, status int, msg string, d time.Duration) {
	if d > 0 {
		secs := int((d + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
	}
	fail(w, status, msg)
}

// failCredErr 选号阶段的错误:忙/全冷却/出口暂停是可重试的,日配额耗尽按 429 说明,
// 其余(没账号、没 token)按鉴权失败处理。
func failCredErr(w http.ResponseWriter, err error) {
	var busy *errAccountBusy
	var cool *coolingError
	switch {
	case errors.As(err, &busy):
		failRetry(w, http.StatusTooManyRequests, err.Error(), busy.retryAfter)
	case errors.As(err, &cool):
		failRetry(w, http.StatusTooManyRequests, err.Error(), cool.retryAfter)
	case errors.Is(err, errNoEgressAccount):
		fail(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, errNoImageQuota):
		// 直接透 err.Error():里面带了其他阻塞原因(隔离/余额/出口)的计数,
		// 重新拼文案会把这些明细丢掉,排障又只能看到一个数字。
		fail(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, errAllQuarantined):
		// 隔离是人工状态,不会自动恢复;回 429 而不是 5xx,避免调用方把整个渠道当故障熔断。
		fail(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, errEgressBlocked):
		failRetry(w, http.StatusServiceUnavailable, err.Error(), egressBlocked())
	case errors.Is(err, errEgressUnavailable):
		fail(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		failRetry(w, http.StatusGatewayTimeout, "排队或上游请求超时", time.Second)
	case errors.Is(err, context.Canceled):
		fail(w, 499, "调用方已断开")
	default:
		fail(w, http.StatusUnauthorized, err.Error())
	}
}

// failUpErr 发起上游请求阶段的错误:排队超时/出口暂停单独映射,其余按上游不可用处理。
func failUpErr(w http.ResponseWriter, err error) {
	var busy *errAccountBusy
	switch {
	case errors.As(err, &busy):
		failRetry(w, http.StatusTooManyRequests, err.Error(), busy.retryAfter)
	case errors.Is(err, errEgressBlocked):
		failRetry(w, http.StatusServiceUnavailable, err.Error(), egressBlocked())
	case errors.Is(err, errEgressUnavailable):
		fail(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		failRetry(w, http.StatusGatewayTimeout, "上游请求超时", time.Second)
	case errors.Is(err, context.Canceled):
		fail(w, 499, "调用方已断开")
	default:
		fail(w, http.StatusBadGateway, "上游请求失败: "+err.Error())
	}
}

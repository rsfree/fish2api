package main

// 出口（Egress）：一个账号固定从哪个公网 IP 出站。
//
// P0 实测（2026-12-01）确定的约束：
//  1. 一账号一出口，IP 永不复用 —— 两个账号共用一个 IP，等于替上游建立账号关联；
//  2. 绑定即严格：出口缺失/停用/探针不健康时该账号直接离线，禁止回落直连 ——
//     回落会把账号送回已经被标记的 IP，比暂时不可用更糟；
//  3. 所有通道同源：HTTP、reCAPTCHA 收割、登录浏览器、结果下载都走同一个出口。
//
// 部署形态：代理监听在本机回环（例：ips-2 上 127.0.0.1:28080 -> <ip>:1089），
// 浏览器与 Go 都直连这个无认证 shim。Chromium 不支持带认证的代理，所以认证
// 放在 shim 的下游，不要写进 Egress.Proxy。
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Egress struct {
	ID        string  `json:"id"`
	Label     string  `json:"label,omitempty"`
	Proxy     string  `json:"proxy"`   // http://127.0.0.1:28080；空 = 直连（只给旧数据兼容）
	ExitIP    string  `json:"exit_ip"` // 期望的公网出口 IP；探针发现漂移就判不健康
	Region    string  `json:"region,omitempty"`
	Timezone  string  `json:"timezone,omitempty"`
	Locale    string  `json:"locale,omitempty"`
	Enabled   bool    `json:"enabled"`
	Healthy   bool    `json:"healthy"`
	LastCheck float64 `json:"last_check,omitempty"`
	LastError string  `json:"last_error,omitempty"`
	LatencyMS int64   `json:"latency_ms,omitempty"`
}

// marshalJSON 故意不导出 Proxy 里的账号口令：面板/API 看到的永远是脱敏值。
func (e Egress) safe() Egress {
	out := e
	out.Proxy = redactProxy(e.Proxy)
	return out
}

func redactProxy(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid>"
	}
	if u.User != nil {
		// 用固定词而不是 ***:url 会把 * 编码成 %2A,面板上显示成 http://%2A%2A%2A@… 没法看。
		u.User = url.User("redacted")
	}
	return u.String()
}

type EgressStore struct {
	mu      sync.Mutex
	path    string
	Items   []*Egress `json:"egresses"`
	clients map[string]*http.Client
	broken  map[string]time.Time // 每个出口自己的 Cloudflare 挑战暂停截止
}

var egresses = NewEgressStore()

func NewEgressStore() *EgressStore {
	path := os.Getenv("EGRESS_FILE")
	if path == "" {
		acc := cmpOr(os.Getenv("ACCOUNTS_FILE"), "accounts.json")
		path = filepath.Join(filepath.Dir(acc), "egress.json")
	}
	s := &EgressStore{path: path, clients: map[string]*http.Client{}, broken: map[string]time.Time{}}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, s)
	}
	for _, e := range s.Items {
		if e.LastCheck == 0 {
			// 从未探过的出口先当作可用，否则升级后所有已绑定账号会立刻离线；
			// 首轮探针失败会在一个周期内把它们摘掉。
			e.Healthy = true
		}
	}
	return s
}

func (s *EgressStore) Save() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveLocked()
}

func (s *EgressStore) saveLocked() {
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		if err := os.Rename(tmp, s.path); err != nil {
			logf("保存出口配置失败: %v", err)
		}
		return
	} else {
		logf("保存出口配置失败: %v", err)
	}
}

func (s *EgressStore) get(id string) *Egress {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.Items {
		if e.ID == id {
			cp := *e
			return &cp
		}
	}
	return nil
}

func (s *EgressStore) Get(id string) *Egress { return s.get(id) }

func (s *EgressStore) List() []Egress {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Egress, 0, len(s.Items))
	for _, e := range s.Items {
		out = append(out, e.safe())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Upsert 新增或更新一个出口。代理地址必须是本机回环（浏览器侧不做代理认证），
// 否则 Chromium 会卡在 407 弹窗上。
func (s *EgressStore) Upsert(e Egress) (Egress, error) {
	e.ID = strings.TrimSpace(e.ID)
	e.Proxy = strings.TrimSpace(e.Proxy)
	if e.ID == "" {
		return Egress{}, errors.New("出口 ID 不能为空")
	}
	if e.Proxy == "" {
		return Egress{}, errors.New("出口代理地址不能为空")
	}
	u, err := url.Parse(e.Proxy)
	if err != nil || u.Host == "" {
		return Egress{}, fmt.Errorf("出口代理地址不合法: %s", e.Proxy)
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return Egress{}, fmt.Errorf("不支持的代理协议: %s", u.Scheme)
	}
	if u.User != nil {
		return Egress{}, errors.New("Egress.Proxy 不要带账号口令：Chromium 不支持代理认证，请在回环起无认证 shim")
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return Egress{}, fmt.Errorf("出口代理必须在本机回环（现在是 %s）", host)
	}
	if e.ExitIP != "" && net.ParseIP(e.ExitIP) == nil {
		return Egress{}, fmt.Errorf("出口 IP 不合法: %s", e.ExitIP)
	}
	if e.Timezone == "" || e.Locale == "" {
		tz, loc := egressGeo(&e)
		e.Timezone, e.Locale = tz, loc
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	replaced := false
	for i, old := range s.Items {
		if old.ID == e.ID {
			// 代理地址或期望出口变了，旧的健康结论就作废：先按“未探针”放行，
			// 下一轮巡检再判，避免换了 IP 还沿用上一个 IP 的健康状态。
			if old.Proxy == e.Proxy && old.ExitIP == e.ExitIP {
				e.Healthy = old.Healthy
				e.LastCheck = old.LastCheck
				e.LastError = old.LastError
			} else {
				e.Healthy = true
			}
			s.Items[i] = &e
			replaced = true
			break
		}
	}
	if !replaced {
		e.Enabled = true // 新出口默认启用；停用要显式 PATCH
		e.Healthy = true
		s.Items = append(s.Items, &e)
	}
	delete(s.clients, e.ID) // 代理地址可能变了，连接池必须重建
	s.saveLocked()
	return e.safe(), nil
}

func (s *EgressStore) SetEnabled(id string, enabled bool) (Egress, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.Items {
		if e.ID == id {
			e.Enabled = enabled
			delete(s.clients, id)
			s.saveLocked()
			return e.safe(), nil
		}
	}
	return Egress{}, fmt.Errorf("出口不存在: %s", id)
}

func (s *EgressStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.Items {
		if e.ID == id {
			s.Items = append(s.Items[:i], s.Items[i+1:]...)
			delete(s.clients, id)
			delete(s.broken, id)
			s.saveLocked()
			return nil
		}
	}
	return fmt.Errorf("出口不存在: %s", id)
}

// UsedBy 返回绑在这个出口上的账号名；一个出口只允许一个账号，绑定前用它校验。
func (s *EgressStore) UsedBy(id string) []string {
	store.mu.Lock()
	defer store.mu.Unlock()
	var names []string
	for _, a := range store.Accounts {
		if a.EgressID == id {
			names = append(names, a.Name)
		}
	}
	sort.Strings(names)
	return names
}

func (s *EgressStore) client(e *Egress) (*http.Client, error) {
	if e == nil || e.Proxy == "" {
		return http.DefaultClient, nil
	}
	s.mu.Lock()
	if c, ok := s.clients[e.ID]; ok {
		s.mu.Unlock()
		return c, nil
	}
	s.mu.Unlock()

	u, err := url.Parse(e.Proxy)
	if err != nil {
		return nil, fmt.Errorf("出口 %s 代理地址不合法: %w", e.ID, err)
	}
	c := &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyURL(u),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}}

	s.mu.Lock()
	if old, ok := s.clients[e.ID]; ok { // 并发下只留一个
		s.mu.Unlock()
		return old, nil
	}
	s.clients[e.ID] = c
	s.mu.Unlock()
	return c, nil
}

// forCred 是唯一的出口解析入口：绑定即严格，未绑定才退回直连。
func (s *EgressStore) forCred(cred *WebCred) (*Egress, *http.Client, error) {
	id := ""
	name := ""
	if cred != nil {
		id = cred.EgressID
		if cred.Account != nil {
			name = cred.Account.Name
			if id == "" {
				id = cred.Account.EgressID
			}
		}
	}
	if id == "" {
		return nil, http.DefaultClient, nil
	}
	e := s.get(id)
	if e == nil {
		return nil, nil, fmt.Errorf("%w：账号 %s 绑定的出口 %s 不存在", errEgressUnavailable, name, id)
	}
	if !e.Enabled {
		return nil, nil, fmt.Errorf("%w：出口 %s 已停用", errEgressUnavailable, e.ID)
	}
	if e.Proxy == "" {
		return nil, nil, fmt.Errorf("%w：出口 %s 没有代理地址", errEgressUnavailable, e.ID)
	}
	if e.LastCheck > 0 && !e.Healthy {
		return nil, nil, fmt.Errorf("%w：出口 %s 探针失败（%s）", errEgressUnavailable, e.ID, e.LastError)
	}
	c, err := s.client(e)
	if err != nil {
		return nil, nil, err
	}
	return e, c, nil
}

var errEgressUnavailable = errors.New("账号绑定的出口不可用")

// egressSnapshot 这次请求实际要走的出口(cred 绑定优先,其次账号绑定)的副本;
// 未绑定返回 nil = 直连。get 已经复制过,这里再脱敏一次,请求记录不会漏出口令。
func egressSnapshot(cred *WebCred) *Egress {
	if cred == nil {
		return nil
	}
	id := cred.EgressID
	if id == "" && cred.Account != nil {
		id = cred.Account.EgressID
	}
	if id == "" {
		return nil
	}
	e := egresses.Get(id)
	if e == nil {
		return nil
	}
	cp := e.safe()
	return &cp
}

// 单独抽出来给测试替换成 http 的假探针；生产恒为 ipify。
var egressProbeURL = "https://api.ipify.org"

// probe 走一次真实请求确认出口 IP 没漂移。供应商的“静态 IP”也会变，
// 只信 endpoint 不信 exit IP 是自欺欺人。
func (s *EgressStore) Probe(ctx context.Context, id string) (Egress, error) {
	e := s.get(id)
	if e == nil {
		return Egress{}, fmt.Errorf("出口不存在: %s", id)
	}
	if e.Proxy == "" {
		return Egress{}, errors.New("出口没有配置代理地址")
	}
	u, err := url.Parse(e.Proxy)
	if err != nil {
		return Egress{}, err
	}
	c := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		Proxy:             http.ProxyURL(u),
		ForceAttemptHTTP2: true,
	}}
	req, err := http.NewRequestWithContext(ctx, "GET", egressProbeURL, nil)
	if err != nil {
		return Egress{}, err
	}
	t0 := time.Now()
	resp, err := c.Do(req)
	latency := time.Since(t0).Milliseconds()
	var exit string
	var lastErr string
	if err != nil {
		lastErr = err.Error()
	} else {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
		resp.Body.Close()
		exit = strings.TrimSpace(string(b))
		switch {
		case resp.StatusCode != 200:
			lastErr = fmt.Sprintf("探针返回 HTTP %d", resp.StatusCode)
		case net.ParseIP(exit) == nil:
			lastErr = "探针返回的不是 IP: " + exit
		case e.ExitIP != "" && exit != e.ExitIP:
			lastErr = fmt.Sprintf("出口 IP 漂移：期望 %s，实际 %s", e.ExitIP, exit)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cur := range s.Items {
		if cur.ID != id {
			continue
		}
		cur.LastCheck = float64(time.Now().Unix())
		cur.LatencyMS = latency
		if lastErr == "" {
			cur.Healthy = true
			cur.LastError = ""
			if cur.ExitIP == "" {
				cur.ExitIP = exit
			}
		} else {
			cur.Healthy = false
			cur.LastError = lastErr
		}
		s.saveLocked()
		out := *cur
		out.Proxy = redactProxy(out.Proxy)
		if lastErr != "" {
			return out, errors.New(lastErr)
		}
		return out, nil
	}
	return Egress{}, fmt.Errorf("出口不存在: %s", id)
}

// ProbeLoop 周期性巡检所有启用的出口；默认 15 分钟，够短到故障后一个周期内摘号，
// 又不至于把探针本身跑成流量。
func (s *EgressStore) ProbeLoop() {
	interval := time.Duration(envInt("EGRESS_PROBE_INTERVAL_SECONDS", 900)) * time.Second
	if interval <= 0 {
		return
	}
	go func() {
		time.Sleep(8 * time.Second)
		for {
			for _, e := range s.List() {
				if !e.Enabled {
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				if _, err := s.Probe(ctx, e.ID); err != nil {
					logf("[出口] %s 巡检失败: %v", e.ID, err)
				}
				cancel()
				time.Sleep(2 * time.Second)
			}
			time.Sleep(interval)
		}
	}()
}

// blocked / block：每个出口自己的 Cloudflare 挑战熔断，不再一停全停。
func (s *EgressStore) blocked(id string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := time.Until(s.broken[id]); d > 0 {
		return d
	}
	return 0
}

func (s *EgressStore) block(id string, d time.Duration) time.Duration {
	if d <= 0 {
		d = egressPause()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	until := time.Now().Add(d)
	if s.broken[id].After(until) {
		return time.Until(s.broken[id])
	}
	s.broken[id] = until
	return d
}

func egressBlockedFor(e *Egress) time.Duration {
	if e == nil {
		return egressBlocked()
	}
	return egresses.blocked(e.ID)
}

func blockEgressFor(e *Egress, d time.Duration) time.Duration {
	if e == nil {
		return blockEgress(d)
	}
	return egresses.block(e.ID, d)
}

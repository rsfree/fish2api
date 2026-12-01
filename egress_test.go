package main

import (
	"context"
	"encoding/json"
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

// testEgressStore 用独立实例替换全局，避免把测试出口写进真实 egress.json。
func testEgressStore(t *testing.T) *EgressStore {
	t.Helper()
	old := egresses
	s := &EgressStore{
		path:    filepath.Join(t.TempDir(), "egress.json"),
		clients: map[string]*http.Client{},
		broken:  map[string]time.Time{},
	}
	egresses = s
	t.Cleanup(func() { egresses = old })
	return s
}

func TestEgressUpsertRejectsUnsafe(t *testing.T) {
	s := testEgressStore(t)
	cases := []struct {
		name string
		in   Egress
	}{
		{"空 ID", Egress{Proxy: "http://127.0.0.1:28080"}},
		{"空代理", Egress{ID: "e1"}},
		{"非回环", Egress{ID: "e1", Proxy: "http://1.2.3.4:8080"}},
		{"带认证", Egress{ID: "e1", Proxy: "http://u:p@127.0.0.1:28080"}},
		{"协议不支持", Egress{ID: "e1", Proxy: "ftp://127.0.0.1:28080"}},
	}
	for _, c := range cases {
		if _, err := s.Upsert(c.in); err == nil {
			t.Fatalf("%s：应当拒绝", c.name)
		}
	}
	e, err := s.Upsert(Egress{ID: "e1", Proxy: "http://127.0.0.1:28080", Region: "us-ca"})
	if err != nil {
		t.Fatal(err)
	}
	if !e.Enabled || !e.Healthy || e.Timezone != "America/Los_Angeles" || e.Locale != "en-US" {
		t.Fatalf("默认值不对: %+v", e)
	}
}

func TestUpRequestGoesThroughBoundEgress(t *testing.T) {
	s := testEgressStore(t)
	var proxyHits, targetHits atomic.Int32

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte("origin"))
	}))
	defer target.Close()

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.URL.Host == "" {
			t.Errorf("代理收到非绝对 URL: %s", r.URL)
		}
		_, _ = w.Write([]byte("via-proxy"))
	}))
	defer proxy.Close()

	if _, err := s.Upsert(Egress{ID: "e1", Proxy: proxy.URL, ExitIP: "127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	oldUpstream := upstream
	upstream = target.URL
	t.Cleanup(func() { upstream = oldUpstream })

	bound := &WebCred{Token: "t", Account: &Account{Name: "a", EgressID: "e1"}}
	resp, err := upRequest(context.Background(), bound, "GET", "/x", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if proxyHits.Load() != 1 || targetHits.Load() != 0 {
		t.Fatalf("绑定出口后应只走代理：proxy=%d target=%d", proxyHits.Load(), targetHits.Load())
	}

	// 未绑定：退回直连，不经过代理。
	resp, err = upRequest(context.Background(), &WebCred{Token: "t"}, "GET", "/x", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if proxyHits.Load() != 1 || targetHits.Load() != 1 {
		t.Fatalf("未绑定不应走代理：proxy=%d target=%d", proxyHits.Load(), targetHits.Load())
	}
}

func TestEgressFailClosed(t *testing.T) {
	s := testEgressStore(t)
	cred := &WebCred{Account: &Account{Name: "a", EgressID: "missing"}}
	if _, _, err := s.forCred(cred); !errors.Is(err, errEgressUnavailable) {
		t.Fatalf("出口缺失应 fail-closed，得到 %v", err)
	}

	if _, err := s.Upsert(Egress{ID: "e1", Proxy: "http://127.0.0.1:28080"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetEnabled("e1", false); err != nil {
		t.Fatal(err)
	}
	cred.Account.EgressID = "e1"
	if _, _, err := s.forCred(cred); !errors.Is(err, errEgressUnavailable) {
		t.Fatalf("出口停用应 fail-closed，得到 %v", err)
	}

	if _, err := s.SetEnabled("e1", true); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.Items[0].LastCheck = float64(time.Now().Unix())
	s.Items[0].Healthy = false
	s.Items[0].LastError = "boom"
	s.mu.Unlock()
	if _, _, err := s.forCred(cred); !errors.Is(err, errEgressUnavailable) {
		t.Fatalf("出口不健康应 fail-closed，得到 %v", err)
	}
}

func TestEgressBreakerIsPerEgress(t *testing.T) {
	s := testEgressStore(t)
	if _, err := s.Upsert(Egress{ID: "a", Proxy: "http://127.0.0.1:28080"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Upsert(Egress{ID: "b", Proxy: "http://127.0.0.1:28081"}); err != nil {
		t.Fatal(err)
	}
	blockEgressFor(&Egress{ID: "a"}, time.Minute)
	if egressBlockedFor(&Egress{ID: "a"}) <= 0 {
		t.Fatal("a 应处于暂停")
	}
	if egressBlockedFor(&Egress{ID: "b"}) != 0 {
		t.Fatal("b 不应被 a 连坐")
	}
	if egressBlocked() != 0 {
		t.Fatal("全局熔断不应被单出口触发")
	}
}

func TestPickSkipsAccountsWithDeadEgress(t *testing.T) {
	s := testEgressStore(t)
	if _, err := s.Upsert(Egress{ID: "good", Proxy: "http://127.0.0.1:28080"}); err != nil {
		t.Fatal(err)
	}
	old := store
	ast := &AccountStore{
		path:   filepath.Join(t.TempDir(), "accounts.json"),
		sticky: map[string]stickyPick{},
		Accounts: []*Account{
			{Name: "bad", Token: "t1", Status: "ok", EgressID: "missing"},
			{Name: "good", Token: "t2", Status: "ok", EgressID: "good"},
			{Name: "direct", Token: "t3", Status: "ok"},
		},
	}
	store = ast
	t.Cleanup(func() { store = old })

	for i := 0; i < 8; i++ {
		c, err := ast.Pick("", false)
		if err != nil {
			t.Fatal(err)
		}
		if c.Account.Name == "bad" {
			t.Fatal("出口缺失的账号不应进入轮询")
		}
	}

	ast.Accounts = []*Account{{Name: "only-bad", Token: "t", Status: "ok", EgressID: "missing"}}
	if _, err := ast.Pick("", false); !errors.Is(err, errNoEgressAccount) {
		t.Fatalf("全部出口不可用时应返回明确错误，得到 %v", err)
	}
}

func TestPickSkipsQuarantined(t *testing.T) {
	testEgressStore(t)
	old := store
	ast := &AccountStore{
		path:   filepath.Join(t.TempDir(), "accounts.json"),
		sticky: map[string]stickyPick{},
		Accounts: []*Account{
			{Name: "flagged", Token: "t1", Status: "ok", Quarantine: true},
			{Name: "healthy", Token: "t2", Status: "ok"},
		},
	}
	store = ast
	t.Cleanup(func() { store = old })

	for i := 0; i < 6; i++ {
		c, err := ast.Pick("", false)
		if err != nil {
			t.Fatal(err)
		}
		if c.Account.Name == "flagged" {
			t.Fatal("被隔离的账号不应进入轮询")
		}
	}
	ast.Accounts = []*Account{{Name: "flagged", Token: "t", Status: "ok", Quarantine: true}}
	_, err := ast.Pick("", false)
	if err == nil || !strings.Contains(err.Error(), "隔离") {
		t.Fatalf("全部隔离时应返回明确提示，得到 %v", err)
	}
}

func TestAutoBindAssignsDistinctEgressAndIdentity(t *testing.T) {
	t.Setenv("EGRESS_AUTO_BIND", "1")
	s := testEgressStore(t)
	for i := 1; i <= 2; i++ {
		if _, err := s.Upsert(Egress{ID: fmt.Sprintf("e%d", i), Proxy: fmt.Sprintf("http://127.0.0.1:2808%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	old := store
	ast := &AccountStore{path: filepath.Join(t.TempDir(), "accounts.json"), sticky: map[string]stickyPick{}}
	store = ast
	t.Cleanup(func() { store = old })

	a1, _ := ast.Add(Account{Name: "a1", Email: "a1@x", Token: "t1"})
	a2, _ := ast.Add(Account{Name: "a2", Email: "a2@x", Token: "t2"})
	id1, w1 := autoBindOrQuarantine(a1.Name)
	id2, w2 := autoBindOrQuarantine(a2.Name)
	if id1 == "" || id2 == "" || id1 == id2 {
		t.Fatalf("两个号应绑到不同出口: %q %q", id1, id2)
	}
	if w1 != "" || w2 != "" {
		t.Fatalf("有足够出口时不应告警: %q %q", w1, w2)
	}
	if ast.Get(a1.Name).Identity == nil || ast.Get(a2.Name).Identity == nil {
		t.Fatal("绑定出口时应生成身份")
	}
	if ast.Get(a1.Name).Identity.ID == ast.Get(a2.Name).Identity.ID {
		t.Fatal("不同账号不应共用同一个身份")
	}
}

func TestAutoBindQuarantinesWhenPoolExhausted(t *testing.T) {
	t.Setenv("EGRESS_AUTO_BIND", "1")
	s := testEgressStore(t)
	if _, err := s.Upsert(Egress{ID: "only", Proxy: "http://127.0.0.1:28080"}); err != nil {
		t.Fatal(err)
	}
	old := store
	ast := &AccountStore{path: filepath.Join(t.TempDir(), "accounts.json"), sticky: map[string]stickyPick{}}
	store = ast
	t.Cleanup(func() { store = old })

	a1, _ := ast.Add(Account{Name: "x1", Email: "x1@x", Token: "t1"})
	a2, _ := ast.Add(Account{Name: "x2", Email: "x2@x", Token: "t2"})
	if id, warn := autoBindOrQuarantine(a1.Name); id == "" || warn != "" {
		t.Fatalf("第一个号应绑上唯一出口: %q %q", id, warn)
	}
	id, warn := autoBindOrQuarantine(a2.Name)
	if id != "" || warn == "" {
		t.Fatalf("池子用完应告警并不绑定: %q %q", id, warn)
	}
	if !ast.Get(a2.Name).Quarantine {
		t.Fatal("没有空闲出口的账号应自动隔离，避免用共享 IP")
	}
}

func TestAutoBindNoPoolKeepsLegacy(t *testing.T) {
	t.Setenv("EGRESS_AUTO_BIND", "1")
	testEgressStore(t) // 空池 = 旧部署，不做自动绑定也不隔离
	old := store
	ast := &AccountStore{path: filepath.Join(t.TempDir(), "accounts.json"), sticky: map[string]stickyPick{}}
	store = ast
	t.Cleanup(func() { store = old })

	a, _ := ast.Add(Account{Name: "legacy", Email: "l@x", Token: "t"})
	if id, warn := autoBindOrQuarantine(a.Name); id != "" || warn != "" {
		t.Fatalf("没有出口池时应保持旧行为: %q %q", id, warn)
	}
	if ast.Get(a.Name).Quarantine {
		t.Fatal("没有出口池时不应自动隔离")
	}
}

func TestAccountImportAutoBinds(t *testing.T) {
	t.Setenv("EGRESS_AUTO_BIND", "1")
	s := testEgressStore(t)
	for i := 1; i <= 3; i++ {
		if _, err := s.Upsert(Egress{ID: fmt.Sprintf("e%d", i), Proxy: fmt.Sprintf("http://127.0.0.1:2808%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	old := store
	ast := &AccountStore{path: filepath.Join(t.TempDir(), "accounts.json"), sticky: map[string]stickyPick{}}
	store = ast
	t.Cleanup(func() { store = old })

	body := `{"accounts":[
		{"email":"batch1@example.com","password":"p1"},
		{"email":"batch2@example.com","password":"p2"},
		{"email":"batch3@example.com","password":"p3"}
	]}`
	req := httptest.NewRequest("POST", "/api/accounts/import", strings.NewReader(body))
	rec := httptest.NewRecorder()
	handleAccountImport(rec, req)
	if rec.Code != 200 {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Results []map[string]any `json:"results"`
		Total   int              `json:"total"`
		Bound   int              `json:"bound"`
		Failed  int              `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Total != 3 {
		t.Fatalf("total=%d", out.Total)
	}
	if out.Bound != 3 || out.Failed != 0 || len(out.Results) != 3 {
		t.Fatalf("三个账号都应导入并绑出口: bound=%d failed=%d results=%v", out.Bound, out.Failed, out.Results)
	}
	for _, r := range out.Results {
		if r["egress_id"] == "" || r["egress_id"] == nil {
			t.Fatalf("导入结果缺出口: %v", r)
		}
		if r["status"] != "pending_login" {
			t.Fatalf("密码账号应等待后台登录: %v", r)
		}
	}

	// 池子已经用满：再导入一个应被隔离，而不是退回共享 IP。
	req2 := httptest.NewRequest("POST", "/api/accounts/import",
		strings.NewReader(`{"accounts":[{"email":"batch4@example.com","password":"p4"}]}`))
	rec2 := httptest.NewRecorder()
	handleAccountImport(rec2, req2)
	var out2 struct {
		Results []map[string]any `json:"results"`
		Bound   int              `json:"bound"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &out2); err != nil {
		t.Fatal(err)
	}
	if out2.Bound != 0 || len(out2.Results) != 1 {
		t.Fatalf("没有空闲出口时不应绑定: %+v", out2)
	}
	if out2.Results[0]["status"] != "quarantined" || out2.Results[0]["warning"] == nil {
		t.Fatalf("没有空闲出口的账号应隔离并告警: %v", out2.Results[0])
	}
}

func TestEgressProbeDetectsDrift(t *testing.T) {
	s := testEgressStore(t)
	oldURL := egressProbeURL
	egressProbeURL = "http://probe.invalid/ip"
	t.Cleanup(func() { egressProbeURL = oldURL })

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("198.51.100.9"))
	}))
	defer proxy.Close()

	if _, err := s.Upsert(Egress{ID: "e1", Proxy: proxy.URL}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Probe(context.Background(), "e1")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Healthy || got.ExitIP != "198.51.100.9" {
		t.Fatalf("探针应记录真实出口: %+v", got)
	}

	// 供应商把 IP 换了：期望值与实际不符就判不健康，账号随即离线。
	s.mu.Lock()
	s.Items[0].ExitIP = "203.0.113.1"
	s.mu.Unlock()
	if _, err := s.Probe(context.Background(), "e1"); err == nil {
		t.Fatal("IP 漂移应当报错")
	}
	cur := s.Get("e1")
	if cur.Healthy || cur.LastError == "" {
		t.Fatalf("漂移后应标记不健康: %+v", cur)
	}
}

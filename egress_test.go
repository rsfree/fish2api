package main

import (
	"context"
	"errors"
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

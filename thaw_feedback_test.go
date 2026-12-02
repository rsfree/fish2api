// 解冻的反馈必须说清楚"这个号到底进没进池"。
// 解冻清的是冷却、额度、风控限额,清不到隔离/token/出口;只说"已解冻"会被当成"已经恢复"。
// 线上踩过:三个隔离号点了三次解冻,以为在跑了,实际一个都没进候选池。
package main

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func thawReq(t *testing.T, name string) (int, []string) {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/accounts/"+name+"/thaw", nil)
	req.SetPathValue("name", name)
	rec := httptest.NewRecorder()
	handleAccountThaw(rec, req)

	var out struct {
		OK           bool     `json:"ok"`
		StillBlocked []string `json:"still_blocked"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	return rec.Code, out.StillBlocked
}

func withStore(t *testing.T, accs ...*Account) {
	t.Helper()
	old := store
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	store = NewAccountStore()
	store.Accounts = accs
	t.Cleanup(func() { store = old })
}

func TestThawReportsQuarantine(t *testing.T) {
	withStore(t, &Account{Name: "q", Token: "t", Status: "ok", Quarantine: true})

	code, blocked := thawReq(t, "q")
	if code != 200 {
		t.Fatalf("应回 200,得到 %d", code)
	}
	if len(blocked) != 1 || !strings.Contains(blocked[0], "隔离") {
		t.Fatalf("隔离号解冻后必须提示还需「放回」,得到 %v", blocked)
	}
}

// 正常的号解冻后不该报警:每次都给警告,提示很快就会变成没人看的噪音。
func TestThawSilentWhenNothingBlocks(t *testing.T) {
	withStore(t, &Account{Name: "ok", Token: "t", Status: "ok"})

	code, blocked := thawReq(t, "ok")
	if code != 200 {
		t.Fatalf("应回 200,得到 %d", code)
	}
	if len(blocked) != 0 {
		t.Fatalf("没有阻塞时不该提示,得到 %v", blocked)
	}
}

// 解冻确实清掉了冷却与额度标记,但没 token 的号仍然打不了,要单独提示。
func TestThawReportsMissingToken(t *testing.T) {
	withStore(t, &Account{Name: "dead", Token: "", Status: "login_failed"})

	_, blocked := thawReq(t, "dead")
	if len(blocked) != 1 || !strings.Contains(blocked[0], "token") {
		t.Fatalf("没有 token 时应提示登录,得到 %v", blocked)
	}
}

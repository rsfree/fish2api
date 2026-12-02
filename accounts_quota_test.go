// 空池归因与日界的回归。这两处都属于"看起来正常、排障时把人带沟里"的问题：
//  1. 池子空可能同时有多个原因(隔离/额度/余额/出口),只报一个会让调用方等错东西;
//  2. 生图记账的"今天"必须与上游的 UTC 日界一致,不能跟着容器 TZ 漂。
package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// dayKey 固定 UTC:北京 12/02 07:00 已经算 12/02,但上游(UTC 12/01 23:00)还没换天。
// 旧实现用本地日期,会让本地额度比上游早 8 小时"恢复",白撞一次上游配额。
func TestDayKeyUsesUTC(t *testing.T) {
	cst := time.FixedZone("CST", 8*3600)
	local := time.Date(2026, 12, 2, 7, 0, 0, 0, cst)
	if got := dayKey(local); got != "2026-12-01" {
		t.Fatalf("北京 07:00 应归到 UTC 的 12-01,得到 %s", got)
	}
}

func newPoolStore(t *testing.T) *AccountStore {
	t.Helper()
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("IMAGE_DAILY_LIMIT", "3")
	return NewAccountStore()
}

// 主因是隔离时,不能再报成「额度用完」——那会让调用方去等第二天,而正确动作是点「放回」。
func TestPoolEmptyPrimaryCauseIsQuarantine(t *testing.T) {
	s := newPoolStore(t)
	bal := 0.0
	for _, n := range []string{"q1", "q2", "q3"} {
		s.Accounts = append(s.Accounts, &Account{Name: n, Token: "t", Status: "ok", Quarantine: true})
	}
	s.Accounts = append(s.Accounts, &Account{
		Name: "free", Token: "t", Status: "ok", Plan: "free",
		ImageDay: dayKey(time.Now()), ImageUsed: 3,
	})
	s.Accounts = append(s.Accounts, &Account{Name: "paid", Token: "t", Status: "ok", CreditOut: &bal})

	_, err := s.PickImage("")
	if !errors.Is(err, errAllQuarantined) {
		t.Fatalf("主因应是隔离,得到 %v", err)
	}
	if errors.Is(err, errNoImageQuota) {
		t.Fatal("主因是隔离时不能同时被判定为额度用完,否则调用方会去等第二天")
	}
	msg := err.Error()
	for _, want := range []string{"3 个被人工隔离", "1 个当天生图额度用完", "1 个套餐余额用完"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("文案应包含 %q,实际: %s", want, msg)
		}
	}
}

// 只有额度一个原因时,errors.Is(errNoImageQuota) 必须继续成立(media.go 靠它回 429),
// 文案也要保留上限数字。
func TestPoolEmptyQuotaKeepsQuotaCode(t *testing.T) {
	s := newPoolStore(t)
	s.Accounts = []*Account{{
		Name: "free", Token: "t", Status: "ok", Plan: "free",
		ImageDay: dayKey(time.Now()), ImageUsed: 3,
	}}
	_, err := s.PickImage("")
	if !errors.Is(err, errNoImageQuota) {
		t.Fatalf("应分类为额度用完,得到 %v", err)
	}
	if !strings.Contains(err.Error(), "当前上限 3 张/天/号") {
		t.Fatalf("文案应说明上限,实际: %s", err.Error())
	}
}

// 没登录 + 余额用完:两者都该出现在明细里,别退化成一句「没有可用账号」。
func TestPoolEmptyListsUnusableAndCreditOut(t *testing.T) {
	s := newPoolStore(t)
	bal := 0.0
	s.Accounts = []*Account{
		{Name: "dead", Token: "", Status: "login_failed"},
		{Name: "paid", Token: "t", Status: "ok", CreditOut: &bal},
	}
	_, err := s.PickImage("")
	if !errors.Is(err, errNoUsableAccount) {
		t.Fatalf("主因应是通用不可用,得到 %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"1 个未登录或 token 失效", "1 个套餐余额用完"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("文案应包含 %q,实际: %s", want, msg)
		}
	}
}

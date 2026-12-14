// 生图选号优先会员号:免费号 entitlements 虽写 3 张/天,但 2026-12-15 实测会被上游
// RISK_DAILY_LIMIT(complete_payment) 拦在 generate;池里有可用会员号时先选会员号。
package main

import (
	"path/filepath"
	"testing"
	"time"
)

func TestImagePickPrefersPaidPlan(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("IMAGE_DAILY_LIMIT", "3")
	s := NewAccountStore()
	s.Accounts = []*Account{
		{Name: "free", Token: "tok-free", Status: "ok", Plan: "free"},
		{Name: "plus", Token: "tok-plus", Status: "ok", Plan: "plus"},
	}

	// 普通选号(不指定 image)仍会在两个号之间轮;生图选号必须 100% 选会员号;
	// 即便调用方粘性指向免费号,也要过滤到存活的会员号。
	s.sticky = map[string]stickyPick{"aff": {name: "free", until: time.Now().Add(time.Minute)}}
	for i := 0; i < 20; i++ {
		c, err := s.PickFor("aff", "", true, true, "image:nano-banana")
		if err != nil {
			t.Fatalf("第 %d 次生图选号失败: %v", i, err)
		}
		if c.Account.Name != "plus" {
			t.Fatalf("生图应优先会员号,第 %d 次选中 %s", i, c.Account.Name)
		}
	}

	// 会员号不可用时,免费号仍是后备(由上游如实判定额度/风控)。
	s.SetQuarantine("plus", true)
	c, err := s.PickFor("", "", true, true, "image:nano-banana")
	if err != nil {
		t.Fatalf("会员号隔离后应回退免费号: %v", err)
	}
	if c.Account.Name != "free" {
		t.Fatalf("应回退选免费号,得到 %s", c.Account.Name)
	}
}

// 面板 PlanOverride 标成 plus 的号同样算会员号。
func TestImagePickHonorsPlanOverride(t *testing.T) {
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("IMAGE_DAILY_LIMIT", "3")
	s := NewAccountStore()
	s.Accounts = []*Account{
		{Name: "manual", Token: "tok-m", Status: "ok", Plan: "free", PlanOverride: "plus"},
		{Name: "free", Token: "tok-f", Status: "ok", Plan: "free"},
	}
	for i := 0; i < 10; i++ {
		c, err := s.PickFor("", "", true, true, "image:nano-banana")
		if err != nil {
			t.Fatal(err)
		}
		if c.Account.Name != "manual" {
			t.Fatalf("PlanOverride=plus 的号应被当作会员号优先,选中 %s", c.Account.Name)
		}
	}
}

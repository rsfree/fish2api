// 生图每日额度的回归测试:计数、跨天归零、用完时的选号行为。
package main

import (
	"path/filepath"
	"testing"
)

func newTestStore(t *testing.T) (*AccountStore, string) {
	t.Helper()
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	t.Setenv("IMAGE_DAILY_LIMIT", "3")
	s := NewAccountStore()
	s.Accounts = []*Account{{Name: "a", Token: "tok", Status: "ok"}}
	return s, "a"
}

func TestImageQuotaCounting(t *testing.T) {
	s, name := newTestStore(t)
	if got := s.find(name).imageLeft(); got != 3 {
		t.Fatalf("新号应剩 3 张,得到 %d", got)
	}
	s.NoteImageGenerated(name, 2)
	if got := s.find(name).imageLeft(); got != 1 {
		t.Fatalf("用掉 2 张后应剩 1 张,得到 %d", got)
	}
	s.NoteImageGenerated(name, 5) // 超额也只记到用完
	if got := s.find(name).imageLeft(); got != 0 {
		t.Fatalf("超额后应剩 0 张,得到 %d", got)
	}
}

func TestImageQuotaPickIsolation(t *testing.T) {
	s, name := newTestStore(t)
	s.MarkImageExhausted(name)

	if _, err := s.PickImage(""); err == nil {
		t.Fatal("生图额度用完时 PickImage 不应再选到它")
	}
	if _, err := s.Pick("", true); err != nil {
		t.Fatalf("合成不该受生图额度影响: %v", err)
	}
	if _, err := s.PickImage(name); err != nil {
		t.Fatalf("显式指定账号时应放行,交给上游判: %v", err)
	}
}

func TestImageQuotaResetsNextDay(t *testing.T) {
	s, name := newTestStore(t)
	s.NoteImageGenerated(name, 3)
	if got := s.find(name).imageLeft(); got != 0 {
		t.Fatalf("当天应剩 0,得到 %d", got)
	}
	s.find(name).ImageDay = "2000-01-01" // 模拟跨天
	if got := s.find(name).imageLeft(); got != 3 {
		t.Fatalf("跨天后应恢复到 3,得到 %d", got)
	}
}

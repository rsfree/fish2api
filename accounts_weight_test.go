// 加权轮询(SWRR)的回归:Smooth Weighted Round-Robin 是确定性的,所以比例可以精确断言,
// 不需要统计学的容差。盯三件事:
//  1. 权重严格按比例分配,且默认(不设权重)与旧的纯 RR 一致;
//  2. 被过滤掉的号(隔离/冷却/额度)不能把它的权重"漏"给别的号;
//  3. 粘性窗口优先于权重 —— 否则多调用方场景下会退化成每请求换号。
package main

import (
	"path/filepath"
	"testing"
)

// newWeightStore 三个可用账号 a/b/c,全平权;每个测试独立账号文件,不碰真实 accounts.json。
func newWeightStore(t *testing.T) *AccountStore {
	t.Helper()
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	s := NewAccountStore()
	for _, n := range []string{"a", "b", "c"} {
		s.Accounts = append(s.Accounts, &Account{Name: n, Token: "tok-" + n, Status: "ok"})
	}
	return s
}

func countPicks(t *testing.T, s *AccountStore, n int) map[string]int {
	t.Helper()
	count := map[string]int{}
	for i := 0; i < n; i++ {
		c, err := s.Pick("", false)
		if err != nil {
			t.Fatalf("第 %d 次选号失败: %v", i, err)
		}
		count[c.Account.Name]++
	}
	return count
}

// 权重 2:1:1 在 40 次里必须恰好 20/10/10。
func TestWeightedPickRatio(t *testing.T) {
	s := newWeightStore(t)
	if !s.SetWeight("a", 2) {
		t.Fatal("SetWeight 应成功")
	}
	got := countPicks(t, s, 40)
	if got["a"] != 20 || got["b"] != 10 || got["c"] != 10 {
		t.Fatalf("2:1:1 应得 20/10/10,实际 %v", got)
	}
}

// 不设权重 = 平权,与改动前的纯轮询行为一致(默认值不能改变线上分配)。
func TestDefaultWeightIsRoundRobin(t *testing.T) {
	s := newWeightStore(t)
	got := countPicks(t, s, 30)
	for _, n := range []string{"a", "b", "c"} {
		if got[n] != 10 {
			t.Fatalf("默认平权应各 10 次,实际 %v", got)
		}
	}
}

// 隔离的号不参与分配;剩下两个平权号仍然各拿一半,不继承被隔离号的权重。
func TestWeightSkipsQuarantined(t *testing.T) {
	s := newWeightStore(t)
	s.SetWeight("a", 3)
	s.SetQuarantine("a", true)

	count := map[string]int{}
	for i := 0; i < 20; i++ {
		c, err := s.Pick("", false)
		if err != nil {
			t.Fatalf("第 %d 次选号失败: %v", i, err)
		}
		if c.Account.Name == "a" {
			t.Fatal("被隔离的账号不应被选中")
		}
		count[c.Account.Name]++
	}
	if count["b"] != 10 || count["c"] != 10 {
		t.Fatalf("剩下的平权号应各 10 次,实际 %v", count)
	}
}

// 账号库被手改成 0/负数时按 1 处理:否则这个号永远选不中,等于隐形隔离。
func TestNonPositiveWeightFallsBackToOne(t *testing.T) {
	s := newWeightStore(t)
	s.Accounts[0].Weight = 0
	s.Accounts[1].Weight = -5

	got := countPicks(t, s, 30)
	for _, n := range []string{"a", "b", "c"} {
		if got[n] != 10 {
			t.Fatalf("非法权重应按 1 处理,实际 %v", got)
		}
	}
}

// 粘性优先于权重:TTL 内不管权重多少,同一调用方都落在同一个号上。
// 这是刻意的取舍 —— 每请求换号比"权重不准"危险得多。
func TestWeightDoesNotBreakSticky(t *testing.T) {
	s := newWeightStore(t)
	s.SetWeight("a", 10)

	first, err := s.PickFor("caller-1", "", false, false, "")
	if err != nil {
		t.Fatalf("首次选号失败: %v", err)
	}
	for i := 0; i < 10; i++ {
		c, err := s.PickFor("caller-1", "", false, false, "")
		if err != nil {
			t.Fatalf("第 %d 次选号失败: %v", i, err)
		}
		if c.Account.Name != first.Account.Name {
			t.Fatalf("粘性窗口内应固定用 %s,实际换成了 %s", first.Account.Name, c.Account.Name)
		}
	}
}

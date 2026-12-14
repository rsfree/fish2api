package main

import (
	"path/filepath"
	"testing"
)

func TestDefaultBucketNeeded(t *testing.T) {
	old := store
	t.Cleanup(func() { store = old })
	t.Setenv("ACCOUNTS_FILE", filepath.Join(t.TempDir(), "accounts.json"))
	store = NewAccountStore()

	// 有可用但没绑定身份的账号 → 默认桶有用,需要预热
	store.Accounts = []*Account{{Name: "a", Token: "tok-a", Status: "ok"}}
	if !defaultBucketNeeded() {
		t.Fatal("未绑定身份的可用账号应当需要默认桶")
	}

	// 同一账号绑定身份后 → 默认桶不再被它使用
	store.Accounts[0].Identity = &Identity{ID: "id-a"}
	if defaultBucketNeeded() {
		t.Fatal("登记身份后不应再需要默认桶")
	}

	// 无 token 的未绑定账号不参与轮询,不应触发预热
	store.Accounts = append(store.Accounts, &Account{Name: "b", Status: "login_failed"})
	if defaultBucketNeeded() {
		t.Fatal("不可用账号不应触发默认桶预热")
	}

	// 隔离的未绑定账号也不参与轮询
	store.Accounts = append(store.Accounts, &Account{Name: "c", Token: "tok-c", Status: "ok", Quarantine: true})
	if defaultBucketNeeded() {
		t.Fatal("隔离账号不应触发默认桶预热")
	}
}

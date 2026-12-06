package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// 分组：名称不分大小写唯一；账号分进分组、移出；Key 限定分组读回来按 ID 排序；还有 Key 限定着的分组不能删，
// 删 Key 后能删，删掉后它的账号变成未分组。
func TestAccountGroups(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	enc := fakeEncryptor{}

	g1, err := s.CreateAccountGroup(ctx, "Team")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateAccountGroup(ctx, "team"); !errors.Is(err, ErrConflict) {
		t.Fatalf("同名（不分大小写）应返回 ErrConflict，实际 %v", err)
	}
	g2, err := s.CreateAccountGroup(ctx, "Friends")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RenameAccountGroup(ctx, g2.ID, "TEAM"); !errors.Is(err, ErrConflict) {
		t.Fatalf("改成别的分组的名称应返回 ErrConflict，实际 %v", err)
	}
	if err := s.RenameAccountGroup(ctx, g1.ID, "team"); err != nil {
		t.Fatalf("改自己名称的大小写应允许，实际 %v", err)
	}
	if err := s.RenameAccountGroup(ctx, 999, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("分组不存在应返回 ErrNotFound，实际 %v", err)
	}

	a := &Account{Identity: "id-a", Credential: "cred-a"}
	b := &Account{Identity: "id-b", Credential: "cred-b"}
	for _, x := range []*Account{a, b} {
		if err := s.CreateAccount(ctx, enc, x); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.SetAccountsGroup(ctx, []int64{a.ID, b.ID}, g1.ID); err != nil || n != 2 {
		t.Fatalf("分组：%d %v", n, err)
	}
	if n, err := s.SetAccountsGroup(ctx, []int64{b.ID}, 0); err != nil || n != 1 {
		t.Fatalf("移出分组：%d %v", n, err)
	}
	if _, err := s.SetAccountsGroup(ctx, []int64{a.ID}, 999); err == nil {
		t.Fatal("分到不存在的分组应被外键拦下")
	}
	got, _ := s.GetAccount(ctx, enc, a.ID)
	if got.GroupID != g1.ID {
		t.Fatalf("a 应在分组 %d，实际 %d", g1.ID, got.GroupID)
	}

	_, k, err := s.CreateAPIKey(ctx, APIKeySettings{Name: "k", GroupIDs: []int64{g2.ID, g1.ID}})
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := s.ListAPIKeys(ctx)
	if want := []int64{g1.ID, g2.ID}; !reflect.DeepEqual(keys[0].GroupIDs, want) {
		t.Fatalf("Key 的分组应按 ID 排序读回 %v，实际 %v", want, keys[0].GroupIDs)
	}
	groups, _ := s.ListAccountGroups(ctx)
	if groups[0].Name != "team" || groups[0].Accounts != 1 || groups[0].Keys != 1 || groups[1].Accounts != 0 || groups[1].Keys != 1 {
		t.Fatalf("分组列表的计数不对：%+v %+v", groups[0], groups[1])
	}

	if err := s.DeleteAccountGroup(ctx, g1.ID); !errors.Is(err, ErrInUse) {
		t.Fatalf("还有 Key 限定着的分组应返回 ErrInUse，实际 %v", err)
	}
	// Key 改成只限定 g2 后 g1 能删；删 Key 后 g2 也能删。
	if err := s.UpdateAPIKey(ctx, k.ID, APIKeySettings{Name: "k", GroupIDs: []int64{g2.ID}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccountGroup(ctx, g1.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetAccount(ctx, enc, a.ID); got.GroupID != 0 {
		t.Fatalf("删分组后账号应变成未分组，实际 %d", got.GroupID)
	}
	if err := s.DeleteAPIKey(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccountGroup(ctx, g2.ID); err != nil {
		t.Fatalf("删 Key 后分组应能删：%v", err)
	}
	if err := s.DeleteAccountGroup(ctx, g2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复删除应返回 ErrNotFound，实际 %v", err)
	}
}

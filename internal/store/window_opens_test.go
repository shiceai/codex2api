package store

import (
	"context"
	"testing"
)

// 开窗进度：按账号整体替换；取消某个窗口的开窗时删掉它的进度，只改调度上限时不动；删账号连带删。
func TestWindowOpens(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	enc := fakeEncryptor{}
	a := &Account{Identity: "id-a", Credential: "cred-a"}
	if err := s.CreateAccount(ctx, enc, a); err != nil {
		t.Fatal(err)
	}
	read := func() map[string]WindowOpen {
		t.Helper()
		all, err := s.WindowOpens(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return all[a.ID]
	}
	model := "m1"
	if _, err := s.PatchAccountsQuotaSettings(ctx, []int64{a.ID}, map[string]QuotaSettingPatch{
		"5 小时": {OpenModel: &model}, "每周": {OpenModel: &model}}); err != nil {
		t.Fatal(err)
	}
	want := map[string]WindowOpen{
		"5 小时": {ResetAt: 100, CompletedAt: 50, OpenedAt: 60, RetryAt: 400, ObservedUsed: true},
		"每周":   {ResetAt: 900},
	}
	if err := s.SaveWindowOpens(ctx, a.ID, want); err != nil {
		t.Fatal(err)
	}
	if got := read(); len(got) != 2 || got["5 小时"] != want["5 小时"] || got["每周"] != want["每周"] {
		t.Fatalf("read back: %+v", got)
	}

	limit, off := 80, ""
	if _, err := s.PatchAccountsQuotaSettings(ctx, []int64{a.ID}, map[string]QuotaSettingPatch{"5 小时": {Limit: &limit}}); err != nil {
		t.Fatal(err)
	}
	if got := read(); len(got) != 2 {
		t.Fatalf("changing the cap keeps progress: %+v", got)
	}
	if _, err := s.PatchAccountsQuotaSettings(ctx, []int64{a.ID}, map[string]QuotaSettingPatch{"每周": {OpenModel: &off}}); err != nil {
		t.Fatal(err)
	}
	if got := read(); len(got) != 1 || got["5 小时"].ResetAt != 100 {
		t.Fatalf("turning off opening drops its progress: %+v", got)
	}

	if err := s.DeleteAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("deleted with the account: %+v", got)
	}
}

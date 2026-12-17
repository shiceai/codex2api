package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeEncryptor 用可识别的前缀"加密"，便于确认库里存的不是明文。
type fakeEncryptor struct{}

func (fakeEncryptor) Encrypt(s string) (string, error) { return "enc:" + s, nil }
func (fakeEncryptor) Decrypt(s string) (string, error) {
	if !strings.HasPrefix(s, "enc:") {
		return "", errors.New("not encrypted")
	}
	return strings.TrimPrefix(s, "enc:"), nil
}

// 凭据加密存储；同一个上游账号（identity）重复导入返回 ErrConflict；带快照建账号时同步、刷新时间记成建账号的时间（不早于
// 加入时间）；刷新快照只改给了的部分和对应的刷新时间。
func TestAccountCredentialAndSnapshot(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	enc := fakeEncryptor{}

	a := &Account{Identity: "u1", Credential: "tok_1", CredentialHint: "tok…", Name: "n", ModelsJSON: `[{"id":"m1"}]`, SyncedAt: 42}
	if err := s.CreateAccount(ctx, enc, a); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT count(*) FROM accounts WHERE credential_enc='enc:tok_1'`); n != 1 {
		t.Fatalf("凭据应加密存储")
	}
	if err := s.CreateAccount(ctx, enc, &Account{Identity: "u1", Credential: "tok_2"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("同一个账号重复导入应返回 ErrConflict，实际 %v", err)
	}
	got, err := s.GetAccountByIdentity(ctx, enc, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Credential != "tok_1" || got.SyncedAt != a.CreatedAt || got.ModelsRefreshedAt != a.CreatedAt || got.QuotaRefreshedAt != 0 || got.QuotaJSON != "" {
		t.Fatalf("新建结果：%+v", got)
	}
	b := &Account{Identity: "u2", Credential: "tok_b", QuotaJSON: `[{"name":"w"}]`, SyncedAt: 1}
	if err := s.CreateAccount(ctx, enc, b); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetAccount(ctx, enc, b.ID); got.QuotaRefreshedAt != got.CreatedAt || got.SyncedAt != got.CreatedAt {
		t.Fatalf("带额度新建：%+v", got)
	}
	// 后面按刷新时间变没变判断：先把建账号时记的时间挪早
	if _, err := s.execCtx(ctx, `UPDATE accounts SET synced_at=42, models_refreshed_at=42 WHERE id=?`, a.ID); err != nil {
		t.Fatal(err)
	}

	// 只刷新额度：目录不变，额度和套餐写入，同步时间不变。
	if err := s.UpdateAccountSnapshot(ctx, a.ID, AccountSnapshot{Plan: "Pro", Tier: "pro", PlanExpiresAt: 7000, QuotaJSON: `[{"name":"w"}]`}, false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetAccount(ctx, enc, a.ID)
	if got.ModelsJSON != a.ModelsJSON || got.ModelsRefreshedAt != 42 || got.QuotaJSON != `[{"name":"w"}]` ||
		got.QuotaRefreshedAt <= 42 || got.Plan != "Pro" || got.Tier != "pro" || got.PlanExpiresAt != 7000 || got.SyncedAt != 42 || got.Email != "" {
		t.Fatalf("刷新额度后：%+v", got)
	}
	// 同步：邮箱、目录写入，记同步时间；没给的套餐和到期时间不清掉。
	if err := s.UpdateAccountSnapshot(ctx, a.ID, AccountSnapshot{Email: "a@example.com", ModelsJSON: `[{"id":"m2"}]`}, true); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetAccount(ctx, enc, a.ID)
	if got.Email != "a@example.com" || got.ModelsJSON != `[{"id":"m2"}]` || got.SyncedAt <= 42 || got.Plan != "Pro" || got.PlanExpiresAt != 7000 || got.Name != "n" {
		t.Fatalf("同步后：%+v", got)
	}
	if err := s.UpdateAccountCredential(ctx, enc, a.ID, "tok_3", "new…"); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.GetAccount(ctx, enc, a.ID); got.Credential != "tok_3" || got.CredentialHint != "new…" {
		t.Fatalf("换凭据后：%+v", got)
	}
	if _, err := s.GetAccountByIdentity(ctx, enc, "none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在时应返回 ErrNotFound，实际 %v", err)
	}
	if err := s.UpdateAccountSnapshot(ctx, 999, AccountSnapshot{}, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("账号不存在时应返回 ErrNotFound，实际 %v", err)
	}
}

// 额度重置卡张数：新建时没有为 nil；快照给了才写（0 也写），没给的不改；列卡时单独记。
// 付费点数：导入时给的写入，快照没给时不改；点数续用的开关默认关，可以开关。
func TestAccountCredits(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	enc := fakeEncryptor{}
	a := &Account{Identity: "u1", Credential: "tok_1", CreditsJSON: `{"usable":true,"balance":"5"}`}
	if err := s.CreateAccount(ctx, enc, a); err != nil {
		t.Fatal(err)
	}
	get := func() *Account {
		t.Helper()
		got, err := s.GetAccount(ctx, enc, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := get(); got.CreditsJSON != a.CreditsJSON || got.UseCredits {
		t.Fatalf("导入后：%q %v", got.CreditsJSON, got.UseCredits)
	}
	if err := s.UpdateAccountSnapshot(ctx, a.ID, AccountSnapshot{QuotaJSON: "[]"}, false); err != nil {
		t.Fatal(err)
	}
	if got := get(); got.CreditsJSON != a.CreditsJSON {
		t.Fatalf("快照没给点数时不改：%q", got.CreditsJSON)
	}
	if err := s.UpdateAccountSnapshot(ctx, a.ID, AccountSnapshot{CreditsJSON: `{"usable":false,"balance":"0"}`}, false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountUseCredits(ctx, a.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := get(); got.CreditsJSON != `{"usable":false,"balance":"0"}` || !got.UseCredits {
		t.Fatalf("更新后：%q %v", got.CreditsJSON, got.UseCredits)
	}
	if err := s.SetAccountUseCredits(ctx, a.ID+1, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("账号不存在：%v", err)
	}
}

func TestAccountResetCredits(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	enc := fakeEncryptor{}
	two := 2
	a := &Account{Identity: "u1", Credential: "tok_1"}
	b := &Account{Identity: "u2", Credential: "tok_2", ResetCredits: &two}
	for _, x := range []*Account{a, b} {
		if err := s.CreateAccount(ctx, enc, x); err != nil {
			t.Fatal(err)
		}
	}
	credits := func(id int64) *int {
		got, err := s.GetAccount(ctx, enc, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.ResetCredits
	}
	if n := credits(a.ID); n != nil {
		t.Fatalf("没查过时应为 nil，实际 %d", *n)
	}
	if n := credits(b.ID); n == nil || *n != 2 {
		t.Fatalf("导入时给的张数应写入，实际 %v", n)
	}
	zero := 0
	if err := s.UpdateAccountSnapshot(ctx, b.ID, AccountSnapshot{ResetCredits: &zero}, false); err != nil {
		t.Fatal(err)
	}
	if n := credits(b.ID); n == nil || *n != 0 {
		t.Fatalf("快照给了 0 应写入，实际 %v", n)
	}
	if err := s.UpdateAccountSnapshot(ctx, b.ID, AccountSnapshot{QuotaJSON: "[]"}, false); err != nil {
		t.Fatal(err)
	}
	if n := credits(b.ID); n == nil || *n != 0 {
		t.Fatalf("快照没给时不改，实际 %v", n)
	}
	if err := s.SetAccountResetCredits(ctx, a.ID, 3); err != nil {
		t.Fatal(err)
	}
	if n := credits(a.ID); n == nil || *n != 3 {
		t.Fatalf("列卡后应记下张数，实际 %v", n)
	}
	if err := s.SetAccountResetCredits(ctx, 999, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("账号不存在时应返回 ErrNotFound，实际 %v", err)
	}

	// 自动使用：没设时跟随全局（nil），开、关、清除覆盖都能读回。
	auto := func(id int64) *bool {
		got, err := s.GetAccount(ctx, enc, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.AutoResetCredits
	}
	if v := auto(a.ID); v != nil {
		t.Fatalf("没设时应跟随全局，实际 %v", *v)
	}
	for _, want := range []*bool{new(true), new(false), nil} {
		if err := s.SetAccountAutoResetCredits(ctx, a.ID, want); err != nil {
			t.Fatal(err)
		}
		if got := auto(a.ID); (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Fatalf("自动使用应为 %v，实际 %v", want, got)
		}
	}
	if err := s.SetAccountAutoResetCredits(ctx, 999, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("账号不存在时应返回 ErrNotFound，实际 %v", err)
	}
}

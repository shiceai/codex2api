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

// Key 加密存储；同一个 Key（machine_id）重复导入返回 ErrConflict；同步只改邮箱、区域、目录和订阅。
func TestAccountKeyAndSync(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	enc := fakeEncryptor{}

	a := &Account{APIKey: "ksk_1", MachineID: "m1", Name: "n"}
	if err := s.CreateAccount(ctx, enc, a); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT count(*) FROM accounts WHERE api_key_enc='enc:ksk_1'`); n != 1 {
		t.Fatalf("Key 应加密存储")
	}
	if err := s.CreateAccount(ctx, enc, &Account{APIKey: "ksk_1", MachineID: "m1"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("同一个 Key 重复导入应返回 ErrConflict，实际 %v", err)
	}
	a.Email, a.Region, a.ModelsJSON, a.SubscriptionJSON, a.SyncedAt = "a@example.com", "eu-central-1", `[{"modelId":"claude-sonnet-4.5"}]`, `{"x":1}`, 42
	if err := s.UpdateAccountSync(ctx, a); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAccountByMachineID(ctx, enc, "m1")
	if err != nil {
		t.Fatal(err)
	}
	if got.APIKey != "ksk_1" || got.Email != "a@example.com" || got.Region != "eu-central-1" || got.ModelsJSON != a.ModelsJSON ||
		got.SubscriptionJSON != a.SubscriptionJSON || got.SyncedAt != 42 || got.ModelsRefreshedAt != 42 || got.Name != "n" {
		t.Fatalf("同步结果：%+v", got)
	}
	if _, err := s.GetAccountByMachineID(ctx, enc, "none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在时应返回 ErrNotFound，实际 %v", err)
	}
}

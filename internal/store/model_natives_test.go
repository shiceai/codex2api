package store

import (
	"context"
	"testing"
)

// 原样对象：按内容标识存取，重复保存只更新写入时间；保存时清掉没有账号引用、超过保留时间没写入的，有账号引用的和
// 刚写入的都留着。
func TestModelNatives(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	if err := s.SaveModelNatives(ctx, map[string]string{"h1": `{"slug":"a"}`, "h2": `{"slug":"b"}`, "h3": `{"slug":"c"}`}); err != nil {
		t.Fatal(err)
	}
	a := &Account{Identity: "u1", Credential: "tok", ModelsJSON: `[{"id":"a","native":"h1"},{"id":"x"}]`}
	if err := s.CreateAccount(ctx, fakeEncryptor{}, a); err != nil {
		t.Fatal(err)
	}
	got, err := s.ModelNatives(ctx, []string{"h1", "h2", "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || string(got["h1"]) != `{"slug":"a"}` || string(got["h2"]) != `{"slug":"b"}` {
		t.Fatalf("按标识取：%v", got)
	}

	// h1（有引用）、h2（没引用）都过了保留时间，h3 刚写入过。
	old := nowMs() - 2*nativeKeep.Milliseconds()
	if _, err := s.writer.ExecContext(ctx, `UPDATE model_natives SET saved_at=? WHERE hash IN ('h1','h2')`, old); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveModelNatives(ctx, map[string]string{"h3": `{"slug":"c"}`, "h4": `{"slug":"d"}`}); err != nil {
		t.Fatal(err)
	}
	got, err = s.ModelNatives(ctx, []string{"h1", "h2", "h3", "h4"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["h2"]; ok || len(got) != 3 {
		t.Fatalf("只清掉没引用又过了保留时间的：%v", got)
	}
}

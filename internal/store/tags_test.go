package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// 标签：整体替换保留顺序；批量加不分大小写去重、超过上限时整体不加；批量去不分大小写；删账号连带删标签。
func TestAccountTags(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	enc := fakeEncryptor{}
	a := &Account{Identity: "id-a", Credential: "cred-a"}
	b := &Account{Identity: "id-b", Credential: "cred-b"}
	for _, x := range []*Account{a, b} {
		if err := s.CreateAccount(ctx, enc, x); err != nil {
			t.Fatal(err)
		}
	}
	tags := func(id int64) []string {
		t.Helper()
		got, err := s.GetAccount(ctx, enc, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.Tags
	}
	if got := tags(a.ID); got == nil || len(got) != 0 {
		t.Fatalf("没有标签时应为空切片，实际 %#v", got)
	}

	if err := s.SetAccountTags(ctx, a.ID, []string{"批次3", "Pro", "美国"}); err != nil {
		t.Fatal(err)
	}
	if got := tags(a.ID); !reflect.DeepEqual(got, []string{"批次3", "Pro", "美国"}) {
		t.Fatalf("应按添加先后读回，实际 %v", got)
	}
	if err := s.SetAccountTags(ctx, 999, []string{"x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("账号不存在应返回 ErrNotFound，实际 %v", err)
	}

	if err := s.AddAccountsTags(ctx, []int64{a.ID, b.ID}, []string{"pro", "家庭"}); err != nil {
		t.Fatal(err)
	}
	if got := tags(a.ID); !reflect.DeepEqual(got, []string{"批次3", "Pro", "美国", "家庭"}) {
		t.Fatalf("已有的标签（不分大小写）不重复加，实际 %v", got)
	}
	if got := tags(b.ID); !reflect.DeepEqual(got, []string{"pro", "家庭"}) {
		t.Fatalf("b 应加上两个标签，实际 %v", got)
	}

	many := make([]string, AccountTagsMax-1)
	for i := range many {
		many[i] = fmt.Sprintf("t%d", i)
	}
	if err := s.AddAccountsTags(ctx, []int64{a.ID, b.ID}, many); !errors.Is(err, ErrTooManyTags) {
		t.Fatalf("a 加完超过上限应返回 ErrTooManyTags，实际 %v", err)
	}
	if got := tags(b.ID); len(got) != 2 {
		t.Fatalf("超过上限时整体不加（b 也不加），实际 %v", got)
	}

	if err := s.RemoveAccountsTags(ctx, []int64{a.ID, b.ID}, []string{"PRO", "没有的"}); err != nil {
		t.Fatal(err)
	}
	if got := tags(a.ID); !reflect.DeepEqual(got, []string{"批次3", "美国", "家庭"}) {
		t.Fatalf("去标签不分大小写，实际 %v", got)
	}
	if err := s.DeleteAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, fmt.Sprintf(`SELECT count(*) FROM account_tags WHERE account_id=%d`, a.ID)); n != 0 {
		t.Fatalf("删账号后标签应连带删除，还剩 %d 条", n)
	}
}

// 全局改名和删除标签：改名不分大小写、位置不变；账号已有新名字时合并；只改大小写原地改；删除从所有账号去掉；
// 没有账号带这个标签时返回 ErrNotFound。
func TestRenameDeleteAccountTag(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	enc := fakeEncryptor{}
	a := &Account{Identity: "id-a", Credential: "cred-a"}
	b := &Account{Identity: "id-b", Credential: "cred-b"}
	for _, x := range []*Account{a, b} {
		if err := s.CreateAccount(ctx, enc, x); err != nil {
			t.Fatal(err)
		}
	}
	tags := func(id int64) []string {
		t.Helper()
		got, err := s.GetAccount(ctx, enc, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.Tags
	}
	if err := s.SetAccountTags(ctx, a.ID, []string{"美国", "批次3", "主力"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountTags(ctx, b.ID, []string{"批次3", "家庭"}); err != nil {
		t.Fatal(err)
	}

	// a 已有"主力"：批次3 合并进去；b 没有：原地改名，位置不变。
	if n, err := s.RenameAccountTag(ctx, "批次3", "主力"); err != nil || n != 2 {
		t.Fatalf("改名应涉及 2 个账号，实际 %d %v", n, err)
	}
	if got := tags(a.ID); !reflect.DeepEqual(got, []string{"美国", "主力"}) {
		t.Fatalf("a 应合并成一个主力，实际 %v", got)
	}
	if got := tags(b.ID); !reflect.DeepEqual(got, []string{"主力", "家庭"}) {
		t.Fatalf("b 应原地改名，实际 %v", got)
	}

	if err := s.SetAccountTags(ctx, a.ID, []string{"pro", "美国"}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RenameAccountTag(ctx, "PRO", "Pro"); err != nil || n != 1 {
		t.Fatalf("只改大小写：%d %v", n, err)
	}
	if got := tags(a.ID); !reflect.DeepEqual(got, []string{"Pro", "美国"}) {
		t.Fatalf("只改大小写应原地改，实际 %v", got)
	}
	if _, err := s.RenameAccountTag(ctx, "没有的", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("没有账号带这个标签应返回 ErrNotFound，实际 %v", err)
	}

	if err := s.SetAccountTags(ctx, b.ID, []string{"家庭", "美国"}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeleteAccountTag(ctx, "美国"); err != nil || n != 2 {
		t.Fatalf("删除应涉及 2 个账号，实际 %d %v", n, err)
	}
	if got := tags(a.ID); !reflect.DeepEqual(got, []string{"Pro"}) {
		t.Fatalf("a 删除后：%v", got)
	}
	if got := tags(b.ID); !reflect.DeepEqual(got, []string{"家庭"}) {
		t.Fatalf("b 删除后：%v", got)
	}
	if _, err := s.DeleteAccountTag(ctx, "美国"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("再删应返回 ErrNotFound，实际 %v", err)
	}
}

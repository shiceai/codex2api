package store

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/shiceai/codex2api/ddl"
)

// 答题记录：每个账号只留最近 QuizKeep 条，最近 n 条按账号分组、回答截短，中位数按 ID 写，清空和删账号连带删。
func TestQuizResults(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	a := &Account{Identity: "id-a", Credential: "cred-a"}
	b := &Account{Identity: "id-b", Credential: "cred-b"}
	for _, acc := range []*Account{a, b} {
		if err := s.CreateAccount(ctx, fakeEncryptor{}, acc); err != nil {
			t.Fatal(err)
		}
	}
	add := func(accountID int64, i int) *QuizResult {
		t.Helper()
		q := &QuizResult{AccountID: accountID, BatchID: 1, CreatedAt: int64(i), Question: "candy", QuestionName: "糖果题",
			Expected: "21", Model: "m", Effort: "high", Outcome: QuizCorrect, Answer: strings.Repeat("答", 300),
			ReasoningTokens: int64(100 + i)}
		if err := s.AddQuizResult(ctx, q); err != nil {
			t.Fatal(err)
		}
		if q.ID == 0 {
			t.Fatal("没有填 ID")
		}
		return q
	}
	var last *QuizResult
	for i := range QuizKeep + 5 {
		last = add(a.ID, i)
	}
	first := add(b.ID, 0)

	got, err := s.QuizResults(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != QuizKeep || got[0].ID != last.ID || got[len(got)-1].CreatedAt != 5 {
		t.Fatalf("应只留最近 %d 条、新的在前：%d 条，第一条 %d，最后一条 created_at %d", QuizKeep, len(got), got[0].ID, got[len(got)-1].CreatedAt)
	}
	if got[0].Answer != last.Answer || got[0].Expected != "21" || got[0].Effort != "high" {
		t.Fatalf("字段没读回来：%+v", got[0])
	}

	recent, err := s.RecentQuizResults(ctx, 3, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 2 || len(recent[a.ID]) != 3 || len(recent[b.ID]) != 1 || recent[a.ID][0].ID != last.ID {
		t.Fatalf("最近记录不对：%+v", recent)
	}
	if n := len([]rune(recent[a.ID][0].Answer)); n != 10 {
		t.Fatalf("回答应截到 10 个字符，实际 %d", n)
	}

	if err := s.SetQuizMedian(ctx, []int64{last.ID, first.ID}, 777); err != nil {
		t.Fatal(err)
	}
	recent, _ = s.RecentQuizResults(ctx, 1, 10)
	if recent[a.ID][0].ReasoningMedian != 777 || recent[b.ID][0].ReasoningMedian != 777 {
		t.Fatalf("中位数没写上：%+v", recent)
	}

	if err := s.DeleteQuizResults(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.QuizResults(ctx, a.ID); len(got) != 0 {
		t.Fatalf("清空后还剩 %d 条", len(got))
	}
	if err := s.DeleteAccount(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if recent, _ := s.RecentQuizResults(ctx, 10, 10); len(recent) != 0 {
		t.Fatalf("删账号后应没有记录：%+v", recent)
	}
}

// 按请求 ID 找答题记录；升级前记在账号检测（Key 0）下的降智检测用量，迁移时按答题记录的请求 ID 改到 Key -1，
// 账号检测的不动。
func TestQuizUsageKey(t *testing.T) {
	dir := t.TempDir()
	before := fstest.MapFS{}
	names, err := fs.Glob(ddl.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if name < "20261216_002" {
			data, err := fs.ReadFile(ddl.FS, name)
			if err != nil {
				t.Fatal(err)
			}
			before[name] = &fstest.MapFile{Data: data}
		}
	}
	ctx := context.Background()
	old := mustOpen(t, dir, before)
	// 旧库按当时的表结构直接写（现在的 DAO 会写到后来才加的列）。
	res, err := old.execCtx(ctx, `INSERT INTO accounts (identity,credential_enc,created_at,updated_at) VALUES ('id-a','cred-a',1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	acc := &Account{}
	if acc.ID, err = res.LastInsertId(); err != nil {
		t.Fatal(err)
	}
	if err := old.AddQuizResult(ctx, &QuizResult{AccountID: acc.ID, BatchID: 1, Question: "candy", QuestionName: "糖果题",
		Expected: "21", Model: "m", Outcome: QuizCorrect, RequestID: "rq"}); err != nil {
		t.Fatal(err)
	}
	if _, err := old.execCtx(ctx, `INSERT INTO usage_records (request_id,api_key_id,account_id,status_code,created_at)
		VALUES ('rq',0,?1,200,1),('probe',0,?1,200,2),('client',3,?1,200,3)`, acc.ID); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	keys := map[string]int64{}
	recs, err := s.RecentUsage(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		keys[r.RequestID] = r.APIKeyID
	}
	if keys["rq"] != -1 || keys["probe"] != 0 || keys["client"] != 3 {
		t.Fatalf("迁移后的 Key：%v", keys)
	}
	q, err := s.QuizResultByRequest(ctx, acc.ID, "rq")
	if err != nil || q.Question != "candy" || q.Outcome != QuizCorrect {
		t.Fatalf("按请求 ID 找答题记录：%+v %v", q, err)
	}
	for _, id := range []string{"probe", ""} {
		if _, err := s.QuizResultByRequest(ctx, acc.ID, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("请求 %q 不是降智检测：%v", id, err)
		}
	}
	if _, err := s.QuizResultByRequest(ctx, acc.ID+1, "rq"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("别的账号不应找到：%v", err)
	}
}

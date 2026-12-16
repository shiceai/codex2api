package relay

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
)

func TestGradeQuiz(t *testing.T) {
	contains := QuizQuestion{Answer: "21", Match: QuizContains}
	exact := QuizQuestion{Answer: "21", Match: QuizExact}
	word := QuizQuestion{Answer: "Paris", Match: QuizContains}
	cases := []struct {
		q      QuizQuestion
		answer string
		want   bool
	}{
		{contains, "答案是 21。", true},
		{contains, "21", true},
		{contains, "至少要取 21 个", true},
		{contains, "最少 21个", true},
		{contains, "１２１", false},       // 全角也按数字看，21 挨着 1
		{contains, "２１", true},         // 全角转半角
		{contains, "121 或 210", false}, // 两处都挨着数字
		{contains, "121 或 21", true},   // 第二处单独
		{contains, "二十一", false},
		{contains, "", false},
		{exact, "21", true},
		{exact, " 21\n", true},
		{exact, "```\n21\n```", true},
		{exact, "```text\n21\n```", true},
		{exact, "21。", false},
		{word, "the answer is PARIS", true},
		{word, "Parisian", true}, // 答案不以数字开头结尾时不看边界
		{QuizQuestion{Answer: "", Match: QuizContains}, "anything", false},
	}
	for _, c := range cases {
		if got := gradeQuiz(c.q, c.answer); got != c.want {
			t.Errorf("%s %q 判 %q：got %v want %v", c.q.Match, c.q.Answer, c.answer, got, c.want)
		}
	}
}

// 回答：有 final_answer 的消息时只取它们，没有时取全部消息；推理条目不算。
func TestQuizAnswer(t *testing.T) {
	phased := `{"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"想一想"}]},
		{"type":"message","phase":"commentary","content":[{"type":"output_text","text":"我先算一下。"}]},
		{"type":"message","phase":"final_answer","content":[{"type":"output_text","text":"21"}]}]}`
	if got := quizAnswer([]byte(phased)); got != "21" {
		t.Fatalf("有 final_answer：%q", got)
	}
	plain := `{"output":[{"type":"message","content":[{"type":"output_text","text":" 答案："},{"type":"output_text","text":"21 "}]}]}`
	if got := quizAnswer([]byte(plain)); got != "答案：21" {
		t.Fatalf("没有 phase：%q", got)
	}
	if got := quizAnswer([]byte(`not json`)); got != "" {
		t.Fatalf("坏响应：%q", got)
	}
	if got := median([]int64{5, 1, 3}); got != 3 {
		t.Fatalf("奇数个中位数 %d", got)
	}
	if got := median([]int64{4, 1, 3, 10}); got != 3 {
		t.Fatalf("偶数个中位数 %d", got)
	}
}

// waitQuiz 等当前检测结束，返回最终进度。
func waitQuiz(t *testing.T, r *Relay) QuizJob {
	t.Helper()
	r.quiz.mu.Lock()
	done := r.quiz.done
	r.quiz.mu.Unlock()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("检测没有结束")
	}
	return *r.QuizStatus()
}

// 批量检测：模型目录里没有的、停用的账号跳过；答对答错按回答判，限流的账号冷却后剩下的题不问；请求只有题目和推理强度，
// 记进用量（Key 为 ProbeKeyID，请求 ID 对得上）；同一道题有效回答够 3 条时写推理 Token 中位数。
func TestQuizBatch(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a", "b", "c", "d", "e")
	for _, k := range []string{"a", "b", "c", "e"} {
		e.setCatalog(k, "m1")
	}
	e.setCatalog("d", "m2")
	if err := e.store.SetAccountStatus(ctx, e.ids["c"], store.StatusDisabled, "manual"); err != nil {
		t.Fatal(err)
	}
	e.up.Script("b", mockupstream.Capacity)
	// 模拟上游回 "Hello from <令牌> (<模型>)."：a 答对，e 答错。
	q := QuizQuestion{ID: "q1", Name: "认人", Prompt: "你是谁？", Answer: "hello from a", Match: QuizContains}
	spec := QuizSpec{Accounts: []int64{e.ids["a"], e.ids["b"], e.ids["c"], e.ids["d"], e.ids["e"]}, Questions: []QuizQuestion{q},
		Model: "m1", Effort: "high", Runs: 2}
	job, err := e.relay.StartQuiz(ctx, spec, Request{ClientIP: "10.0.0.9", UserAgent: "admin-ui"})
	if err != nil {
		t.Fatal(err)
	}
	if job.Total != 6 || len(job.SkippedAccounts) != 2 {
		t.Fatalf("开始时：%+v", job)
	}
	reasons := map[int64]string{}
	for _, s := range job.SkippedAccounts {
		reasons[s.ID] = s.Reason
	}
	if reasons[e.ids["c"]] != "已停用" || reasons[e.ids["d"]] != "模型目录里没有这个模型" {
		t.Fatalf("跳过原因：%v", reasons)
	}
	if _, err := e.relay.StartQuiz(ctx, spec, Request{}); !errors.Is(err, ErrQuizRunning) {
		t.Fatalf("同时只能有一个检测：%v", err)
	}

	job = waitQuiz(t, e.relay)
	if job.Correct != 2 || job.Wrong != 2 || job.Failed != 1 || job.Skipped != 1 || len(job.Running)+len(job.Queued) != 0 {
		t.Fatalf("结束时：%+v", job)
	}
	body := e.up.LastBody("a")
	if body["model"] != "m1" || body["tools"] != nil || body["instructions"] != nil {
		t.Fatalf("请求体：%v", body)
	}
	if r, _ := body["reasoning"].(map[string]any); r["effort"] != "high" {
		t.Fatalf("推理强度：%v", body["reasoning"])
	}

	results := func(key string) []store.QuizResult {
		t.Helper()
		got, err := e.store.QuizResults(ctx, e.ids[key])
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	a := results("a")
	if len(a) != 2 || a[0].Outcome != store.QuizCorrect || a[0].Answer != "Hello from a (m1)." || a[0].Expected != "hello from a" ||
		a[0].QuestionName != "认人" || a[0].Effort != "high" || a[0].ReasoningTokens != 3 || a[0].BatchID != job.ID {
		t.Fatalf("a 的记录：%+v", a)
	}
	if a[0].ReasoningMedian != 3 {
		t.Fatalf("a、e 共 4 条有效回答，应写中位数 3：%d", a[0].ReasoningMedian)
	}
	if got := results("e"); len(got) != 2 || got[0].Outcome != store.QuizWrong {
		t.Fatalf("e 的记录：%+v", got)
	}
	b := results("b")
	if len(b) != 1 || b[0].Outcome != store.QuizFailed || b[0].Status != 429 || b[0].ErrorKind == "" || b[0].ReasoningMedian != 0 {
		t.Fatalf("b 限流一次后不再问：%+v", b)
	}
	if n, _ := e.up.Calls("b"); n != 1 {
		t.Fatalf("b 被问了 %d 次", n)
	}
	if len(results("c"))+len(results("d")) != 0 {
		t.Fatal("跳过的账号不应有记录")
	}
	rec, _ := e.usageByRequest(a[0].RequestID)
	if rec.APIKeyID != ProbeKeyID || rec.Reasoning != "high" || rec.ClientIP != "10.0.0.9" {
		t.Fatalf("用量记录：%+v", rec)
	}
}

// 单个账号：停用的也检测；模型目录里没有时报没有能检测的账号。停止后不再出新题；服务关闭打断的题不记。
func TestQuizSingleAndStop(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a", "b")
	e.setCatalog("a", "m1")
	e.setCatalog("b", "m1")
	if err := e.store.SetAccountStatus(ctx, e.ids["a"], store.StatusDisabled, "manual"); err != nil {
		t.Fatal(err)
	}
	q := BuiltinQuizQuestions()[0]
	var none *QuizNoAccountError
	if _, err := e.relay.StartQuiz(ctx, QuizSpec{Accounts: []int64{e.ids["a"]}, Questions: []QuizQuestion{q}, Model: "m2"}, Request{}); !errors.As(err, &none) ||
		len(none.Skips) != 1 || none.Skips[0].Reason != "模型目录里没有这个模型" {
		t.Fatalf("没有这个模型：%v", err)
	}
	if _, err := e.relay.StartQuiz(ctx, QuizSpec{Accounts: []int64{e.ids["a"]}, Questions: []QuizQuestion{q}, Model: "m1", Runs: 3}, Request{}); err != nil {
		t.Fatal(err)
	}
	job := waitQuiz(t, e.relay)
	if job.Total != 3 || job.Wrong != 3 {
		t.Fatalf("停用的单个账号也检测（回答里没有 21，算答错）：%+v", job)
	}

	// 停止：b 的第一题卡住，停止后它答完（这里由服务关闭打断）就不再出题。
	e.up.Script("b", mockupstream.StallStream)
	if _, err := e.relay.StartQuiz(ctx, QuizSpec{Accounts: []int64{e.ids["b"]}, Questions: []QuizQuestion{q}, Model: "m1", Runs: 3}, Request{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for n, _ := e.up.Calls("b"); n == 0; n, _ = e.up.Calls("b") {
		if time.Now().After(deadline) {
			t.Fatal("b 没开始答题")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if j := e.relay.StopQuiz(); !j.Stopping || j.FinishedAt != 0 || len(j.Running) != 1 {
		t.Fatalf("停止中：%+v", j)
	}
	e.relay.stopQuiz(ctx)
	job = *e.relay.QuizStatus()
	if job.FinishedAt == 0 || job.Skipped != 3 || job.Failed+job.Correct+job.Wrong != 0 {
		t.Fatalf("停止后：%+v", job)
	}
	if got, _ := e.store.QuizResults(ctx, e.ids["b"]); len(got) != 0 {
		t.Fatalf("被打断的题不应记下：%+v", got)
	}
	if n, _ := e.up.Calls("b"); n != 1 {
		t.Fatalf("停止后不应再出题，b 被问了 %d 次", n)
	}
}

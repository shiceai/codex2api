package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

// 降智检测的管理接口：题库（内置题在前，新题分配 ID，校验），开始检测（校验参数、账号都不能检测时说明原因），
// 进度和各账号最近的答题，账号的答题记录和清空。模拟上游回 "Hello from <令牌> (<模型>)."。
func TestAdminQuiz(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	id := importTestAccount(t, srv, "tok_a")
	model := mockupstream.DefaultModels[0]

	type state struct {
		Job       *relay.QuizJob                `json:"job"`
		Questions []relay.QuizQuestion          `json:"questions"`
		Recent    map[string][]store.QuizResult `json:"recent"`
	}
	get := func() state {
		t.Helper()
		var s state
		decode(t, doReq(t, srv, http.MethodGet, "/api/admin/quiz", nil, ""), &s)
		return s
	}
	s := get()
	if s.Job != nil || len(s.Questions) != 1 || s.Questions[0].ID != "candy" || !s.Questions[0].Builtin || len(s.Recent) != 0 {
		t.Fatalf("初始：%+v", s)
	}

	// 题库：新题分配 ID；判定方式不对、超过 20 道、和内置题重 ID 的拒绝。
	var bank struct {
		Questions []relay.QuizQuestion `json:"questions"`
	}
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/quiz/questions", nil,
		`{"questions":[{"name":" 认人 ","prompt":"你是谁？","answer":"hello from tok_a","match":"contains"}]}`), &bank)
	if len(bank.Questions) != 2 || bank.Questions[1].Name != "认人" || !strings.HasPrefix(bank.Questions[1].ID, "q") || bank.Questions[1].Builtin {
		t.Fatalf("保存题库：%+v", bank.Questions)
	}
	custom := bank.Questions[1].ID
	for _, body := range []string{
		`{"questions":[{"name":"x","prompt":"x","answer":"x","match":"fuzzy"}]}`,
		`{"questions":[{"id":"candy","name":"x","prompt":"x","answer":"x","match":"exact"}]}`,
		`{"questions":[{"name":"","prompt":"x","answer":"x","match":"exact"}]}`,
		`{"questions":[` + strings.Repeat(`{"name":"x","prompt":"x","answer":"x","match":"exact"},`, 20) + `{"name":"x","prompt":"x","answer":"x","match":"exact"}]}`,
	} {
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/quiz/questions", nil, body); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("应拒绝 %s：%d", body[:40], resp.StatusCode)
		}
	}
	if got := get().Questions; len(got) != 2 || got[1].ID != custom {
		t.Fatalf("拒绝的保存不应改题库：%+v", got)
	}

	// 开始检测的参数校验。
	start := func(body string) *http.Response {
		return doReq(t, srv, http.MethodPost, "/api/admin/quiz", nil, body)
	}
	for _, body := range []string{
		fmt.Sprintf(`{"account_ids":[%d],"questions":["nope"],"model":%q,"runs":1}`, id, model),
		fmt.Sprintf(`{"account_ids":[%d],"questions":["candy"],"model":%q,"runs":11}`, id, model),
		fmt.Sprintf(`{"account_ids":[%d],"questions":["candy"],"model":%q,"effort":"HIGH","runs":1}`, id, model),
		fmt.Sprintf(`{"account_ids":[],"questions":["candy"],"model":%q,"runs":1}`, model),
	} {
		if resp := start(body); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("应拒绝 %s：%d", body, resp.StatusCode)
		}
	}
	resp := start(fmt.Sprintf(`{"account_ids":[%d],"questions":["candy"],"model":"no-such-model","runs":1}`, id))
	if body := readBody(resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "模型目录里没有这个模型") {
		t.Fatalf("没有这个模型：%d %s", resp.StatusCode, body)
	}

	var job relay.QuizJob
	decode(t, start(fmt.Sprintf(`{"account_ids":[%d,%d],"questions":["candy",%q],"model":%q,"effort":"high","runs":1}`, id, id, custom, model)), &job)
	if job.Total != 2 || job.Model != model || job.Effort != "high" {
		t.Fatalf("开始：%+v", job)
	}
	deadline := time.Now().Add(10 * time.Second)
	for s = get(); s.Job == nil || s.Job.FinishedAt == 0; s = get() {
		if time.Now().After(deadline) {
			t.Fatalf("检测没结束：%+v", s.Job)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if s.Job.Correct != 1 || s.Job.Wrong != 1 {
		t.Fatalf("结束：%+v", s.Job)
	}
	recent := s.Recent[fmt.Sprint(id)]
	if len(recent) != 2 || recent[0].Question != custom || recent[0].Outcome != store.QuizCorrect || recent[1].Outcome != store.QuizWrong {
		t.Fatalf("最近的答题：%+v", recent)
	}

	path := fmt.Sprintf("/api/admin/accounts/%d/quiz", id)
	var hist struct {
		Results []store.QuizResult `json:"results"`
	}
	decode(t, doReq(t, srv, http.MethodGet, path, nil, ""), &hist)
	if len(hist.Results) != 2 || hist.Results[1].Expected != "21" || hist.Results[1].QuestionName != "糖果题" {
		t.Fatalf("答题记录：%+v", hist.Results)
	}
	if resp := doReq(t, srv, http.MethodDelete, path, nil, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("清空：%d", resp.StatusCode)
	}
	decode(t, doReq(t, srv, http.MethodGet, path, nil, ""), &hist)
	if len(hist.Results) != 0 {
		t.Fatalf("清空后：%+v", hist.Results)
	}
}

func TestQuizSkipMessage(t *testing.T) {
	got := quizSkipMessage([]relay.QuizSkip{{ID: 1, Reason: "已停用"}, {ID: 2, Reason: "这个模型在冷却"}, {ID: 3, Reason: "已停用"}})
	if got != "选中的账号都不能检测：2 个已停用、1 个这个模型在冷却" {
		t.Fatal(got)
	}
	if got := quizSkipMessage([]relay.QuizSkip{{ID: 1, Reason: "已停用"}}); got != "不能检测：已停用" {
		t.Fatal(got)
	}
}

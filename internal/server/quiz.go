package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/shiceai/codex2api/internal/relay"
)

// 降智检测（见 relay/quiz.go）：账号页发起检测、看进度和结果，管理题库。
const (
	// quizRecentRuns 是账号列表每个账号显示的最近答题数，quizRecentAnswer 是其中回答截到多少个字符（悬停提示用）。
	quizRecentRuns   = 10
	quizRecentAnswer = 120
	// 题库：最多 quizBankMax 道自定义题，名称、题目、答案的字数上限。
	quizBankMax   = 20
	quizNameMax   = 30
	quizPromptMax = 8000
	quizAnswerMax = 200
	quizEffortMax = 16
	quizModelMax  = 128
)

// quizBankSetting 是题库里的自定义题（内置题不存）。
var quizBankSetting = jsonSetting[[]relay.QuizQuestion]{
	key: "quiz_questions", name: "降智检测题库", limit: 1 << 20,
	defaults: func() []relay.QuizQuestion { return []relay.QuizQuestion{} },
	validate: validateQuizBank,
}

// quizQuestions 返回全部检测题：内置题在前，再是题库里的。
func (s *Service) quizQuestions(r *http.Request) ([]relay.QuizQuestion, error) {
	bank, err := quizBankSetting.load(r.Context(), s.store)
	if err != nil {
		return nil, err
	}
	return append(relay.BuiltinQuizQuestions(), bank...), nil
}

// adminQuiz 返回检测进度（没检测过时为 null）、全部检测题和各账号最近的答题记录（账号 ID → 新的在前）。
func (s *Service) adminQuiz(w http.ResponseWriter, r *http.Request) {
	questions, err := s.quizQuestions(r)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	recent, err := s.store.RecentQuizResults(r.Context(), quizRecentRuns, quizRecentAnswer)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": s.relay.QuizStatus(), "questions": questions, "recent": recent})
}

// adminStartQuiz 开始一次检测：选中的账号每道题答 runs 次，在后台跑，返回刚开始时的进度。
func (s *Service) adminStartQuiz(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountIDs []int64  `json:"account_ids"`
		Questions  []string `json:"questions"`
		Model      string   `json:"model"`
		Effort     string   `json:"effort"`
		Runs       int      `json:"runs"`
	}
	if !decodeAdminJSON(w, r, 1<<16, &req) {
		return
	}
	all, err := s.quizQuestions(r)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	spec := relay.QuizSpec{Model: strings.TrimSpace(req.Model), Effort: strings.TrimSpace(req.Effort), Runs: req.Runs}
	for _, id := range req.AccountIDs {
		if !slices.Contains(spec.Accounts, id) {
			spec.Accounts = append(spec.Accounts, id)
		}
	}
	for _, id := range req.Questions {
		i := slices.IndexFunc(all, func(q relay.QuizQuestion) bool { return q.ID == id })
		if i < 0 {
			adminError(w, http.StatusBadRequest, "题库里没有这道题，刷新后再试")
			return
		}
		if !slices.ContainsFunc(spec.Questions, func(q relay.QuizQuestion) bool { return q.ID == id }) {
			spec.Questions = append(spec.Questions, all[i])
		}
	}
	switch {
	case len(spec.Accounts) == 0:
		adminError(w, http.StatusBadRequest, "没有选账号")
		return
	case len(spec.Questions) == 0:
		adminError(w, http.StatusBadRequest, "没有选题目")
		return
	case spec.Model == "" || len(spec.Model) > quizModelMax:
		adminError(w, http.StatusBadRequest, "没有选模型")
		return
	case !validEffort(spec.Effort):
		adminError(w, http.StatusBadRequest, "推理强度不对")
		return
	case spec.Runs < 1 || spec.Runs > relay.QuizMaxRuns:
		adminError(w, http.StatusBadRequest, fmt.Sprintf("每道题答 1～%d 次", relay.QuizMaxRuns))
		return
	case len(spec.Accounts)*len(spec.Questions)*spec.Runs > relay.QuizMaxTotal:
		adminError(w, http.StatusBadRequest, fmt.Sprintf("一次最多答 %d 道题（账号数 × 题数 × 次数）", relay.QuizMaxTotal))
		return
	}
	job, err := s.relay.StartQuiz(r.Context(), spec, relay.Request{ClientIP: clientIP(r), UserAgent: r.UserAgent()})
	var none *relay.QuizNoAccountError
	switch {
	case errors.Is(err, relay.ErrQuizRunning):
		adminError(w, http.StatusConflict, "已有检测在进行，等它结束或停止后再开始")
		return
	case errors.As(err, &none):
		adminError(w, http.StatusBadRequest, quizSkipMessage(none.Skips))
		return
	case err != nil:
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// quizSkipMessage 说明为什么没有能检测的账号：一个账号时直接写原因，多个时按原因合计，如"2 个已停用、1 个这个模型在冷却"。
func quizSkipMessage(skips []relay.QuizSkip) string {
	if len(skips) == 1 {
		return "不能检测：" + skips[0].Reason
	}
	var reasons []string
	count := map[string]int{}
	for _, s := range skips {
		if count[s.Reason] == 0 {
			reasons = append(reasons, s.Reason)
		}
		count[s.Reason]++
	}
	parts := make([]string, len(reasons))
	for i, reason := range reasons {
		parts[i] = fmt.Sprintf("%d 个%s", count[reason], reason)
	}
	return "选中的账号都不能检测：" + strings.Join(parts, "、")
}

// validEffort 报告推理强度是不是空（不带）或一个小写单词（具体档位由模型目录给，不对的上游会拒）。
func validEffort(effort string) bool {
	if len(effort) > quizEffortMax {
		return false
	}
	for _, c := range effort {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

// adminStopQuiz 停止正在跑的检测：不再出新题，正在答的答完。返回进度。
func (s *Service) adminStopQuiz(w http.ResponseWriter, r *http.Request) {
	job := s.relay.StopQuiz()
	if job == nil {
		adminError(w, http.StatusNotFound, "没有在进行的检测")
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// adminUpdateQuizBank 整体替换题库里的自定义题：新题（没有 ID）分配 ID，返回全部检测题。
func (s *Service) adminUpdateQuizBank(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Questions []relay.QuizQuestion `json:"questions"`
	}
	if !decodeAdminJSON(w, r, quizBankSetting.limit, &req) {
		return
	}
	bank := make([]relay.QuizQuestion, 0, len(req.Questions))
	for _, q := range req.Questions {
		q.Name, q.Prompt, q.Answer = strings.TrimSpace(q.Name), strings.TrimSpace(q.Prompt), strings.TrimSpace(q.Answer)
		q.Builtin = false
		if q.ID == "" {
			q.ID = newQuizID()
		}
		bank = append(bank, q)
	}
	if err := validateQuizBank(bank); err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, err := json.Marshal(bank)
	if err == nil {
		err = s.store.SetSetting(r.Context(), quizBankSetting.key, string(raw))
	}
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "已保存降智检测题库", "questions", len(bank))
	writeJSON(w, http.StatusOK, map[string]any{"questions": append(relay.BuiltinQuizQuestions(), bank...)})
}

// validateQuizBank 检查题库：最多 quizBankMax 道，ID 不重复、不和内置题重复，名称、题目、答案不为空且不超长，判定方式认得。
func validateQuizBank(bank []relay.QuizQuestion) error {
	if len(bank) > quizBankMax {
		return fmt.Errorf("题库最多 %d 道题", quizBankMax)
	}
	ids := map[string]bool{}
	for _, q := range relay.BuiltinQuizQuestions() {
		ids[q.ID] = true
	}
	for i, q := range bank {
		n := i + 1
		switch {
		case q.ID == "" || ids[q.ID]:
			return fmt.Errorf("第 %d 道题的 ID 重复", n)
		case q.Name == "" || utf8.RuneCountInString(q.Name) > quizNameMax:
			return fmt.Errorf("第 %d 道题的名称要填，最多 %d 个字", n, quizNameMax)
		case q.Prompt == "" || utf8.RuneCountInString(q.Prompt) > quizPromptMax:
			return fmt.Errorf("第 %d 道题的题目要填，最多 %d 个字", n, quizPromptMax)
		case q.Answer == "" || utf8.RuneCountInString(q.Answer) > quizAnswerMax:
			return fmt.Errorf("第 %d 道题的答案要填，最多 %d 个字", n, quizAnswerMax)
		case q.Match != relay.QuizExact && q.Match != relay.QuizContains:
			return fmt.Errorf("第 %d 道题的判定方式不对", n)
		}
		ids[q.ID] = true
	}
	return nil
}

// newQuizID 生成自定义题的 ID：q 加 8 位十六进制。
func newQuizID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "q" + hex.EncodeToString(b[:])
}

// adminAccountQuiz 返回账号的答题记录（新的在前，最多 store.QuizKeep 条）。
func (s *Service) adminAccountQuiz(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	results, err := s.store.QuizResults(r.Context(), id)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// adminClearAccountQuiz 清空账号的答题记录。
func (s *Service) adminClearAccountQuiz(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteQuizResults(r.Context(), id); err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "已清空账号的降智检测记录", "account_id", id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

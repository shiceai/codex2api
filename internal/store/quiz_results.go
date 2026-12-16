package store

import (
	"context"
	"strings"
)

// 降智检测的结果（见 quiz_results 表）。
const (
	QuizCorrect = "correct"
	QuizWrong   = "wrong"
	QuizFailed  = "failed"
)

// QuizKeep 是每个账号留的答题记录条数。
const QuizKeep = 50

// QuizResult 是一次答题（见 quiz_results 表），时间是 Unix 毫秒。
type QuizResult struct {
	ID              int64  `json:"id"`
	AccountID       int64  `json:"account_id"`
	BatchID         int64  `json:"batch_id"`
	CreatedAt       int64  `json:"created_at"`
	Question        string `json:"question"`
	QuestionName    string `json:"question_name"`
	Expected        string `json:"expected"`
	Model           string `json:"model"`
	Effort          string `json:"effort,omitempty"`
	Outcome         string `json:"outcome"`
	Answer          string `json:"answer,omitempty"`
	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	ReasoningTokens int64  `json:"reasoning_tokens"`
	ReasoningMedian int64  `json:"reasoning_median,omitempty"`
	DurationMs      int64  `json:"duration_ms"`
	ServedModel     string `json:"served_model,omitempty"`
	RequestID       string `json:"request_id,omitempty"`
	Status          int    `json:"status,omitempty"`
	ErrorKind       string `json:"error_kind,omitempty"`
	Error           string `json:"error,omitempty"`
}

const quizColumns = `id,account_id,batch_id,created_at,question,question_name,expected,model,effort,outcome,answer,
	input_tokens,output_tokens,reasoning_tokens,reasoning_median,duration_ms,served_model,request_id,status,error_kind,error`

// AddQuizResult 记下一次答题（填上 ID），顺带删掉这个账号最近 QuizKeep 条以外的记录。
func (s *Store) AddQuizResult(ctx context.Context, q *QuizResult) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`INSERT INTO quiz_results (account_id,batch_id,created_at,question,question_name,expected,model,effort,outcome,answer,
		 input_tokens,output_tokens,reasoning_tokens,reasoning_median,duration_ms,served_model,request_id,status,error_kind,error)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		q.AccountID, q.BatchID, q.CreatedAt, q.Question, q.QuestionName, q.Expected, q.Model, q.Effort, q.Outcome, q.Answer,
		q.InputTokens, q.OutputTokens, q.ReasoningTokens, q.ReasoningMedian, q.DurationMs, q.ServedModel, q.RequestID,
		q.Status, q.ErrorKind, q.Error)
	if err != nil {
		return err
	}
	if q.ID, err = res.LastInsertId(); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM quiz_results WHERE account_id=? AND id NOT IN
		 (SELECT id FROM quiz_results WHERE account_id=? ORDER BY id DESC LIMIT ?)`,
		q.AccountID, q.AccountID, QuizKeep); err != nil {
		return err
	}
	return tx.Commit()
}

// SetQuizMedian 把一组答题记录的推理 Token 中位数写成 median（检测结束时按同题、同模型、同强度分组写）。
func (s *Store) SetQuizMedian(ctx context.Context, ids []int64, median int64) error {
	if len(ids) == 0 {
		return nil
	}
	args := make([]any, 0, len(ids)+1)
	args = append(args, median)
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := s.execCtx(ctx, `UPDATE quiz_results SET reasoning_median=? WHERE id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	return err
}

// QuizResults 返回账号的答题记录，新的在前，最多 QuizKeep 条。
func (s *Store) QuizResults(ctx context.Context, accountID int64) ([]QuizResult, error) {
	return s.queryQuiz(ctx, `SELECT `+quizColumns+` FROM quiz_results WHERE account_id=? ORDER BY id DESC LIMIT ?`,
		accountID, QuizKeep)
}

// RecentQuizResults 返回各账号最近 n 条答题记录（新的在前），回答截到前 answerLen 个字符；没有记录的账号不在表里。
func (s *Store) RecentQuizResults(ctx context.Context, n, answerLen int) (map[int64][]QuizResult, error) {
	cols := strings.Replace(quizColumns, "answer,", "substr(answer,1,?),", 1)
	list, err := s.queryQuiz(ctx, `SELECT `+cols+` FROM (SELECT *, ROW_NUMBER() OVER (PARTITION BY account_id ORDER BY id DESC) AS rn
		FROM quiz_results) WHERE rn<=? ORDER BY account_id, id DESC`, answerLen, n)
	if err != nil {
		return nil, err
	}
	out := map[int64][]QuizResult{}
	for _, q := range list {
		out[q.AccountID] = append(out[q.AccountID], q)
	}
	return out, nil
}

// QuizResultByRequest 返回账号的一次答题记录（按本服务的请求 ID，见用量记录），没有时返回 ErrNotFound。
func (s *Store) QuizResultByRequest(ctx context.Context, accountID int64, requestID string) (*QuizResult, error) {
	list, err := s.queryQuiz(ctx, `SELECT `+quizColumns+` FROM quiz_results WHERE account_id=? AND request_id=? LIMIT 1`,
		accountID, requestID)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 || requestID == "" {
		return nil, ErrNotFound
	}
	return &list[0], nil
}

// DeleteQuizResults 删掉账号的全部答题记录。
func (s *Store) DeleteQuizResults(ctx context.Context, accountID int64) error {
	_, err := s.execCtx(ctx, `DELETE FROM quiz_results WHERE account_id=?`, accountID)
	return err
}

func (s *Store) queryQuiz(ctx context.Context, query string, args ...any) ([]QuizResult, error) {
	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []QuizResult{}
	for rows.Next() {
		var q QuizResult
		if err := rows.Scan(&q.ID, &q.AccountID, &q.BatchID, &q.CreatedAt, &q.Question, &q.QuestionName, &q.Expected,
			&q.Model, &q.Effort, &q.Outcome, &q.Answer, &q.InputTokens, &q.OutputTokens, &q.ReasoningTokens,
			&q.ReasoningMedian, &q.DurationMs, &q.ServedModel, &q.RequestID, &q.Status, &q.ErrorKind, &q.Error); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

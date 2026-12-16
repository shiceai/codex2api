package relay

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
)

// 降智检测：用指定账号答有标准答案的题（内置的糖果题和管理端题库里的题），看答没答对、推理用了多少 Token。
// 和账号检测走同一条调用路径（不选号、不占并发名额、不看冷却），请求只有题目（不带工具和系统提示）、推理强度照管理端
// 选的；记进用量（API Key 为 ProbeKeyID），失败同样冷却或停用。只由管理端手动发起：一次只跑一个检测任务，在后台跑，
// 同时最多答 quizConcurrency 道题，同一个账号的题按顺序答。
const (
	quizConcurrency = 3
	// quizTimeout 是一道题最多等多久（推理强度高时要想一阵）。
	quizTimeout = 5 * time.Minute
	// quizAnswerLimit、quizErrorLimit 是记下的回答、失败原因最多多少个字符。
	quizAnswerLimit = 4000
	quizErrorLimit  = 500
	// quizMedianMin 是算推理 Token 中位数至少要的有效回答数（同一次检测、同一道题）。
	quizMedianMin = 3
	// QuizMaxRuns 是每道题最多答几次，QuizMaxTotal 是一次检测最多答多少道题（账号数 × 题数 × 次数）。
	QuizMaxRuns  = 10
	QuizMaxTotal = 1000
)

// 判定方式：exact 是回答和答案一样，contains 是回答里有答案（答案开头或结尾是数字时，回答里挨着它的不能也是数字，
// 21 不算在 121 里）。都先做 NFKC（全角转半角）、去掉首尾空白和包住回答的代码块、不分大小写。
const (
	QuizExact    = "exact"
	QuizContains = "contains"
)

// QuizQuestion 是一道检测题。
type QuizQuestion struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Prompt  string `json:"prompt"`
	Answer  string `json:"answer"`
	Match   string `json:"match"`
	Builtin bool   `json:"builtin,omitempty"`
}

// candyPrompt 是社区常用的糖果题，照原文（结果能和别人测的对照），答案 21。
const candyPrompt = "不使用任何外部工具回答以下问题：\n\n" +
	"在一个黑色的袋子里放有三种口味的糖果，每种糖果有两种不同的形状（圆形和五角星形，不同的形状靠手感可以分辨）。" +
	"现已知不同口味的糖和不同形状的数量统计如下表。参赛者需要在活动前决定摸出的糖果数目，那么，最少取出多少个糖果才能" +
	"保证手中同时拥有不同形状的苹果味和桃子味的糖？（同时手中有圆形苹果味匹配五角星桃子味糖果，或者有圆形桃子味匹配" +
	"五角星苹果味糖果都满足要求）\n\n" +
	"        苹果味  桃子味  西瓜味\n" +
	"圆形       7      9      8\n" +
	"五角星形   7      6      4\n"

// BuiltinQuizQuestions 返回内置的检测题（不能改、不能删）。
func BuiltinQuizQuestions() []QuizQuestion {
	return []QuizQuestion{{ID: "candy", Name: "糖果题", Prompt: candyPrompt, Answer: "21", Match: QuizContains, Builtin: true}}
}

// QuizSpec 是一次检测：哪些账号、答哪些题、每道题答几次、用什么模型和推理强度（为空时不带）。
type QuizSpec struct {
	Accounts  []int64
	Questions []QuizQuestion
	Model     string
	Effort    string
	Runs      int
}

// QuizJob 是检测任务的进度。Total 是要答的题数（跳过的账号不算），答了的按结果计进 Correct、Wrong、Failed，没问的
// （检测被停止，或账号这次被冷却、停用、代理连不上）计进 Skipped；Running、Queued 是正在答题、还在排队的账号。
type QuizJob struct {
	ID              int64      `json:"id"`
	StartedAt       int64      `json:"started_at"`
	FinishedAt      int64      `json:"finished_at,omitempty"`
	Stopping        bool       `json:"stopping,omitempty"`
	Model           string     `json:"model"`
	Effort          string     `json:"effort,omitempty"`
	Total           int        `json:"total"`
	Correct         int        `json:"correct"`
	Wrong           int        `json:"wrong"`
	Failed          int        `json:"failed"`
	Skipped         int        `json:"skipped"`
	Running         []int64    `json:"running"`
	Queued          []int64    `json:"queued"`
	SkippedAccounts []QuizSkip `json:"skipped_accounts,omitempty"`
}

// QuizSkip 是一个没检测的账号和原因。
type QuizSkip struct {
	ID     int64  `json:"id"`
	Reason string `json:"reason"`
}

// ErrQuizRunning 表示已有检测在跑。
var ErrQuizRunning = errors.New("relay: a quiz is already running")

// QuizNoAccountError 表示要检测的账号都跳过了，Skips 是各自的原因。
type QuizNoAccountError struct{ Skips []QuizSkip }

func (e *QuizNoAccountError) Error() string { return "relay: no account to quiz" }

// quizRunner 是当前（或最近一次）检测任务，零值可用。
type quizRunner struct {
	mu  sync.Mutex
	job *QuizJob
	// state 是还没答完的账号：true 正在答，false 在排队。
	state  map[int64]bool
	cancel context.CancelFunc
	done   chan struct{}
}

// StartQuiz 开始一次检测，返回刚开始时的进度；req 带管理端调用方（ClientIP、UserAgent），记进用量。
// 多个账号时跳过停用的、这个模型在冷却的、暂停调度的账号；只有一个账号时只要模型目录里有这个模型就检测（停用的也行）。
// 已有检测在跑时返回 ErrQuizRunning，账号都跳过时返回 *QuizNoAccountError。
func (r *Relay) StartQuiz(ctx context.Context, spec QuizSpec, req Request) (QuizJob, error) {
	q := &r.quiz
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.job != nil && q.job.FinishedAt == 0 {
		return QuizJob{}, ErrQuizRunning
	}
	spec.Runs = min(max(spec.Runs, 1), QuizMaxRuns)
	accounts, skips, err := r.quizAccounts(ctx, spec)
	if err != nil {
		return QuizJob{}, err
	}
	if len(accounts) == 0 {
		return QuizJob{}, &QuizNoAccountError{Skips: skips}
	}
	now := time.Now().UnixMilli()
	job := &QuizJob{ID: now, StartedAt: now, Model: spec.Model, Effort: spec.Effort,
		Total: len(accounts) * len(spec.Questions) * spec.Runs, SkippedAccounts: skips}
	q.job, q.state = job, map[int64]bool{}
	queue := make(chan *pool.Account, len(accounts))
	for _, a := range accounts {
		q.state[a.ID] = false
		queue <- a
	}
	close(queue)
	// 检测不随发起它的管理端请求结束，服务关闭时（Close）取消。
	jobCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	q.cancel, q.done = cancel, done
	medians := &quizMedians{groups: map[string][]quizSample{}}
	var wg sync.WaitGroup
	for range min(quizConcurrency, len(accounts)) {
		wg.Go(func() {
			for a := range queue {
				r.quizAccount(jobCtx, a, spec, req, job.ID, medians)
			}
		})
	}
	go func() {
		wg.Wait()
		r.finishQuiz(jobCtx, medians)
		cancel()
		close(done)
	}()
	slog.InfoContext(ctx, "开始降智检测", "accounts", len(accounts), "skipped", len(skips), "questions", len(spec.Questions),
		"runs", spec.Runs, "model", spec.Model, "effort", spec.Effort)
	return q.snapshotLocked(), nil
}

// QuizStatus 返回当前或最近一次检测的进度，没检测过时为 nil。
func (r *Relay) QuizStatus() *QuizJob {
	q := &r.quiz
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.job == nil {
		return nil
	}
	j := q.snapshotLocked()
	return &j
}

// StopQuiz 停止正在跑的检测：不再出新题，正在答的答完（已经在花额度了）。返回进度，没检测过时为 nil。
func (r *Relay) StopQuiz() *QuizJob {
	q := &r.quiz
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.job == nil {
		return nil
	}
	if q.job.FinishedAt == 0 && !q.job.Stopping {
		q.job.Stopping = true
		slog.Info("停止降智检测", "id", q.job.ID)
	}
	j := q.snapshotLocked()
	return &j
}

// stopQuiz 在服务关闭时取消正在跑的检测（打断正在答的题），等它收尾；ctx 到期则不再等。
func (r *Relay) stopQuiz(ctx context.Context) {
	q := &r.quiz
	q.mu.Lock()
	cancel, done := q.cancel, q.done
	q.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// quizAccounts 读出要检测的账号（见 StartQuiz），返回能检测的和跳过的。
func (r *Relay) quizAccounts(ctx context.Context, spec QuizSpec) ([]*pool.Account, []QuizSkip, error) {
	batch := len(spec.Accounts) > 1
	cooling, paused := r.pool.Cooldowns(), r.pool.Paused()
	var out []*pool.Account
	var skips []QuizSkip
	for _, id := range spec.Accounts {
		a, err := r.store.GetAccount(ctx, r.enc, id)
		if errors.Is(err, store.ErrNotFound) {
			skips = append(skips, QuizSkip{ID: id, Reason: "账号不存在"})
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		account := pool.NewAccount(a)
		_, inCatalog := account.Model(spec.Model)
		_, isPaused := paused[id]
		reason := ""
		switch {
		case !inCatalog:
			reason = "模型目录里没有这个模型"
		case batch && a.Status != store.StatusEnabled:
			reason = "已停用"
		case batch && slices.ContainsFunc(cooling[id], func(c pool.CooldownInfo) bool { return c.Model == spec.Model }):
			reason = "这个模型在冷却"
		case batch && isPaused:
			reason = "暂停调度"
		}
		if reason != "" {
			skips = append(skips, QuizSkip{ID: id, Reason: reason})
			continue
		}
		out = append(out, account)
	}
	return out, skips, nil
}

// quizAccount 让一个账号按顺序答完它的题：每轮把每道题答一次，共 spec.Runs 轮。检测被停止后不再出新题；账号这次被冷却、
// 停用或代理连不上时剩下的题不问了（再问也是失败，还会把冷却拉长）。服务关闭打断的题不记。
func (r *Relay) quizAccount(ctx context.Context, account *pool.Account, spec QuizSpec, req Request, batch int64, m *quizMedians) {
	q := &r.quiz
	q.setState(account.ID, true)
	left := len(spec.Questions) * spec.Runs
	defer func() {
		q.finishAccount(account.ID, left)
	}()
	for range spec.Runs {
		for _, question := range spec.Questions {
			if ctx.Err() != nil || q.stopping() {
				return
			}
			rec, res := r.askQuiz(ctx, account, spec, question, req, batch)
			if ctx.Err() != nil {
				return
			}
			left--
			if err := r.store.AddQuizResult(context.WithoutCancel(ctx), &rec); err != nil {
				slog.ErrorContext(ctx, "记降智检测结果失败", "account_id", account.ID, "err", err)
			} else {
				m.add(rec)
			}
			q.count(rec.Outcome)
			if res.CooldownMs > 0 || res.Disabled != "" || res.Kind == KindProxy {
				return
			}
		}
	}
}

// askQuiz 让账号答一道题，返回要记下的结果和检测请求的结果（看账号有没有被冷却、停用）。
func (r *Relay) askQuiz(ctx context.Context, account *pool.Account, spec QuizSpec, question QuizQuestion, req Request, batch int64) (store.QuizResult, ProbeResult) {
	ctx = logx.WithRequestID(ctx, logx.NewRequestID())
	req.Body, req.Model, req.Reasoning = quizBody(spec.Model, spec.Effort, question.Prompt), spec.Model, spec.Effort
	req.Stream, req.APIKeyID = false, ProbeKeyID
	res := r.probeWith(ctx, account, spec.Model, req, quizTimeout)
	rec := store.QuizResult{AccountID: account.ID, BatchID: batch, CreatedAt: time.Now().UnixMilli(), Question: question.ID,
		QuestionName: question.Name, Expected: question.Answer, Model: spec.Model, Effort: spec.Effort,
		DurationMs: res.LatencyMs, ServedModel: res.served, RequestID: logx.RequestID(ctx), Status: res.Status}
	if u := res.usage; u != nil {
		rec.InputTokens, rec.OutputTokens, rec.ReasoningTokens = u.InputTokens, u.OutputTokens, u.ReasoningTokens
	}
	answer := ""
	if res.OK {
		answer = quizAnswer(res.final)
	}
	switch {
	case !res.OK:
		rec.Outcome, rec.ErrorKind, rec.Error = store.QuizFailed, res.Kind, truncateRunes(res.Message, quizErrorLimit)
		if res.LatencyMs >= quizTimeout.Milliseconds() {
			rec.Error = "超过 5 分钟没答完"
		}
	case answer == "":
		rec.Outcome, rec.Error = store.QuizFailed, "没有回答正文"
	default:
		rec.Answer = truncateRunes(answer, quizAnswerLimit)
		rec.Outcome = store.QuizWrong
		if gradeQuiz(question, answer) {
			rec.Outcome = store.QuizCorrect
		}
	}
	slog.InfoContext(ctx, "降智检测答题", "account_id", account.ID, "question", question.ID, "model", spec.Model,
		"effort", spec.Effort, "outcome", rec.Outcome, "reasoning_tokens", rec.ReasoningTokens, "latency_ms", rec.DurationMs,
		"kind", rec.ErrorKind)
	return rec, res
}

// finishQuiz 在检测的题都答完（或停止）后写推理 Token 中位数，标记检测结束。
func (r *Relay) finishQuiz(ctx context.Context, m *quizMedians) {
	ctx = context.WithoutCancel(ctx)
	for _, samples := range m.groups {
		if len(samples) < quizMedianMin {
			continue
		}
		ids, tokens := make([]int64, len(samples)), make([]int64, len(samples))
		for i, s := range samples {
			ids[i], tokens[i] = s.id, s.reasoning
		}
		if err := r.store.SetQuizMedian(ctx, ids, median(tokens)); err != nil {
			slog.ErrorContext(ctx, "记降智检测的推理 Token 中位数失败", "err", err)
		}
	}
	q := &r.quiz
	q.mu.Lock()
	defer q.mu.Unlock()
	q.job.FinishedAt = time.Now().UnixMilli()
	q.state = nil
	j := q.job
	slog.InfoContext(ctx, "降智检测结束", "id", j.ID, "correct", j.Correct, "wrong", j.Wrong, "failed", j.Failed,
		"skipped", j.Skipped, "stopped", j.Stopping)
}

func (q *quizRunner) snapshotLocked() QuizJob {
	j := *q.job
	j.Running, j.Queued = []int64{}, []int64{}
	for id, running := range q.state {
		if running {
			j.Running = append(j.Running, id)
		} else {
			j.Queued = append(j.Queued, id)
		}
	}
	slices.Sort(j.Running)
	slices.Sort(j.Queued)
	j.SkippedAccounts = slices.Clone(j.SkippedAccounts)
	return j
}

func (q *quizRunner) stopping() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.job.Stopping
}

func (q *quizRunner) setState(id int64, running bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.state[id] = running
}

// finishAccount 记下账号答完了，left 道没问的题计进跳过。
func (q *quizRunner) finishAccount(id int64, left int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.state, id)
	q.job.Skipped += left
}

func (q *quizRunner) count(outcome string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch outcome {
	case store.QuizCorrect:
		q.job.Correct++
	case store.QuizWrong:
		q.job.Wrong++
	default:
		q.job.Failed++
	}
}

// quizMedians 收集一次检测里各道题有效回答（答对或答错）的推理 Token，检测结束时算中位数。一次检测的模型和推理强度
// 都一样，按题分组。
type quizMedians struct {
	mu     sync.Mutex
	groups map[string][]quizSample
}

type quizSample struct{ id, reasoning int64 }

func (m *quizMedians) add(rec store.QuizResult) {
	if rec.Outcome == store.QuizFailed {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.groups[rec.Question] = append(m.groups[rec.Question], quizSample{id: rec.ID, reasoning: rec.ReasoningTokens})
}

// median 返回中位数（偶数个时取中间两个的平均），会给 v 排序。
func median(v []int64) int64 {
	slices.Sort(v)
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return (v[n/2-1] + v[n/2]) / 2
}

// quizBody 是检测用的 Responses 请求体：只有题目这一条用户消息，effort 不为空时带推理强度。
func quizBody(model, effort, prompt string) []byte {
	body := map[string]any{
		"model": model,
		"input": []any{map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": prompt}}}},
	}
	if effort != "" {
		body["reasoning"] = map[string]any{"effort": effort}
	}
	raw, _ := json.Marshal(body)
	return raw
}

// quizAnswer 取 Responses 响应对象里的回答：有 phase 是 final_answer 的消息时只取它们（推理模型中途说明进展的消息
// 不算），否则取全部消息的 output_text。
func quizAnswer(raw []byte) string {
	type item struct {
		Type    string `json:"type"`
		Phase   string `json:"phase"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	var resp struct {
		Output []item `json:"output"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return ""
	}
	final := slices.ContainsFunc(resp.Output, func(o item) bool { return o.Type == "message" && o.Phase == "final_answer" })
	var b strings.Builder
	for _, o := range resp.Output {
		if o.Type != "message" || (final && o.Phase != "final_answer") {
			continue
		}
		for _, c := range o.Content {
			if c.Type == "output_text" {
				b.WriteString(c.Text)
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// gradeQuiz 判回答对不对，见 QuizExact、QuizContains。
func gradeQuiz(q QuizQuestion, answer string) bool {
	got, want := foldAnswer(answer), foldAnswer(q.Answer)
	if want == "" {
		return false
	}
	if q.Match == QuizExact {
		return got == want
	}
	digit := func(s string, i int) bool { return i >= 0 && i < len(s) && s[i] >= '0' && s[i] <= '9' }
	for from := 0; from < len(got); {
		i := strings.Index(got[from:], want)
		if i < 0 {
			return false
		}
		start, end := from+i, from+i+len(want)
		if !(digit(want, 0) && digit(got, start-1)) && !(digit(want, len(want)-1) && digit(got, end)) {
			return true
		}
		from = start + 1
	}
	return false
}

// foldAnswer 把回答或答案规整成比较用的形式：NFKC（全角转半角）、去掉首尾空白和包住整段的代码块（连同语言标记）、转小写。
func foldAnswer(s string) string {
	s = strings.TrimSpace(norm.NFKC.String(s))
	if len(s) >= 6 && strings.HasPrefix(s, "```") && strings.HasSuffix(s, "```") {
		s = s[3 : len(s)-3]
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
		s = strings.TrimSpace(s)
	}
	return strings.ToLower(s)
}

// truncateRunes 把 s 截到最多 n 个字符，截掉时末尾加省略号。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

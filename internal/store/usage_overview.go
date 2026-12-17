package store

import (
	"context"
	"database/sql"
	"math"
	"strconv"
)

// 概览页用的用量统计：一段时间的合计、全部用量的总计、请求健康的分桶、成功请求的耗时、按账号的用量。都只算客户端
// （真实 Key）的请求，管理端发起的账号检测、降智检测不算（见 clientRequests）。

// clientRequests 是客户端请求的条件：真实的 Key 从 1 开始，管理端发起的请求记在不大于 0 的保留 Key ID 下
// （relay.ProbeKeyID、relay.QuizKeyID）。
const clientRequests = `api_key_id > 0`

// 平均速率 =（输出 + 推理）合计 ÷ 生成用时合计，按 Token 加权；生成用时 = 总耗时 − 首字（没有首字或首字不小于总耗时时
// 用总耗时），和管理端用量列表每条的速率同一口径。只算成功、不是生图、（输出 + 推理）不少于 RateMinTokens 的请求：
// 输出太短时速率主要被固定开销拉低（管理端列表对这样的请求也不评价）。按每条速率求平均会被短回复拉低，所以不用。
const RateMinTokens = 20

var (
	rateCounted = `status_code BETWEEN 200 AND 299 AND protocol <> '` + ProtocolOpenAIImages +
		`' AND output_tokens + COALESCE(thoughts_tokens, 0) >= ` + strconv.Itoa(RateMinTokens)
	// rateColumns 是按组算平均速率的两列：计入的 Token 合计、生成用时合计（毫秒），交给 RateOf。
	rateColumns = `SUM(CASE WHEN ` + rateCounted + ` THEN output_tokens + COALESCE(thoughts_tokens, 0) END),
		SUM(CASE WHEN ` + rateCounted + ` THEN CASE WHEN first_token_ms IS NOT NULL AND latency_ms > first_token_ms
			THEN latency_ms - first_token_ms ELSE latency_ms END END)`
)

// RateOf 返回 tokens 个 Token 用 ms 毫秒生成的速率（Token/秒，保留一位小数），没有样本（ms 不大于 0）时为 nil。
func RateOf(tokens, ms int64) *float64 {
	if ms <= 0 || tokens <= 0 {
		return nil
	}
	v := math.Round(float64(tokens)*10000/float64(ms)) / 10
	return &v
}

// UsageSummary 是一段时间内的用量合计。
type UsageSummary struct {
	Requests     int64 `json:"requests"`
	Successes    int64 `json:"successes"` // 2xx 的请求数
	PromptTokens int64 `json:"prompt_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	CachedTokens int64 `json:"cached_tokens"` // 输入里命中缓存的部分（含在 PromptTokens 里）
	TotalTokens  int64 `json:"total_tokens"`
	CostNanos    int64 `json:"cost_nanos"`
	// Unpriced 是有 Token 却没算出费用的请求数（模型没有价格），费用合计因此偏低。
	Unpriced int64 `json:"unpriced"`
}

// summaryColumns 是 UsageSummary 各字段的聚合表达式，按字段顺序；用量清理归档时用同一组表达式（见 PurgeUsageBatch）。
const summaryColumns = `COUNT(*), COALESCE(SUM(status_code BETWEEN 200 AND 299), 0),
	COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(output_tokens), 0), COALESCE(SUM(cached_tokens), 0),
	COALESCE(SUM(total_tokens), 0), COALESCE(SUM(cost_nanos), 0),
	COALESCE(SUM(cost_nanos IS NULL AND total_tokens > 0), 0)`

func (u *UsageSummary) scanArgs() []any {
	return []any{&u.Requests, &u.Successes, &u.PromptTokens, &u.OutputTokens, &u.CachedTokens, &u.TotalTokens,
		&u.CostNanos, &u.Unpriced}
}

func (u *UsageSummary) add(o UsageSummary) {
	u.Requests += o.Requests
	u.Successes += o.Successes
	u.PromptTokens += o.PromptTokens
	u.OutputTokens += o.OutputTokens
	u.CachedTokens += o.CachedTokens
	u.TotalTokens += o.TotalTokens
	u.CostNanos += o.CostNanos
	u.Unpriced += o.Unpriced
}

// UsageSummaryOf 返回符合条件的用量记录的合计（用量页的统计卡片，条件和 UsageLogs 相同）。
func (s *Store) UsageSummaryOf(ctx context.Context, f UsageFilter) (UsageSummary, error) {
	var u UsageSummary
	where, args := f.where()
	err := s.reader.QueryRowContext(ctx, `SELECT `+summaryColumns+` FROM usage_records u`+where, args...).Scan(u.scanArgs()...)
	return u, err
}

// UsageSummaryBetween 返回 [from, to)（Unix 毫秒）内的用量合计；to 为 0 时不设上限。
func (s *Store) UsageSummaryBetween(ctx context.Context, from, to int64) (UsageSummary, error) {
	var u UsageSummary
	q := `SELECT ` + summaryColumns + ` FROM usage_records WHERE ` + clientRequests + ` AND created_at >= ?`
	args := []any{from}
	if to > 0 {
		q += ` AND created_at < ?`
		args = append(args, to)
	}
	err := s.reader.QueryRowContext(ctx, q, args...).Scan(u.scanArgs()...)
	return u, err
}

// UsageTotals 是全部客户端请求的用量总计：清理掉的（usage_archive）加还在的记录，不受保留天数影响。
// Since 是统计起点：最早一条记录的时间（Unix 毫秒），没有任何记录时为 0。
type UsageTotals struct {
	UsageSummary
	Since int64 `json:"since"`
}

// UsageTotals 返回全部用量的总计。
func (s *Store) UsageTotals(ctx context.Context) (UsageTotals, error) {
	var t UsageTotals
	var oldest sql.NullInt64
	args := append(t.scanArgs(), &oldest)
	if err := s.reader.QueryRowContext(ctx, `SELECT `+summaryColumns+`, MIN(created_at) FROM usage_records WHERE `+clientRequests).
		Scan(args...); err != nil {
		return t, err
	}
	t.Since = oldest.Int64
	var archived UsageSummary
	var first int64
	err := s.reader.QueryRowContext(ctx, `
		SELECT requests, successes, prompt_tokens, output_tokens, cached_tokens, total_tokens, cost_nanos, unpriced, first_at
		FROM usage_archive WHERE id = 1`).Scan(append(archived.scanArgs(), &first)...)
	switch {
	case err == sql.ErrNoRows:
		return t, nil
	case err != nil:
		return t, err
	}
	t.add(archived)
	if first > 0 && (t.Since == 0 || first < t.Since) {
		t.Since = first
	}
	return t, nil
}

// HealthCount 是请求健康的一格（从 since 起每 bucketMs 一格）里同一结果的请求数：OK 为 2xx，Kind 是失败分类
// （用量详情的 error.kind，成功或没有分类的老记录为空）。
type HealthCount struct {
	Bucket int64 // 这一格的起点，Unix 毫秒
	OK     bool
	Kind   string
	Count  int64
}

// UsageHealth 返回 since 以来按 bucketMs 分格、按结果和失败分类汇总的请求数，只含有记录的格子。
func (s *Store) UsageHealth(ctx context.Context, since, bucketMs int64) ([]HealthCount, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT ((created_at - ?1) / ?2) * ?2 + ?1 AS bucket, status_code BETWEEN 200 AND 299 AS ok,
		       COALESCE(CASE WHEN json_valid(detail_json) THEN json_extract(detail_json, '$.error.kind') END, '') AS kind,
		       COUNT(*)
		FROM usage_records WHERE created_at >= ?1 AND `+clientRequests+`
		GROUP BY bucket, ok, kind ORDER BY bucket`, since, bucketMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HealthCount
	for rows.Next() {
		var h HealthCount
		if err := rows.Scan(&h.Bucket, &h.OK, &h.Kind, &h.Count); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// UsageLatency 是一条成功请求的耗时：FirstTokenMs 是首字时间（见 UsageRecord.FirstTokenMs），LatencyMs 是总耗时；
// GenTokens 是输出加推理的 Token（生图为 0），算速率用。
type UsageLatency struct {
	CreatedAt    int64
	FirstTokenMs *int64
	LatencyMs    int64
	GenTokens    int64
}

// RateSample 返回这条请求计入平均速率的 Token 和生成用时（毫秒），不计入（Token 太少、生图）时 ok 为 false。口径见
// RateMinTokens。
func (l UsageLatency) RateSample() (tokens, ms int64, ok bool) {
	if l.GenTokens < RateMinTokens {
		return 0, 0, false
	}
	ms = l.LatencyMs
	if l.FirstTokenMs != nil && l.LatencyMs > *l.FirstTokenMs {
		ms -= *l.FirstTokenMs
	}
	return l.GenTokens, ms, ms > 0
}

// UsageLatencies 返回 since 以来成功（2xx）请求的耗时，按时间升序，供算每小时的分位数。
func (s *Store) UsageLatencies(ctx context.Context, since int64) ([]UsageLatency, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT created_at, first_token_ms, latency_ms,
		       CASE WHEN protocol = '`+ProtocolOpenAIImages+`' THEN 0 ELSE output_tokens + COALESCE(thoughts_tokens, 0) END
		FROM usage_records
		WHERE created_at >= ? AND status_code BETWEEN 200 AND 299 AND `+clientRequests+` ORDER BY created_at`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageLatency
	for rows.Next() {
		var l UsageLatency
		var first sql.NullInt64
		if err := rows.Scan(&l.CreatedAt, &first, &l.LatencyMs, &l.GenTokens); err != nil {
			return nil, err
		}
		l.FirstTokenMs = nullInt(first)
		out = append(out, l)
	}
	return out, rows.Err()
}

// AccountUsageStat 是一个账号在一段时间内的用量。
type AccountUsageStat struct {
	AccountID   int64 `json:"account_id"`
	Requests    int64 `json:"requests"`
	Errors      int64 `json:"errors"` // 非 2xx 的请求数
	TotalTokens int64 `json:"total_tokens"`
	LastAt      int64 `json:"last_at"` // 最近一次请求的时间，Unix 毫秒
	// FirstTokenAvg 是成功请求的平均首字（毫秒，见 UsageRecord.FirstTokenMs），RateAvg 是平均速率（Token/秒，口径见
	// RateMinTokens），没有样本时没有。
	FirstTokenAvg *int64   `json:"first_token_avg,omitempty"`
	RateAvg       *float64 `json:"rate_avg,omitempty"`
}

// UsageByAccount 返回 since 以来各账号的用量（没选到账号就失败的请求不算），按请求数降序。
func (s *Store) UsageByAccount(ctx context.Context, since int64) ([]*AccountUsageStat, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT account_id, COUNT(*), COALESCE(SUM(status_code NOT BETWEEN 200 AND 299), 0),
		       COALESCE(SUM(total_tokens), 0), MAX(created_at),
		       CAST(ROUND(AVG(CASE WHEN status_code BETWEEN 200 AND 299 THEN first_token_ms END)) AS INTEGER),
		       `+rateColumns+`
		FROM usage_records WHERE created_at >= ? AND account_id > 0 AND `+clientRequests+`
		GROUP BY account_id ORDER BY COUNT(*) DESC, account_id`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AccountUsageStat
	for rows.Next() {
		var a AccountUsageStat
		var first, rateTokens, rateMs sql.NullInt64
		if err := rows.Scan(&a.AccountID, &a.Requests, &a.Errors, &a.TotalTokens, &a.LastAt, &first, &rateTokens, &rateMs); err != nil {
			return nil, err
		}
		a.FirstTokenAvg = nullInt(first)
		a.RateAvg = RateOf(rateTokens.Int64, rateMs.Int64)
		out = append(out, &a)
	}
	return out, rows.Err()
}

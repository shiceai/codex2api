package store

import (
	"context"
	"time"
)

// QuotaSample 是一次额度读数（见 quota_samples 表）：账号级、窗口至少 7 天的额度窗口在 ObservedAt 时的剩余比例
// 和重置时间，时间都是 Unix 毫秒。PeriodMs 认窗口。
type QuotaSample struct {
	AccountID  int64
	PeriodMs   int64
	ObservedAt int64
	Remaining  float64
	ResetAt    int64
}

// QuotaSampleKeep 是额度读数留多久：最长的窗口（30 天）加余量。
const QuotaSampleKeep = 40 * 24 * time.Hour

// AddQuotaSamples 记下额度读数（同一账号、窗口、时间的已有就跳过），顺带删掉这些账号比最新一条早 40 天以上的读数。
func (s *Store) AddQuotaSamples(ctx context.Context, samples []QuotaSample) error {
	if len(samples) == 0 {
		return nil
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	latest := map[int64]int64{}
	for _, q := range samples {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO quota_samples (account_id,period_ms,observed_at,remaining,reset_at) VALUES (?,?,?,?,?)
			 ON CONFLICT DO NOTHING`,
			q.AccountID, q.PeriodMs, q.ObservedAt, q.Remaining, q.ResetAt); err != nil {
			return err
		}
		latest[q.AccountID] = max(latest[q.AccountID], q.ObservedAt)
	}
	for id, at := range latest {
		if _, err := tx.ExecContext(ctx, `DELETE FROM quota_samples WHERE account_id=? AND observed_at<?`,
			id, at-QuotaSampleKeep.Milliseconds()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// QuotaSamples 返回账号一个窗口观测时间在 [since, until) 的读数，按时间先后。
func (s *Store) QuotaSamples(ctx context.Context, accountID, periodMs, since, until int64) ([]QuotaSample, error) {
	rows, err := s.reader.QueryContext(ctx,
		`SELECT observed_at,remaining,reset_at FROM quota_samples
		 WHERE account_id=? AND period_ms=? AND observed_at>=? AND observed_at<? ORDER BY observed_at`,
		accountID, periodMs, since, until)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []QuotaSample{}
	for rows.Next() {
		q := QuotaSample{AccountID: accountID, PeriodMs: periodMs}
		if err := rows.Scan(&q.ObservedAt, &q.Remaining, &q.ResetAt); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// UsageSum 是一段时间里有 Token 的用量记录的合计（额度预测用）。CostNanos 只合计算出了费用的，Unpriced 是没算出
// 费用的条数。
type UsageSum struct {
	Requests  int64
	Tokens    int64
	CostNanos int64
	Unpriced  int64
}

// Priced 报告有没有算出了费用的记录。
func (u UsageSum) Priced() bool { return u.Requests > u.Unpriced }

// AccountUsageBetween 合计最终由账号完成、完成时间（created_at）在 [from, to) 的有 Token 的用量记录。扣点数放行的
// 不算：没用套餐额度。
func (s *Store) AccountUsageBetween(ctx context.Context, accountID, from, to int64) (UsageSum, error) {
	var u UsageSum
	err := s.reader.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(total_tokens),0), COALESCE(SUM(cost_nanos),0), COALESCE(SUM(cost_nanos IS NULL),0)
		 FROM usage_records WHERE account_id=? AND created_at>=? AND created_at<? AND total_tokens>0 AND credits=0`,
		accountID, from, to).Scan(&u.Requests, &u.Tokens, &u.CostNanos, &u.Unpriced)
	return u, err
}

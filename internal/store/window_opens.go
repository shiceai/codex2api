package store

import (
	"context"
)

// WindowOpen 是一个账号一个额度窗口的重置后开窗进度，时间都是 Unix 毫秒，0 表示没有。
type WindowOpen struct {
	// ResetAt 是登记的本轮重置时间：过了它一段时间还没人用就开窗。
	ResetAt int64
	// CompletedAt 是已处理完（开过窗或有人用过）的那一轮的重置时间，之后查到的重置时间不晚于它的不再登记。
	CompletedAt int64
	// OpenedAt 是上次开窗成功的时间。
	OpenedAt int64
	// RetryAt 是到期但没能开窗时下次再看的时间。
	RetryAt int64
	// ObservedUsed 表示本轮看到过用量，用来认出上游提前重置。
	ObservedUsed bool
}

// WindowOpens 读出所有开窗进度：账号 ID → 窗口名 → 进度。
func (s *Store) WindowOpens(ctx context.Context) (map[int64]map[string]WindowOpen, error) {
	rows, err := s.reader.QueryContext(ctx,
		`SELECT account_id,window_name,reset_at,completed_at,opened_at,retry_at,observed_used FROM window_opens`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]map[string]WindowOpen{}
	for rows.Next() {
		var (
			id   int64
			name string
			w    WindowOpen
			used int64
		)
		if err := rows.Scan(&id, &name, &w.ResetAt, &w.CompletedAt, &w.OpenedAt, &w.RetryAt, &used); err != nil {
			return nil, err
		}
		w.ObservedUsed = used != 0
		if out[id] == nil {
			out[id] = map[string]WindowOpen{}
		}
		out[id][name] = w
	}
	return out, rows.Err()
}

// SaveWindowOpens 把一个账号的开窗进度换成 m（不在 m 里的窗口删掉）。
func (s *Store) SaveWindowOpens(ctx context.Context, accountID int64, m map[string]WindowOpen) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM window_opens WHERE account_id=?`, accountID); err != nil {
		return err
	}
	for name, w := range m {
		used := 0
		if w.ObservedUsed {
			used = 1
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO window_opens (account_id,window_name,reset_at,completed_at,opened_at,retry_at,observed_used) VALUES (?,?,?,?,?,?,?)`,
			accountID, name, w.ResetAt, w.CompletedAt, w.OpenedAt, w.RetryAt, used); err != nil {
			return err
		}
	}
	return tx.Commit()
}

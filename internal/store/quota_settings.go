package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
)

// QuotaSetting 是账号某个额度窗口的设置，按窗口名（upstream.QuotaWindow.Name）存在账号的 quota_settings 里。
type QuotaSetting struct {
	// Limit 是调度上限（已用百分比，1～100）：窗口已用到它时这个窗口管的模型不再派新请求，到重置为止；0 表示不设。
	Limit int `json:"limit,omitempty"`
	// OpenModel 是重置后开窗用的模型：窗口重置后一段时间还没人用时，用它发一条很短的请求让下一轮窗口开始计时；空表示不开窗。
	OpenModel string `json:"open_model,omitempty"`
}

// QuotaSettingPatch 是对一个窗口设置的修改，nil 的字段不改；改完全是零值时删掉这个窗口的设置。
type QuotaSettingPatch struct {
	Limit *int `json:"limit"`
	// OpenModel 是重置后开窗的模型，空串表示不开窗。
	OpenModel *string `json:"open_model"`
}

func unmarshalQuotaSettings(raw string) map[string]QuotaSetting {
	if raw == "" {
		return nil
	}
	var out map[string]QuotaSetting
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		slog.Warn("账号的额度窗口设置不是合法 JSON，按没设处理", "err", err)
		return nil
	}
	return out
}

func marshalQuotaSettings(m map[string]QuotaSetting) (string, error) {
	if len(m) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(m)
	return string(raw), err
}

// PatchAccountsQuotaSettings 按窗口名修改一批账号的额度窗口设置（没列出的窗口不变），返回改到的账号数。
func (s *Store) PatchAccountsQuotaSettings(ctx context.Context, ids []int64, patch map[string]QuotaSettingPatch) (int64, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var n int64
	now := nowMs()
	for _, id := range ids {
		var raw string
		if err := tx.QueryRowContext(ctx, `SELECT quota_settings FROM accounts WHERE id=?`, id).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return 0, err
		}
		cur := unmarshalQuotaSettings(raw)
		if cur == nil {
			cur = map[string]QuotaSetting{}
		}
		for name, p := range patch {
			qs := cur[name]
			if p.Limit != nil {
				qs.Limit = *p.Limit
			}
			if p.OpenModel != nil {
				qs.OpenModel = *p.OpenModel
			}
			if qs == (QuotaSetting{}) {
				delete(cur, name)
			} else {
				cur[name] = qs
			}
			// 不再开窗的窗口删掉开窗进度：以后再设时从头登记。
			if qs.OpenModel == "" {
				if _, err := tx.ExecContext(ctx, `DELETE FROM window_opens WHERE account_id=? AND window_name=?`, id, name); err != nil {
					return 0, err
				}
			}
		}
		out, err := marshalQuotaSettings(cur)
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET quota_settings=?,updated_at=? WHERE id=?`, out, now, id); err != nil {
			return 0, err
		}
		n++
	}
	return n, tx.Commit()
}

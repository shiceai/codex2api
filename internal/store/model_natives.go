package store

import (
	"context"
	"encoding/json"
	"time"
)

// 模型的原样对象（见 upstream.Model.Native）：按内容标识去重存在 model_natives，账号的 models_json 里只记标识。

// nativeKeep 是没有账号引用的原样对象再留多久：保存新目录时先存对象、再写账号，中间被别的保存清掉就丢了。
const nativeKeep = time.Hour

// SaveModelNatives 存模型的原样对象（键是内容标识），已有的只更新写入时间；顺手清掉没有账号引用、超过 nativeKeep
// 没写入的。先于引用它们的账号目录（CreateAccount、UpdateAccountSnapshot）保存。
func (s *Store) SaveModelNatives(ctx context.Context, natives map[string]string) error {
	if len(natives) == 0 {
		return nil
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO model_natives (hash,body,saved_at) VALUES (?,?,?)
		ON CONFLICT(hash) DO UPDATE SET saved_at=excluded.saved_at`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := nowMs()
	for hash, body := range natives {
		if _, err := stmt.ExecContext(ctx, hash, body, now); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM model_natives WHERE saved_at < ? AND hash NOT IN (
		  SELECT json_extract(m.value,'$.native') FROM accounts a, json_each(a.models_json) m
		  WHERE json_extract(m.value,'$.native') IS NOT NULL)`, now-nativeKeep.Milliseconds()); err != nil {
		return err
	}
	return tx.Commit()
}

// ModelNatives 按内容标识取原样对象，没有的不在结果里。
func (s *Store) ModelNatives(ctx context.Context, hashes []string) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(hashes))
	if len(hashes) == 0 {
		return out, nil
	}
	list, _ := json.Marshal(hashes)
	rows, err := s.reader.QueryContext(ctx, `SELECT hash,body FROM model_natives WHERE hash IN (SELECT value FROM json_each(?))`,
		string(list))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var hash, body string
		if err := rows.Scan(&hash, &body); err != nil {
			return nil, err
		}
		out[hash] = json.RawMessage(body)
	}
	return out, rows.Err()
}

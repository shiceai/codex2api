package store

import (
	"context"
	"database/sql"
	"errors"
)

// AccountGroup 是一个账号分组：API Key 可以限定只用某些分组的账号（APIKeySettings.GroupIDs）。
// 一个账号最多属于一个分组（Account.GroupID）。Accounts、Keys 是分到这个组的账号数、限定了这个组的 Key 数。
type AccountGroup struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Accounts  int    `json:"accounts"`
	Keys      int    `json:"keys"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

const accountGroupCols = `id,name,created_at,updated_at,
	(SELECT count(*) FROM accounts a WHERE a.group_id = account_groups.id),
	(SELECT count(*) FROM api_key_groups k WHERE k.group_id = account_groups.id)`

func scanAccountGroup(row interface{ Scan(...any) error }) (*AccountGroup, error) {
	var g AccountGroup
	if err := row.Scan(&g.ID, &g.Name, &g.CreatedAt, &g.UpdatedAt, &g.Accounts, &g.Keys); err != nil {
		return nil, err
	}
	return &g, nil
}

// ListAccountGroups 返回全部分组，按创建先后排。
func (s *Store) ListAccountGroups(ctx context.Context) ([]*AccountGroup, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT `+accountGroupCols+` FROM account_groups ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*AccountGroup{}
	for rows.Next() {
		g, err := scanAccountGroup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GetAccountGroup 按 ID 读取分组。
func (s *Store) GetAccountGroup(ctx context.Context, id int64) (*AccountGroup, error) {
	g, err := scanAccountGroup(s.reader.QueryRowContext(ctx, `SELECT `+accountGroupCols+` FROM account_groups WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return g, err
}

// CreateAccountGroup 新增一个分组；名称（不分大小写）已存在时返回 ErrConflict。
func (s *Store) CreateAccountGroup(ctx context.Context, name string) (*AccountGroup, error) {
	now := nowMs()
	res, err := s.execCtx(ctx, `INSERT INTO account_groups (name,created_at,updated_at) VALUES (?,?,?) ON CONFLICT DO NOTHING`,
		name, now, now)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrConflict
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return &AccountGroup{ID: id, Name: name, CreatedAt: now, UpdatedAt: now}, nil
}

// RenameAccountGroup 给分组改名；名称和别的分组重复时返回 ErrConflict，分组不存在时返回 ErrNotFound。
func (s *Store) RenameAccountGroup(ctx context.Context, id int64, name string) error {
	res, err := s.execCtx(ctx, `UPDATE OR IGNORE account_groups SET name=?, updated_at=? WHERE id=?`, name, nowMs(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	// 没改动：要么分组不存在，要么撞了别的分组的名称（OR IGNORE 跳过了这一行）。
	if _, err := s.GetAccountGroup(ctx, id); err != nil {
		return err
	}
	return ErrConflict
}

// DeleteAccountGroup 删除分组，它的账号变成未分组；还有 Key 限定着它时返回 ErrInUse（只限定了这个分组的 Key
// 会悄悄变成能用全部账号，必须先在 Key 里去掉）。
func (s *Store) DeleteAccountGroup(ctx context.Context, id int64) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM api_key_groups WHERE group_id=?`, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrInUse
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM account_groups WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// SetAccountsGroup 一条语句把若干账号分到 groupID（0 表示移出分组），返回实际改动的条数。
// 分组不存在时外键约束让语句失败，调用方应先确认分组存在。
func (s *Store) SetAccountsGroup(ctx context.Context, ids []int64, groupID int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	in, args := idList(ids)
	res, err := s.execCtx(ctx, `UPDATE accounts SET group_id=?, updated_at=? WHERE id IN (`+in+`)`,
		append([]any{nullID(groupID), nowMs()}, args...)...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

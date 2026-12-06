package store

import "context"

// Ping 在读连接上执行一条最简单的查询，确认库能读（运维页的体检用）。
func (s *Store) Ping(ctx context.Context) error {
	var n int
	return s.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema`).Scan(&n)
}

package store

import (
	"context"
	"time"
)

// ProxyBytes 是一个代理的上行（发出）、下行（收到）字节数。
type ProxyBytes struct {
	ProxyID int64 `json:"proxy_id"`
	Up      int64 `json:"up"`
	Down    int64 `json:"down"`
}

// ProxyTrafficHour 是一个代理一个小时的流量，Hour 是这一小时的起点（Unix 毫秒）。
type ProxyTrafficHour struct {
	ProxyBytes
	Hour int64
}

// HourOf 返回 ms 所在小时的起点（Unix 毫秒，UTC 整点），流量按它分小时。
func HourOf(ms int64) int64 {
	h := time.Hour.Milliseconds()
	return ms - ms%h
}

// AddProxyTraffic 在一个事务里把各代理的流量加到 hour 那一小时上。代理已删除的跳过。
func (s *Store) AddProxyTraffic(ctx context.Context, hour int64, rows []ProxyBytes) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO proxy_traffic (proxy_id, hour, up_bytes, down_bytes)
			SELECT ?1, ?2, ?3, ?4 WHERE EXISTS (SELECT 1 FROM proxies WHERE id = ?1)
			ON CONFLICT (proxy_id, hour) DO UPDATE SET
			  up_bytes = up_bytes + excluded.up_bytes, down_bytes = down_bytes + excluded.down_bytes`,
			r.ProxyID, hour, r.Up, r.Down); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ProxyTrafficSince 返回 since 所在小时起各代理每小时的流量（proxyID 为 0 时是全部代理），按代理、小时升序。
func (s *Store) ProxyTrafficSince(ctx context.Context, since, proxyID int64) ([]ProxyTrafficHour, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT proxy_id, hour, up_bytes, down_bytes FROM proxy_traffic
		WHERE hour >= ? AND (? = 0 OR proxy_id = ?) ORDER BY proxy_id, hour`, HourOf(since), proxyID, proxyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProxyTrafficHour
	for rows.Next() {
		var h ProxyTrafficHour
		if err := rows.Scan(&h.ProxyID, &h.Hour, &h.Up, &h.Down); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ProxyTrafficTotals 返回各代理记下的全部流量（没有流量的代理不列）。
func (s *Store) ProxyTrafficTotals(ctx context.Context) ([]ProxyBytes, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT proxy_id, SUM(up_bytes), SUM(down_bytes) FROM proxy_traffic GROUP BY proxy_id ORDER BY proxy_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProxyBytes
	for rows.Next() {
		var b ProxyBytes
		if err := rows.Scan(&b.ProxyID, &b.Up, &b.Down); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// SetProxyTrafficCycle 设代理的流量每月几号开始新的一期（1～31，由调用方校验）；代理不存在时返回 ErrNotFound。
func (s *Store) SetProxyTrafficCycle(ctx context.Context, id int64, day int) error {
	res, err := s.execCtx(ctx, `UPDATE proxies SET traffic_cycle_day=?, updated_at=? WHERE id=?`, day, nowMs(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ResetProxyTraffic 手动重置代理的流量：at 之后的算新的一期。流量按小时记，所以同时记下 at 那一小时里已记的字节数，
// 算本期时从这一小时里扣掉；调用前应先把内存里还没落库的流量写进来。代理不存在时返回 ErrNotFound。
func (s *Store) ResetProxyTraffic(ctx context.Context, id, at int64) error {
	res, err := s.execCtx(ctx, `
		UPDATE proxies SET traffic_reset_at = ?1,
		  traffic_reset_up   = COALESCE((SELECT up_bytes FROM proxy_traffic WHERE proxy_id = ?2 AND hour = ?3), 0),
		  traffic_reset_down = COALESCE((SELECT down_bytes FROM proxy_traffic WHERE proxy_id = ?2 AND hour = ?3), 0),
		  updated_at = ?1
		WHERE id = ?2`, at, id, HourOf(at))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

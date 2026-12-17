package server

// 代理流量（计数见 outbound.Traffic）：后台每分钟把内存里的计数按代理、小时落库，退出前再写一次；管理端看今日、本期、
// 累计和每天的流量，设每月几号开始新的一期，手动重置。日期按管理端传来的时区（浏览器的）算。

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/store"
)

const (
	trafficFlushInterval = time.Minute
	// trafficDaysMax 是每天流量最多查多少天。
	trafficDaysMax = 90
)

// trafficIDs 是落库时代理地址到 ID 的对照。代理改了地址后，旧地址上还连着的连接继续计到旧地址，列代理时已经没有
// 这个地址，按上次的对照仍记到这个代理上。
type trafficIDs struct {
	mu  sync.Mutex
	ids map[string]int64
}

// flushTraffic 把内存里各代理的流量加到当前这一小时上。代理已删除的丢掉；写库失败时放回去，下次再写。
func (s *Service) flushTraffic(ctx context.Context) error {
	s.trafficIDs.mu.Lock()
	defer s.trafficIDs.mu.Unlock()
	tr := s.relay.Routes().Traffic()
	taken := tr.Take()
	if len(taken) == 0 {
		return nil
	}
	putBack := func() {
		for u, b := range taken {
			tr.Put(u, b)
		}
	}
	proxies, err := s.store.ListProxies(ctx, s.enc)
	if err != nil {
		putBack()
		return err
	}
	ids := make(map[string]int64, len(proxies))
	live := make(map[int64]bool, len(proxies))
	for _, p := range proxies {
		ids[p.URL] = p.ID
		live[p.ID] = true
	}
	for u, id := range s.trafficIDs.ids {
		if _, ok := ids[u]; !ok && live[id] {
			ids[u] = id
		}
	}
	s.trafficIDs.ids = ids
	byID := map[int64]*store.ProxyBytes{}
	var rows []store.ProxyBytes
	for u, b := range taken {
		id, ok := ids[u]
		if !ok {
			continue
		}
		if p := byID[id]; p != nil {
			p.Up += b.Up
			p.Down += b.Down
			continue
		}
		rows = append(rows, store.ProxyBytes{ProxyID: id, Up: b.Up, Down: b.Down})
		byID[id] = &rows[len(rows)-1]
	}
	if err := s.store.AddProxyTraffic(ctx, store.HourOf(time.Now().UnixMilli()), rows); err != nil {
		putBack()
		return err
	}
	return nil
}

// startTrafficFlush 启动后台落库：每分钟一次，服务停止时再写一次。
func (s *Service) startTrafficFlush() {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		t := time.NewTicker(trafficFlushInterval)
		defer t.Stop()
		flush := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := s.flushTraffic(ctx); err != nil {
				slog.ErrorContext(ctx, "记代理流量失败", "err", err)
			}
		}
		for {
			select {
			case <-t.C:
				flush()
			case <-s.bgStop:
				flush()
				return
			}
		}
	}()
}

// trafficBytes 是上行（发出）、下行（收到）的字节数。
type trafficBytes struct {
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

func (b *trafficBytes) add(h store.ProxyTrafficHour) {
	b.Up += h.Up
	b.Down += h.Down
}

// proxyTrafficView 是一个代理的流量：今日、本期（PeriodStart 起）、累计。本期从每月的重置日（CycleDay 号）零点算起，
// 之后手动重置过（ResetAt）就从重置时算起。
type proxyTrafficView struct {
	ProxyID     int64        `json:"proxy_id"`
	Today       trafficBytes `json:"today"`
	Period      trafficBytes `json:"period"`
	PeriodStart int64        `json:"period_start"`
	Total       trafficBytes `json:"total"`
	CycleDay    int          `json:"cycle_day"`
	ResetAt     int64        `json:"reset_at"`
}

// cycleStart 返回 now 所在这一期的起点：最近一个不晚于 now 的 day 号零点（那个月没有这一天时用月底）。
func cycleStart(now time.Time, day int) time.Time {
	y, m, _ := now.Date()
	start := monthDay(y, m, day, now.Location())
	if start.After(now) {
		start = monthDay(y, m-1, day, now.Location())
	}
	return start
}

// monthDay 返回 y 年 m 月 day 号的零点，那个月没有这一天时用月底。m 可以越界（time.Date 会进位）。
func monthDay(y int, m time.Month, day int, loc *time.Location) time.Time {
	first := time.Date(y, m, 1, 0, 0, 0, 0, loc)
	last := first.AddDate(0, 1, -1).Day()
	return time.Date(first.Year(), first.Month(), min(day, last), 0, 0, 0, 0, loc)
}

// trafficPeriodStart 返回代理流量本期的起点（Unix 毫秒）。
func trafficPeriodStart(p *store.Proxy, now time.Time) int64 {
	return max(cycleStart(now, p.TrafficCycleDay).UnixMilli(), p.TrafficResetAt)
}

// proxyTraffic 按 hours（各代理每小时的流量，至少从最早的起点所在小时起）和 totals 算各代理的流量。流量按小时记，
// 起点所在的那一小时整个算进来；手动重置的那一小时扣掉重置前已记的。
func proxyTraffic(proxies []*store.Proxy, hours []store.ProxyTrafficHour, totals []store.ProxyBytes, now time.Time) []proxyTrafficView {
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, now.Location()).UnixMilli()
	byID := make(map[int64]*proxyTrafficView, len(proxies))
	out := make([]proxyTrafficView, len(proxies))
	for i, p := range proxies {
		out[i] = proxyTrafficView{ProxyID: p.ID, PeriodStart: trafficPeriodStart(p, now), CycleDay: p.TrafficCycleDay, ResetAt: p.TrafficResetAt}
		if out[i].PeriodStart == p.TrafficResetAt {
			out[i].Period = trafficBytes{Up: -p.TrafficResetUp, Down: -p.TrafficResetDown}
		}
		byID[p.ID] = &out[i]
	}
	for _, h := range hours {
		v := byID[h.ProxyID]
		if v == nil {
			continue
		}
		if h.Hour >= store.HourOf(today) {
			v.Today.add(h)
		}
		if h.Hour >= store.HourOf(v.PeriodStart) {
			v.Period.add(h)
		}
	}
	for _, t := range totals {
		if v := byID[t.ProxyID]; v != nil {
			v.Total = trafficBytes{Up: t.Up, Down: t.Down}
		}
	}
	return out
}

// trafficLocation 取请求里的时区（tz，IANA 名），没给时用服务器的时区。
func trafficLocation(w http.ResponseWriter, r *http.Request) (*time.Location, bool) {
	loc, err := loadTimezone(r.URL.Query().Get("tz"))
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	if loc == nil {
		loc = time.Local
	}
	return loc, true
}

// flushBeforeRead 在查流量、重置前把内存里的计数写进去，看到的是最新的。写不进去时照常查（最多差一分钟）。
func (s *Service) flushBeforeRead(ctx context.Context) {
	if err := s.flushTraffic(ctx); err != nil {
		slog.ErrorContext(ctx, "记代理流量失败", "err", err)
	}
}

// adminProxiesTraffic 返回各代理的流量（GET /api/admin/proxies/traffic?tz=）。
func (s *Service) adminProxiesTraffic(w http.ResponseWriter, r *http.Request) {
	loc, ok := trafficLocation(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	s.flushBeforeRead(ctx)
	proxies, err := s.store.ListProxies(ctx, s.enc)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now().In(loc)
	y, m, d := now.Date()
	since := time.Date(y, m, d, 0, 0, 0, 0, loc).UnixMilli()
	for _, p := range proxies {
		since = min(since, trafficPeriodStart(p, now))
	}
	hours, err := s.store.ProxyTrafficSince(ctx, since, 0)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	totals, err := s.store.ProxyTrafficTotals(ctx)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"proxies": proxyTraffic(proxies, hours, totals, now)})
}

// trafficDayView 是一天的流量，Start 是这一天的零点（Unix 毫秒）。
type trafficDayView struct {
	Start int64 `json:"start"`
	trafficBytes
}

// trafficDays 把一个代理每小时的流量按天汇总成从 first 起连续的 n 天（first 是零点）。
func trafficDays(first time.Time, n int, hours []store.ProxyTrafficHour) []trafficDayView {
	out := make([]trafficDayView, n)
	for i := range out {
		y, m, d := first.Date()
		out[i].Start = time.Date(y, m, d+i, 0, 0, 0, 0, first.Location()).UnixMilli()
	}
	i := 0
	for _, h := range hours {
		for i+1 < n && h.Hour >= out[i+1].Start {
			i++
		}
		if h.Hour >= store.HourOf(out[i].Start) {
			out[i].add(h)
		}
	}
	return out
}

// adminProxyTraffic 返回一个代理的流量和最近 days 天（默认 30）每天的流量（GET /api/admin/proxies/{id}/traffic?tz=&days=）。
func (s *Service) adminProxyTraffic(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	loc, ok := trafficLocation(w, r)
	if !ok {
		return
	}
	days := 30
	if v := r.URL.Query().Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > trafficDaysMax {
			adminError(w, http.StatusBadRequest, "days 应为 1～"+strconv.Itoa(trafficDaysMax))
			return
		}
		days = n
	}
	ctx := r.Context()
	s.flushBeforeRead(ctx)
	p, err := s.store.GetProxy(ctx, s.enc, id)
	if errors.Is(err, store.ErrNotFound) {
		adminError(w, http.StatusNotFound, "代理不存在")
		return
	}
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now().In(loc)
	y, m, d := now.Date()
	first := time.Date(y, m, d-days+1, 0, 0, 0, 0, loc)
	hours, err := s.store.ProxyTrafficSince(ctx, min(first.UnixMilli(), trafficPeriodStart(p, now)), id)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	totals, err := s.store.ProxyTrafficTotals(ctx)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var inRange []store.ProxyTrafficHour
	for _, h := range hours {
		if h.Hour >= store.HourOf(first.UnixMilli()) {
			inRange = append(inRange, h)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"traffic": proxyTraffic([]*store.Proxy{p}, hours, totals, now)[0],
		"days":    trafficDays(first, days, inRange),
	})
}

// adminSetProxyTrafficCycle 设代理的流量每月几号开始新的一期（PUT /api/admin/proxies/{id}/traffic，{"cycle_day":1～31}）。
func (s *Service) adminSetProxyTrafficCycle(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		CycleDay int `json:"cycle_day"`
	}
	if !decodeAdminJSON(w, r, 1<<10, &req) {
		return
	}
	if req.CycleDay < 1 || req.CycleDay > 31 {
		adminError(w, http.StatusBadRequest, "重置日应为 1～31 号")
		return
	}
	if err := s.store.SetProxyTrafficCycle(r.Context(), id, req.CycleDay); errors.Is(err, store.ErrNotFound) {
		adminError(w, http.StatusNotFound, "代理不存在")
		return
	} else if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "已设置代理流量的重置日", "proxy_id", id, "cycle_day", req.CycleDay)
	w.WriteHeader(http.StatusNoContent)
}

// adminResetProxyTraffic 手动重置代理的流量，从现在起算新的一期（POST /api/admin/proxies/{id}/traffic/reset）。
func (s *Service) adminResetProxyTraffic(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if err := s.flushTraffic(ctx); err != nil { // 重置前的流量要先记进去，才扣得准
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.store.ResetProxyTraffic(ctx, id, time.Now().UnixMilli()); errors.Is(err, store.ErrNotFound) {
		adminError(w, http.StatusNotFound, "代理不存在")
		return
	} else if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(ctx, "已手动重置代理流量", "proxy_id", id)
	w.WriteHeader(http.StatusNoContent)
}

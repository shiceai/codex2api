package server

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/shiceai/codex2api/internal/store"
)

// 额度预测（见 relay.QuotaForecast）：额度弹窗里的容量预测，估账号每周、每月大概能跑多少 Token、值多少费用。

// forecastView 是一个周期的预测；tokens 为 0、reason 不为空时没法预测，cost_nanos 为 null 时没有费用数据。
type forecastView struct {
	Period         string              `json:"period"`
	Days           int                 `json:"days"`
	Extrapolated   bool                `json:"extrapolated"`
	Source         *forecastSourceView `json:"source"`
	Tokens         int64               `json:"tokens"`
	CostNanos      *int64              `json:"cost_nanos"`
	CostIncomplete bool                `json:"cost_incomplete"`
	Preliminary    bool                `json:"preliminary"`
	Reason         string              `json:"reason"`
}

// forecastSourceView 是预测依据的额度窗口：已用比例（0～1）、重置时间、读数时间，和本周期网关记下的用量（账号加入
// 之后的；cost_nanos 为 null 时都没算出费用）。
type forecastSourceView struct {
	Name       string  `json:"name"`
	PeriodMs   int64   `json:"period_ms"`
	Used       float64 `json:"used"`
	ResetAt    int64   `json:"reset_at"`
	ObservedAt int64   `json:"observed_at"`
	Tokens     int64   `json:"tokens"`
	CostNanos  *int64  `json:"cost_nanos"`
}

// adminQuotaForecast 返回账号每周、每月的容量预测。只读，不刷新上游额度。
func (s *Service) adminQuotaForecast(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	a, err := s.store.GetAccount(ctx, s.enc, id)
	if errors.Is(err, store.ErrNotFound) {
		adminError(w, http.StatusNotFound, "account not found")
		return
	}
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	got, err := s.relay.QuotaForecast(ctx, a, time.Now())
	if err != nil {
		slog.ErrorContext(ctx, "额度预测失败", "account_id", id, "err", err)
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	views := make([]forecastView, 0, len(got))
	for _, f := range got {
		v := forecastView{Period: f.Period, Days: f.Days, Extrapolated: f.Extrapolated, Tokens: f.Tokens, CostNanos: f.CostNanos,
			CostIncomplete: f.CostIncomplete, Preliminary: f.Preliminary, Reason: f.Reason}
		if src := f.Source; src != nil {
			v.Source = &forecastSourceView{Name: src.Window.Name, PeriodMs: src.Window.Period.Milliseconds(),
				Used: 1 - src.Window.Remaining, ResetAt: src.Window.Reset.UnixMilli(), ObservedAt: src.ObservedAt.UnixMilli(),
				Tokens: src.Usage.Tokens}
			if src.Usage.Priced() {
				c := src.Usage.CostNanos
				v.Source.CostNanos = &c
			}
		}
		views = append(views, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"forecasts": views})
}

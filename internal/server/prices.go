package server

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/shiceai/codex2api/internal/pricing"
	"github.com/shiceai/codex2api/internal/store"
)

// priceRow 是管理端价格列表的一行：号池里的一个模型，上游能生图时官方价里的图片模型，或号池里已经没有、但还留着
// 手动价的模型。
type priceRow struct {
	// Model 是这一行的名字，手动设价就设在它上面。
	Model string `json:"model"`
	// IDs 是号池里属于它的模型 ID。
	IDs []string `json:"ids"`
	// Manual 是手动价（只含设了的档位），Official 是官方价；每个档位手动价优先，都没有时为空。
	Manual   *pricing.Entry `json:"manual"`
	Official *pricing.Entry `json:"official"`
	// Ref 是手动价按别的模型计价（Manual.Price.Ref）时那个模型现在生效的价格；不是、或那个模型没有价格时为空。
	Ref *priceTarget `json:"ref"`
}

// priceTarget 是一个模型和它现在生效的价格（各档位手动价优先于官方价）。
type priceTarget struct {
	Model string        `json:"model"`
	Price pricing.Price `json:"price"`
}

// pricesView 是价格页的数据。
type pricesView struct {
	Status   pricing.Status `json:"status"`
	AutoSync bool           `json:"auto_sync"`
	Models   []priceRow     `json:"models"`
	// Targets 是可以被参照的模型（有价格、自己不按别的模型计价）：号池里的模型和有官方价、手动价的型号，按名字排序。
	Targets []priceTarget `json:"targets"`
}

func (s *Service) pricesView(ctx context.Context) (*pricesView, error) {
	status, err := s.prices.Status(ctx)
	if err != nil {
		return nil, err
	}
	book := s.prices.Book()
	rows := map[string]*priceRow{}
	for _, m := range s.relay.Models(nil) {
		row := rows[m.ID]
		if row == nil {
			row = &priceRow{Model: m.ID}
			rows[m.ID] = row
		}
		row.IDs = append(row.IDs, m.ID)
	}
	for _, e := range book.Entries() {
		switch {
		case rows[e.Model] != nil:
		case e.Source == pricing.SourceManual:
			rows[e.Model] = &priceRow{Model: e.Model, IDs: []string{}}
		case e.Price.Image != nil && s.relay.CanImage():
			// 图片模型不在模型目录里，上游能生图时按官方价列出（生图请求按模型名直接发给能生图的账号）。
			rows[e.Model] = &priceRow{Model: e.Model, IDs: []string{e.Model}}
		}
	}
	out := make([]priceRow, 0, len(rows))
	names := map[string]bool{}
	for _, row := range rows {
		sort.Strings(row.IDs)
		if e, ok := book.Manual(row.Model); ok {
			row.Manual = &e
			if ref := e.Price.Ref; ref != "" {
				if p, ok := book.Effective(ref); ok {
					row.Ref = &priceTarget{Model: ref, Price: p}
				}
			}
		}
		if e, ok := book.Official(row.Model); ok {
			row.Official = &e
		}
		out = append(out, *row)
		names[row.Model] = true
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	for _, e := range book.Entries() {
		names[e.Model] = true
	}
	targets := []priceTarget{}
	for name := range names {
		if p, ok := book.Effective(name); ok {
			targets = append(targets, priceTarget{Model: name, Price: p})
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Model < targets[j].Model })
	return &pricesView{Status: status, AutoSync: s.cfg.PriceSync, Models: out, Targets: targets}, nil
}

func (s *Service) writePrices(w http.ResponseWriter, r *http.Request) {
	v, err := s.pricesView(r.Context())
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Service) adminGetPrices(w http.ResponseWriter, r *http.Request) {
	s.writePrices(w, r)
}

// adminSyncPrices 立即从官方价格页同步一次（不受 CODEX2API_PRICE_SYNC 影响），各来源的结果在返回的 status 里。
func (s *Service) adminSyncPrices(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	if _, err := s.prices.Sync(ctx); err != nil {
		slog.ErrorContext(ctx, "同步官方价格失败", "err", err)
		adminError(w, http.StatusInternalServerError, "保存价格失败："+err.Error())
		return
	}
	s.writePrices(w, r)
}

// manualRates 是手动设的一组单价，单位美元每百万 token；cache_read、cache_write（30 分钟）、cache_write_long
// （12 小时）为空时按输入价算。
type manualRates struct {
	Input          float64  `json:"input"`
	Output         float64  `json:"output"`
	CacheRead      *float64 `json:"cache_read"`
	CacheWrite     *float64 `json:"cache_write"`
	CacheWriteLong *float64 `json:"cache_write_long"`
}

func (m manualRates) rates() pricing.Rates {
	optional := func(v *float64) *int64 {
		if v == nil {
			return nil
		}
		u := microDollars(*v)
		return &u
	}
	return pricing.Rates{Input: microDollars(m.Input), Output: microDollars(m.Output), CacheRead: optional(m.CacheRead),
		CacheWrite: optional(m.CacheWrite), CacheWriteLong: optional(m.CacheWriteLong)}
}

// manualBand 是手动设的一个档位：短上下文的单价，可选长上下文价（输入超过 threshold 个 token 时）。
type manualBand struct {
	manualRates
	Long *struct {
		Threshold int64 `json:"threshold"`
		manualRates
	} `json:"long"`
}

// manualPriceRequest 是手动设价：各服务档位，没设的档位用官方价；或者只写 ref，按那个模型计价。
type manualPriceRequest struct {
	Standard  *manualBand `json:"standard"`
	Flex      *manualBand `json:"flex"`
	Fast      *manualBand `json:"fast"`
	Ultrafast *manualBand `json:"ultrafast"`
	Ref       string      `json:"ref"`
}

func (req manualPriceRequest) price() pricing.Price {
	band := func(m *manualBand) *pricing.Band {
		if m == nil {
			return nil
		}
		b := &pricing.Band{Rates: m.rates()}
		if m.Long != nil {
			b.Long = &pricing.Long{Threshold: m.Long.Threshold, Rates: m.Long.rates()}
		}
		return b
	}
	return pricing.Price{Standard: band(req.Standard), Flex: band(req.Flex), Fast: band(req.Fast), Ultrafast: band(req.Ultrafast),
		Ref: strings.TrimSpace(req.Ref)}
}

// adminSetPrice 手动设置一个模型（号池里的模型名）的价格，设了的档位优先于官方价，或者按别的模型计价；之后补算
// 还没算费用的用量记录。
func (s *Service) adminSetPrice(w http.ResponseWriter, r *http.Request) {
	model := chi.URLParam(r, "model")
	var req manualPriceRequest
	if !decodeAdminJSON(w, r, 8<<10, &req) {
		return
	}
	err := s.prices.SetManual(r.Context(), model, req.price())
	switch {
	case errors.Is(err, pricing.ErrInvalidModel):
		adminError(w, http.StatusBadRequest, "模型名只能包含字母、数字和 . _ : -")
		return
	case errors.Is(err, pricing.ErrInvalidPrice):
		adminError(w, http.StatusBadRequest, "至少设一个档位（按别的模型计价时不设档位）；单价不能为负，输入和输出不能都为 0，最多 100 万美元；长上下文阈值要大于 0")
		return
	case errors.Is(err, pricing.ErrInvalidRef):
		adminError(w, http.StatusBadRequest, "参照的模型要有价格，不能是它自己，也不能是按别的模型计价的模型")
		return
	case errors.Is(err, pricing.ErrReferenced):
		adminError(w, http.StatusBadRequest, "有模型按 "+model+" 计价，它不能再按别的模型计价")
		return
	case err != nil:
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "已手动设置模型价格", "model", model)
	s.writePrices(w, r)
}

// adminDeletePrice 删除手动价，恢复官方价。
func (s *Service) adminDeletePrice(w http.ResponseWriter, r *http.Request) {
	model := chi.URLParam(r, "model")
	err := s.prices.DeleteManual(r.Context(), model)
	if errors.Is(err, store.ErrNotFound) {
		adminError(w, http.StatusNotFound, "这个模型没有手动设置的价格")
		return
	}
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "已删除手动设置的模型价格", "model", model)
	s.writePrices(w, r)
}

// microDollars 把美元换成百万分之一美元；负数、超过 100 万美元或不是数时返回 -1，由价格校验拒绝。
func microDollars(v float64) int64 {
	if math.IsNaN(v) || v < 0 || v > 1e6 {
		return -1
	}
	return int64(math.Round(v * 1e6))
}

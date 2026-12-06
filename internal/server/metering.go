package server

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"path/filepath"

	"github.com/shiceai/codex2api/internal/relay"
)

// 用量口径（设置 → 价格）：扣除 Kiro 系统提示（默认开，见 relay/overhead.go）、模拟提示缓存（默认开，见
// internal/promptcache；缓存表关停时存进数据目录，启动时读回）、下游计费倍率（默认不设）和 credit 单价（默认 0.02 美元，
// Kiro 付费套餐里 credit 的价格）。下游计费 = 官方价费用 × 倍率，credit 折合美元 = credit × 单价，都只给管理员看成本，
// 按当前设置算（改了以后历史记录也按新值显示）。按 credit 对齐（默认关，见 relay/creditalign.go）用自己的对齐倍率
// （下游实际收费的倍率，和给管理员看的下游倍率分开）：目标是 credit 单价 ÷ 对齐倍率，改的是报给下游、记进用量的
// 缓存读写分配；每条对齐过的记录存下当时的对齐倍率和 credit 单价。

// meteringSettings 是用量口径的设置。
type meteringSettings struct {
	// DeductSystemPrompt 为真时，按上下文占用折算的输入扣掉 Kiro 自带的系统提示。
	DeductSystemPrompt bool `json:"deduct_system_prompt"`
	// SimulateCache 为真时，Claude 模型的请求按官方规则模拟提示缓存，报缓存读写。
	SimulateCache bool `json:"simulate_cache"`
	// DownstreamRate 是下游计费倍率，0 表示不设（管理端不显示下游计费）。
	DownstreamRate float64 `json:"downstream_rate"`
	// CreditPrice 是每个 credit 折合多少美元，0 表示不折合（管理端不显示折合金额）。
	CreditPrice float64 `json:"credit_price"`
	// AlignToCredit 为真时，缓存读写的分配按 credit 调整，让官方价费用 × AlignRate 等于 credit 折算。
	// 对齐倍率或 credit 单价没设时不对齐（不算设置出错：老版本的设置里没有对齐倍率，报错会让整组设置退回默认值）。
	AlignToCredit bool `json:"align_to_credit"`
	// AlignRate 是对齐倍率：下游实际按官方价的多少倍收费，0 表示没设。
	AlignRate float64 `json:"align_rate"`
}

// aligning 报告是否按 credit 对齐（开关开着、对齐倍率和 credit 单价都设了）。
func (v meteringSettings) aligning() bool {
	return v.AlignToCredit && v.AlignRate > 0 && v.CreditPrice > 0
}

// applyAlign 让执行层按设置对齐或不对齐。
func (s *Service) applyAlign(v meteringSettings) {
	if v.aligning() {
		s.relay.SetCreditAlign(v.AlignRate, v.CreditPrice)
	} else {
		s.relay.SetCreditAlign(0, 0)
	}
}

// maxRate 是下游倍率、对齐倍率的上限，maxCreditPrice 是 credit 单价的上限（美元）。
const (
	maxRate        = 100
	maxCreditPrice = 100
)

// meteringSetting 存在 settings 的 metering 键。
var meteringSetting = jsonSetting[meteringSettings]{
	key:   "metering",
	name:  "用量口径设置",
	limit: 1 << 10,
	defaults: func() meteringSettings {
		return meteringSettings{DeductSystemPrompt: true, SimulateCache: true, CreditPrice: 0.02}
	},
	validate: func(v meteringSettings) error {
		if math.IsNaN(v.DownstreamRate) || v.DownstreamRate < 0 || v.DownstreamRate > maxRate {
			return errors.New("下游计费倍率应在 0～100，0 表示不设")
		}
		if math.IsNaN(v.CreditPrice) || v.CreditPrice < 0 || v.CreditPrice > maxCreditPrice {
			return errors.New("credit 单价应在 0～100 美元，0 表示不折合")
		}
		if math.IsNaN(v.AlignRate) || v.AlignRate < 0 || v.AlignRate > maxRate {
			return errors.New("对齐倍率应在 0～100，0 表示没设")
		}
		return nil
	},
}

// meteringView 是设置页的用量口径卡片：设置和各模型测出的 Kiro 系统提示。
type meteringView struct {
	Settings  meteringSettings       `json:"settings"`
	Overheads []relay.SystemOverhead `json:"overheads"`
}

// promptCacheFile 是提示缓存模拟的缓存表在数据目录里的文件名。
const promptCacheFile = "prompt-cache.bin"

// loadMetering 启动时从库加载设置和测量结果并生效，读回上次关停时存下的缓存表（读不了只记警告）。
func (s *Service) loadMetering(ctx context.Context) error {
	v, err := meteringSetting.load(ctx, s.store)
	if err != nil {
		return err
	}
	s.relay.SetDeductSystemPrompt(v.DeductSystemPrompt)
	s.relay.SetSimulateCache(v.SimulateCache)
	s.applyAlign(v)
	if s.cfg.DataDir != "" {
		path := filepath.Join(s.cfg.DataDir, promptCacheFile)
		if n, err := s.relay.PromptCache().Load(path); err != nil {
			slog.WarnContext(ctx, "读回提示缓存的缓存表失败，从空表开始", "err", err)
		} else if n > 0 {
			slog.InfoContext(ctx, "读回提示缓存的缓存表", "entries", n)
		}
	}
	return s.relay.LoadSystemOverheads(ctx)
}

// savePromptCache 关停时把没过期的缓存表存进数据目录，重启、在线升级后接着用。
func (s *Service) savePromptCache(ctx context.Context) {
	if s.cfg.DataDir == "" {
		return
	}
	n, err := s.relay.PromptCache().Save(filepath.Join(s.cfg.DataDir, promptCacheFile))
	if err != nil {
		slog.ErrorContext(ctx, "保存提示缓存的缓存表失败", "err", err)
		return
	}
	slog.InfoContext(ctx, "已保存提示缓存的缓存表", "entries", n)
}

func (s *Service) writeMetering(w http.ResponseWriter, r *http.Request, v meteringSettings) {
	writeJSON(w, http.StatusOK, meteringView{Settings: v, Overheads: s.relay.SystemOverheads()})
}

func (s *Service) adminGetMetering(w http.ResponseWriter, r *http.Request) {
	v, err := meteringSetting.load(r.Context(), s.store)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeMetering(w, r, v)
}

func (s *Service) adminUpdateMetering(w http.ResponseWriter, r *http.Request) {
	base, err := meteringSetting.load(r.Context(), s.store)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	v, ok := meteringSetting.update(w, r, s.store, base)
	if !ok {
		return
	}
	s.relay.SetDeductSystemPrompt(v.DeductSystemPrompt)
	s.relay.SetSimulateCache(v.SimulateCache)
	s.applyAlign(v)
	slog.InfoContext(r.Context(), "已修改用量口径设置", "deduct_system_prompt", v.DeductSystemPrompt,
		"simulate_cache", v.SimulateCache, "downstream_rate", v.DownstreamRate, "credit_price", v.CreditPrice,
		"align_to_credit", v.AlignToCredit, "align_rate", v.AlignRate)
	s.writeMetering(w, r, v)
}

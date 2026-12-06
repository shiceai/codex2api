package server

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
)

// 用量口径（设置 → 价格）：下游计费倍率（默认不设）。下游计费 = 官方价费用 × 倍率，只给管理员看成本，
// 按当前设置算（改了以后历史记录也按新值显示）。

// meteringSettings 是用量口径的设置。
type meteringSettings struct {
	// DownstreamRate 是下游计费倍率，0 表示不设（管理端不显示下游计费）。
	DownstreamRate float64 `json:"downstream_rate"`
}

// maxRate 是下游倍率的上限。
const maxRate = 100

// meteringSetting 存在 settings 的 metering 键。
var meteringSetting = jsonSetting[meteringSettings]{
	key:      "metering",
	name:     "用量口径设置",
	limit:    1 << 10,
	defaults: func() meteringSettings { return meteringSettings{} },
	validate: func(v meteringSettings) error {
		if math.IsNaN(v.DownstreamRate) || v.DownstreamRate < 0 || v.DownstreamRate > maxRate {
			return errors.New("下游计费倍率应在 0～100，0 表示不设")
		}
		return nil
	},
}

// meteringView 是设置页的用量口径卡片。
type meteringView struct {
	Settings meteringSettings `json:"settings"`
}

// loadMetering 启动时从库读一次设置，确认能读出来（下游倍率只在管理端显示时用，执行层不需要）。
func (s *Service) loadMetering(ctx context.Context) error {
	_, err := meteringSetting.load(ctx, s.store)
	return err
}

func (s *Service) adminGetMetering(w http.ResponseWriter, r *http.Request) {
	v, err := meteringSetting.load(r.Context(), s.store)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, meteringView{Settings: v})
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
	slog.InfoContext(r.Context(), "已修改用量口径设置", "downstream_rate", v.DownstreamRate)
	writeJSON(w, http.StatusOK, meteringView{Settings: v})
}

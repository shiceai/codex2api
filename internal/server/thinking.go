package server

import (
	"context"
	"log/slog"
	"net/http"
)

// 思考过程："设置 → 请求处理"里的"始终返回思考摘要"（默认关）。关着时照官方：客户端没写 thinking.display 时，新模型
// （Opus 4.7 及以后、Sonnet 5 及以后等）回给客户端的思考块只带签名、不带思考文字；开着时总带上思考摘要，给不会写
// display、又想看思考过程的客户端用（见 relay/thinking.go）。

// thinkingSettings 是思考过程的设置。
type thinkingSettings struct {
	AlwaysShow bool `json:"always_show"`
}

// thinkingSetting 存在 settings 的 thinking 键，默认关（照官方）。
var thinkingSetting = jsonSetting[thinkingSettings]{
	key:      "thinking",
	name:     "思考过程的设置",
	limit:    1 << 10,
	defaults: func() thinkingSettings { return thinkingSettings{} },
}

// thinkingView 是设置页"请求处理"的思考过程卡片。
type thinkingView struct {
	Settings thinkingSettings `json:"settings"`
}

// loadThinking 启动时从库加载设置并生效。
func (s *Service) loadThinking(ctx context.Context) error {
	v, err := thinkingSetting.load(ctx, s.store)
	if err != nil {
		return err
	}
	s.relay.SetShowThinking(v.AlwaysShow)
	return nil
}

func (s *Service) adminGetThinking(w http.ResponseWriter, r *http.Request) {
	v, err := thinkingSetting.load(r.Context(), s.store)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, thinkingView{Settings: v})
}

func (s *Service) adminUpdateThinking(w http.ResponseWriter, r *http.Request) {
	v, ok := thinkingSetting.update(w, r, s.store, thinkingSetting.defaults())
	if !ok {
		return
	}
	s.relay.SetShowThinking(v.AlwaysShow)
	slog.InfoContext(r.Context(), "已修改思考过程的设置", "always_show", v.AlwaysShow)
	writeJSON(w, http.StatusOK, thinkingView{Settings: v})
}

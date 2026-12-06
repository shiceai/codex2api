package server

import (
	"context"
	"log/slog"
	"net/http"
)

// requestHandlingView 是请求处理设置的读写形态（设置页"请求处理"标签的远程图片卡片；同一标签的思考过程见 thinking.go）。
type requestHandlingView struct {
	// RemoteImagesEnabled 为真时把客户端请求里的图片地址下载后内联（见 kiro.InlineRemoteImages）。默认关闭。
	RemoteImagesEnabled bool `json:"remote_images_enabled"`
}

// requestHandlingSetting 存在 settings 的 request_handling 键，默认远程图片内联关。
var requestHandlingSetting = jsonSetting[requestHandlingView]{
	key:      "request_handling",
	name:     "请求处理设置",
	limit:    1 << 12,
	defaults: func() requestHandlingView { return requestHandlingView{} },
}

func (v requestHandlingView) apply(s *Service) {
	s.relay.SetRemoteImages(v.RemoteImagesEnabled)
}

// loadRequestHandling 启动时从库加载请求处理设置并生效。
func (s *Service) loadRequestHandling(ctx context.Context) error {
	v, err := requestHandlingSetting.load(ctx, s.store)
	if err != nil {
		return err
	}
	v.apply(s)
	return nil
}

func (s *Service) adminGetRequestHandling(w http.ResponseWriter, r *http.Request) {
	v, err := requestHandlingSetting.load(r.Context(), s.store)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": v})
}

func (s *Service) adminUpdateRequestHandling(w http.ResponseWriter, r *http.Request) {
	v, ok := requestHandlingSetting.update(w, r, s.store, requestHandlingSetting.defaults())
	if !ok {
		return
	}
	v.apply(s)
	slog.InfoContext(r.Context(), "已修改请求处理设置", "remote_images", v.RemoteImagesEnabled)
	s.adminGetRequestHandling(w, r)
}

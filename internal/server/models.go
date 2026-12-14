package server

import (
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/shiceai/codex2api/internal/anthropic"
	"github.com/shiceai/codex2api/internal/openai"
	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
)

// 模型列表：GET /v1/models、/v1/models/{id}，Anthropic 和 OpenAI 客户端共用这两个路径，按请求头分辨格式
// （见 inboundProtocol）。

// modelRecord 按入站接口给出一条模型记录。
func modelRecord(protocol, id, displayName string) map[string]any {
	if protocol == store.ProtocolOpenAI {
		return openai.ModelRecord(id)
	}
	return anthropic.ModelRecord(id, displayName)
}

// listModels 返回对外列出的模型（上游目录里的 ID）：Key 限定了分组时只列这些分组的账号支持的，Key 限制了模型时只列
// 允许的；设置里隐藏的模型不列（见 modellist.go，按名字照样能调用）；OpenAI 格式另列图片模型（见 imageModels）；打开
// "列出自定义别名"时，能用的自定义别名排在后面，显示名就是别名（见 aliasModels）。带 client_version 的是官方 Codex CLI
// 取模型目录（见 codexCatalog）。
func (s *Service) listModels(w http.ResponseWriter, r *http.Request) {
	key := apiKeyFromContext(r.Context())
	scope := keyScope(r.Context())
	protocol := inboundProtocol(r)
	if v := r.URL.Query().Get("client_version"); protocol == store.ProtocolOpenAI && strings.TrimSpace(v) != "" {
		s.codexCatalog(w, r, v)
		return
	}
	listed := s.relay.Models(scope)
	models := make([]map[string]any, 0, len(listed))
	for _, m := range listed {
		if s.hidden.hides(m.ID) || !keyAllowsModel(key, m.ID) {
			continue
		}
		models = append(models, modelRecord(protocol, m.ID, displayName(m.Name, m.ID)))
	}
	var images []string
	if protocol == store.ProtocolOpenAI {
		images = s.imageModels(scope)
		for _, id := range images {
			if s.relay.HasModel(scope, id) || s.hidden.hides(id) || !keyAllowsModel(key, id) {
				continue // 目录里有的上面列过了
			}
			models = append(models, openai.ModelRecord(id))
		}
	}
	if s.listAliases.Load() {
		for _, a := range s.aliasModels(scope, func(m string) bool { return keyAllowsModel(key, m) }, images) {
			if !s.hidden.hides(a.ID) {
				models = append(models, modelRecord(protocol, a.ID, a.ID))
			}
		}
	}
	if protocol == store.ProtocolOpenAI {
		writeJSON(w, http.StatusOK, openai.ModelList(models))
		return
	}
	writeJSON(w, http.StatusOK, anthropic.ModelList(models))
}

// getModel 返回单个模型记录：模型名按别名解析，返回的 id 和模型列表里的一致。
func (s *Service) getModel(w http.ResponseWriter, r *http.Request) {
	name := modelPath(r)
	model := s.resolveModel(name)
	if !keyAllowsModel(apiKeyFromContext(r.Context()), model) {
		modelNotAllowed(w, r, name)
		return
	}
	if m, ok := s.relay.LookupModel(r.Context(), keyScope(r.Context()), model); ok {
		writeJSON(w, http.StatusOK, modelRecord(inboundProtocol(r), m.ID, displayName(m.Name, m.ID)))
		return
	}
	if inboundProtocol(r) == store.ProtocolOpenAI && slices.Contains(s.imageModels(keyScope(r.Context())), model) {
		writeJSON(w, http.StatusOK, openai.ModelRecord(model))
		return
	}
	inboundError(w, r, http.StatusNotFound, "model not found: "+name)
}

// imageModels 返回对外列出的图片模型：官方价格表里的图片模型（见 pricing.Book.ImageModels），scope 里有能生图的账号时
// 才列。图片模型不在上游的模型目录里，只能用生图接口（见 openai_images.go），所以只列进 OpenAI 格式的列表，Anthropic
// 格式和官方 Codex CLI 取的模型目录不列。
func (s *Service) imageModels(scope pool.Scope) []string {
	if !s.relay.CanImageIn(scope) {
		return nil
	}
	return s.prices.Book().ImageModels()
}

// imageOnly 返回把图片模型用在对话接口上时的错误信息（只能用生图接口），不是图片模型时为空。图片模型按官方价格表认
// （见 pricing.Book.IsImageModel），上游不能生图时照常按模型不存在处理。
func (s *Service) imageOnly(model string) string {
	if !s.relay.CanImage() || !s.prices.Book().IsImageModel(model) {
		return ""
	}
	return "model " + model + " is only supported on /v1/images/generations and /v1/images/edits"
}

// displayName 返回模型的显示名，上游没给时用 ID。
func displayName(name, id string) string {
	if name == "" {
		return id
	}
	return name
}

// modelPath 返回路径里 /models/ 后面的部分（模型名）。客户端把模型名里的字符编码过时（如 %2F），
// chi 按原始路径匹配，拿到的是编码后的字符串，这里解码回来。
func modelPath(r *http.Request) string {
	p := chi.URLParam(r, "*")
	if strings.Contains(p, "%") {
		if u, err := url.PathUnescape(p); err == nil {
			p = u
		}
	}
	return p
}

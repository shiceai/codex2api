package server

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/shiceai/codex2api/internal/anthropic"
	"github.com/shiceai/codex2api/internal/gemini"
	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/openai"
	"github.com/shiceai/codex2api/internal/store"
)

// 模型列表：GET /v1/models、/v1/models/{id}，Anthropic、OpenAI 和 Gemini 客户端共用这两个路径，按请求头分辨格式
// （见 inboundProtocol）；/v1beta/models、/v1beta/models/{id} 是 Gemini 的。

// modelRecord 按入站接口给出一条模型记录。m 是号池目录里的模型（Gemini 格式带上下文和输出上限），别名为零值。
func modelRecord(protocol, id, displayName string, m kiro.ModelInfo) map[string]any {
	switch protocol {
	case store.ProtocolOpenAI:
		return openai.ModelRecord(id)
	case store.ProtocolGemini:
		return gemini.ModelRecord(id, displayName, m.MaxInputTokens, m.MaxOutputTokens)
	}
	return anthropic.ModelRecord(id, displayName)
}

// listModels 返回对外列出的模型：Claude 模型用官方写法（claude-opus-5-5），其它模型用 Kiro 的 ID；
// Key 限定了分组时只列这些分组的账号支持的，Key 限制了模型时只列允许的；设置里隐藏的模型不列（见 modellist.go，
// 两种写法都能隐藏，按名字照样能调用）；打开"列出自定义别名"时，能用的自定义别名排在后面，显示名就是别名（见 aliasModels）。
func (s *Service) listModels(w http.ResponseWriter, r *http.Request) {
	key := apiKeyFromContext(r.Context())
	scope := keyScope(r.Context())
	protocol := inboundProtocol(r)
	listed := s.relay.Models(scope)
	models := make([]map[string]any, 0, len(listed))
	for _, m := range listed {
		id := kiro.OfficialModelID(m.ID)
		if s.hidden.hides(m.ID) || s.hidden.hides(id) || !keyAllowsModel(key, id) {
			continue
		}
		models = append(models, modelRecord(protocol, id, m.Name, m))
	}
	if s.listAliases.Load() {
		for _, a := range s.aliasModels(scope, func(m string) bool { return keyAllowsModel(key, m) }) {
			if !s.hidden.hides(a.ID) {
				models = append(models, modelRecord(protocol, a.ID, a.ID, kiro.ModelInfo{}))
			}
		}
	}
	switch protocol {
	case store.ProtocolOpenAI:
		writeJSON(w, http.StatusOK, openai.ModelList(models))
	case store.ProtocolGemini:
		writeJSON(w, http.StatusOK, gemini.ModelList(models))
	default:
		writeJSON(w, http.StatusOK, anthropic.ModelList(models))
	}
}

// getModel 返回单个模型记录：模型名按别名和 Kiro 的写法解析，返回的 id 和模型列表里的一致（Claude 用官方写法）。
// Gemini 客户端的模型名可能带 models/ 前缀。
func (s *Service) getModel(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(modelPath(r), "models/")
	model := s.resolveModel(name)
	if !keyAllowsModel(apiKeyFromContext(r.Context()), model) {
		modelNotAllowed(w, r, name)
		return
	}
	if m, ok := s.relay.LookupModel(r.Context(), keyScope(r.Context()), model); ok {
		writeJSON(w, http.StatusOK, modelRecord(inboundProtocol(r), kiro.OfficialModelID(m.ID), m.Name, m))
		return
	}
	inboundError(w, r, http.StatusNotFound, "model not found: "+name)
}

// modelPath 返回路径里 /models/ 后面的部分（模型名，Gemini 的还带 :方法）。客户端把模型名里的字符编码过时（如 %2F），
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

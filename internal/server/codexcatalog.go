package server

import (
	"encoding/json"
	"net/http"

	"github.com/shiceai/codex2api/internal/openai"
)

// 官方 Codex CLI 的模型目录：CLI 的服务商配置写了 model_catalog_url 时，按它取模型目录（GET /v1/models?client_version=
// <CLI 版本>，实抓），要的是 Codex 模型目录格式 {"models":[…]}，写了这一项后只用这里的目录，解析不了或取不到时退回
// 内置的通用元数据。

// clientVersionMaxLen 是 client_version 的最大长度。
const clientVersionMaxLen = 64

// codexCatalog 返回 Codex 模型目录：每项是上游目录里的原样对象（upstream.Model.Native），能力、提示词等原样转给 CLI。
// 列哪些和普通的模型列表一样（见 listModels）：Key 的分组和允许的模型、设置里隐藏的不列；打开"列出自定义别名"时，
// 别名排在后面，对象用目标模型的，只把 slug 换成别名。
//
// client_version 不合法时返回 400；号池里没有原样对象（还没取过目录）时返回 503，CLI 退回内置的元数据。目录经过筛选
// 和别名改写，因人而异，不带 ETag，也不让缓存；客户端接受时压缩（见 writeCompressedJSON）。
func (s *Service) codexCatalog(w http.ResponseWriter, r *http.Request, version string) {
	if !validClientVersion(version) {
		writeJSON(w, http.StatusBadRequest, openai.ErrorBodyCode(http.StatusBadRequest, "Invalid client_version.",
			"invalid_client_version"))
		return
	}
	key := apiKeyFromContext(r.Context())
	scope := keyScope(r.Context())
	native := s.relay.NativeModels(scope)
	if len(native) == 0 {
		writeJSON(w, http.StatusServiceUnavailable, openai.ErrorBodyCode(http.StatusServiceUnavailable,
			"Model catalog is temporarily unavailable.", "model_catalog_unavailable"))
		return
	}
	models := make([]json.RawMessage, 0, len(native))
	byID := make(map[string]json.RawMessage, len(native))
	for _, m := range native {
		byID[m.ID] = m.Native
		if s.hidden.hides(m.ID) || !keyAllowsModel(key, m.ID) {
			continue
		}
		models = append(models, m.Native)
	}
	if s.listAliases.Load() {
		for _, a := range s.aliasModels(scope, func(m string) bool { return keyAllowsModel(key, m) }, nil) {
			if s.hidden.hides(a.ID) {
				continue
			}
			if obj := withSlug(byID[s.resolveModel(a.ID)], a.ID); obj != nil {
				models = append(models, obj)
			}
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeCompressedJSON(w, r, http.StatusOK, map[string]any{"models": models})
}

// validClientVersion 报告 client_version 是否合法：不超过 clientVersionMaxLen，只有字母、数字和 .-+。
func validClientVersion(v string) bool {
	if len(v) > clientVersionMaxLen {
		return false
	}
	for _, c := range []byte(v) {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '.' || c == '-' || c == '+') {
			return false
		}
	}
	return true
}

// withSlug 返回把 slug 换成 id 的对象副本，obj 为空或不是对象时返回 nil。
func withSlug(obj json.RawMessage, id string) json.RawMessage {
	var m map[string]json.RawMessage
	if len(obj) == 0 || json.Unmarshal(obj, &m) != nil || m == nil {
		return nil
	}
	m["slug"], _ = json.Marshal(id)
	out, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return out
}

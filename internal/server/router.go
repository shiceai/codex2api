package server

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// Router 构造完整的 HTTP 路由。
func (s *Service) Router() http.Handler {
	r := chi.NewRouter()
	// 客户端 IP 只认可信反代的转发头，见 clientip.go。
	r.Use(realIP(s.trusted))
	r.Use(requestLog)

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})

	// 入站接口：OpenAI Responses（Codex 等，见 openai_responses.go，WebSocket 见 openai_responses_ws.go）、
	// Chat Completions（见 openai_chat.go）、Anthropic Messages（Claude Code 等，见 anthropic_messages.go），
	// 生图（见 openai_images.go），模型列表（见 models.go）。API Key 鉴权。
	r.Group(func(r chi.Router) {
		r.Use(s.apiKeyAuth)
		r.Get("/v1/models", s.listModels)
		r.Get("/v1/models/*", s.getModel)
		r.Post("/v1/responses", s.handleResponses)
		r.Get("/v1/responses", s.handleResponsesWS)
		r.Post("/v1/chat/completions", s.handleChatCompletions)
		r.Post("/v1/images/generations", s.handleImages(upstream.OpImageGeneration))
		r.Post("/v1/images/edits", s.handleImages(upstream.OpImageEdit))
		r.Post("/v1/messages", s.handleMessages)
		r.Post("/v1/messages/count_tokens", s.handleMessagesCountTokens)
	})

	// 管理端：先按 IP 白名单（CODEX2API_ADMIN_ALLOW），再校验静态口令。
	r.Route("/api/admin", func(r chi.Router) {
		r.Use(s.adminAllowlist, s.adminAuth)

		r.Get("/session", s.adminSession)
		r.Get("/system", s.adminSystem)
		r.Post("/system/check", s.adminCheckUpdate)
		r.Post("/system/upgrade", s.adminUpgrade)
		r.Post("/system/revert", s.adminRevertUpgrade)
		r.Get("/overview", s.adminOverview)
		r.Get("/live", s.adminLive)
		r.Post("/pool-pause/resume", s.adminResumePool)
		r.Get("/ops/status", s.adminOpsStatus)
		r.Get("/ops/checks", s.adminOpsChecks)
		r.Get("/ops/tasks", s.adminOpsTasks)
		r.Post("/ops/tasks/{name}/run", s.adminRunOpsTask)

		r.Get("/accounts", s.adminListAccounts)
		r.Post("/accounts/import", s.adminImportAccount)
		r.Post("/accounts/oauth/start", s.adminOAuthStart)
		r.Post("/accounts/oauth/complete", s.adminOAuthComplete)
		r.Post("/accounts/batch", s.adminBatchAccounts)
		r.Post("/accounts/recheck-banned", s.adminRecheckBanned)
		r.Post("/accounts/{id}/sync", s.adminSyncAccount)
		r.Get("/accounts/{id}/stats", s.adminAccountStats)
		r.Post("/accounts/{id}/test", s.adminTestAccount)
		r.Get("/accounts/{id}/quiz", s.adminAccountQuiz)
		r.Delete("/accounts/{id}/quiz", s.adminClearAccountQuiz)
		r.Get("/quiz", s.adminQuiz)
		r.Post("/quiz", s.adminStartQuiz)
		r.Post("/quiz/stop", s.adminStopQuiz)
		r.Put("/quiz/questions", s.adminUpdateQuizBank)
		r.Get("/accounts/{id}/quota-forecast", s.adminQuotaForecast)
		r.Get("/accounts/{id}/reset-credits", s.adminResetCredits)
		r.Post("/accounts/{id}/reset-credits/use", s.adminUseResetCredit)
		r.Post("/accounts/{id}/enable", s.adminSetAccountStatus(store.StatusEnabled))
		r.Post("/accounts/{id}/disable", s.adminSetAccountStatus(store.StatusDisabled))
		r.Put("/accounts/{id}/settings", s.adminUpdateAccountSettings)
		r.Delete("/accounts/{id}", s.adminDeleteAccount)
		r.Put("/accounts/{id}/proxy", s.adminSetAccountProxy)
		r.Post("/accounts/assign-proxy", s.adminAssignProxies)
		r.Get("/account-groups", s.adminListGroups)
		r.Post("/account-groups", s.adminCreateGroup)
		r.Put("/account-groups/{id}", s.adminRenameGroup)
		r.Delete("/account-groups/{id}", s.adminDeleteGroup)
		// 标签可能含空格、斜杠，放在请求体里，不放路径。
		r.Post("/account-tags/rename", s.adminRenameTag)
		r.Post("/account-tags/delete", s.adminDeleteTag)

		r.Get("/proxies", s.adminListProxies)
		r.Get("/proxies/traffic", s.adminProxiesTraffic)
		r.Get("/proxies/{id}/traffic", s.adminProxyTraffic)
		r.Put("/proxies/{id}/traffic", s.adminSetProxyTrafficCycle)
		r.Post("/proxies/{id}/traffic/reset", s.adminResetProxyTraffic)
		r.Post("/proxies", s.adminAddProxies)
		r.Post("/proxies/check", s.adminCheckProxies)
		r.Post("/proxies/rename", s.adminRenameProxies)
		r.Post("/proxies/enable", s.adminSetProxiesStatus(store.StatusEnabled))
		r.Post("/proxies/disable", s.adminSetProxiesStatus(store.StatusDisabled))
		r.Put("/proxies/{id}", s.adminUpdateProxy)
		r.Delete("/proxies/{id}", s.adminDeleteProxy)

		r.Get("/keys", s.adminListKeys)
		r.Post("/keys", s.adminCreateKey)
		r.Put("/keys/{id}", s.adminUpdateKey)
		r.Get("/keys/{id}/stats", s.adminKeyStats)
		r.Get("/models", s.adminModelNames)
		r.Post("/keys/{id}/enable", s.adminSetKeyStatus(store.StatusEnabled))
		r.Post("/keys/{id}/disable", s.adminSetKeyStatus(store.StatusDisabled))
		r.Delete("/keys/{id}", s.adminDeleteKey)

		r.Get("/settings/scheduling", s.adminGetScheduling)
		r.Put("/settings/scheduling", s.adminUpdateScheduling)
		r.Post("/settings/scheduling/window-open-preview", s.adminPreviewWindowOpen)
		r.Get("/settings/model-aliases", s.adminGetModelAliases)
		r.Put("/settings/model-aliases", s.adminUpdateModelAliases)
		r.Post("/settings/model-aliases/test", s.adminTestModelAlias)
		r.Get("/settings/model-list", s.adminGetModelList)
		r.Put("/settings/model-list", s.adminUpdateModelList)
		r.Get("/settings/client-profiles", s.adminGetClientProfiles)
		r.Put("/settings/client-profiles", s.adminUpdateClientProfiles)
		r.Get("/settings/warmup", s.adminGetWarmup)
		r.Put("/settings/warmup", s.adminUpdateWarmup)
		r.Get("/settings/metering", s.adminGetMetering)
		r.Put("/settings/metering", s.adminUpdateMetering)
		r.Get("/settings/notify", s.adminGetNotify)
		r.Put("/settings/notify", s.adminUpdateNotify)
		r.Get("/notify/channels", s.adminListNotifyChannels)
		r.Post("/notify/channels", s.adminCreateNotifyChannel)
		r.Put("/notify/channels/{id}", s.adminUpdateNotifyChannel)
		r.Delete("/notify/channels/{id}", s.adminDeleteNotifyChannel)
		r.Post("/notify/channels/{id}/test", s.adminTestNotifyChannel)
		r.Get("/prices", s.adminGetPrices)
		r.Post("/prices/sync", s.adminSyncPrices)
		r.Put("/prices/{model}", s.adminSetPrice)
		r.Delete("/prices/{model}", s.adminDeletePrice)

		r.Get("/usage/logs", s.adminUsageLogs)
		r.Get("/usage/summary", s.adminUsageSummary)
		r.Get("/usage/models", s.adminUsageModels)
		r.Get("/usage/logs/{id}", s.adminUsageLog)
		r.Get("/usage/logs/{id}/request-body", s.adminUsageRequestBody)
		r.Get("/usage/request-bodies", s.adminGetRequestCapture)
		r.Put("/usage/request-bodies", s.adminUpdateRequestCapture)
		r.Delete("/usage/request-bodies", s.adminClearRequestBodies)
		r.Get("/usage/retention", s.adminGetRetention)
		r.Put("/usage/retention", s.adminUpdateRetention)
		r.Post("/usage/retention/run", s.adminRunPurge)
	})

	// 前端静态资源（SPA 回退），和管理接口一样受 IP 白名单限制。
	r.With(s.adminAllowlist).Handle("/*", spaHandler())

	return r
}

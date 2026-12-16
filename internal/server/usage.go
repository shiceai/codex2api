package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

// usageRange 解析 since、until（Unix 毫秒）；since 缺省为 24 小时前，until 缺省不设上限。
func usageRange(q url.Values) (since, until int64, err error) {
	since = time.Now().Add(-24 * time.Hour).UnixMilli()
	if raw := q.Get("since"); raw != "" {
		if since, err = strconv.ParseInt(raw, 10, 64); err != nil {
			return 0, 0, fmt.Errorf("invalid since")
		}
	}
	if raw := q.Get("until"); raw != "" {
		if until, err = strconv.ParseInt(raw, 10, 64); err != nil {
			return 0, 0, fmt.Errorf("invalid until")
		}
	}
	return since, until, nil
}

// usageModelView 是用量里出现过的一个请求模型和它的请求数。
type usageModelView struct {
	Model    string `json:"model"`
	Requests int64  `json:"requests"`
}

// adminUsageModels 返回 since 以来用量记录里出现过的请求模型（客户端填的名字，含别名、已下线的），按请求数从多到少，
// 用量页搜索模型时做候选。
func (s *Service) adminUsageModels(w http.ResponseWriter, r *http.Request) {
	since, _, err := usageRange(r.URL.Query())
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	stats, err := s.store.UsageByModel(r.Context(), since, false)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]usageModelView, 0, len(stats))
	for _, m := range stats {
		if m.Model != "" {
			out = append(out, usageModelView{Model: m.Model, Requests: m.Requests})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": out})
}

// usageFilter 解析用量页的筛选条件（记录列表和统计共用）：since、until，status=success|error|upstream|local，
// stream=stream|sync，protocol，model、account_id、api_key_id、request_id 精确匹配。
func (s *Service) usageFilter(q url.Values) (store.UsageFilter, error) {
	since, until, err := usageRange(q)
	if err != nil {
		return store.UsageFilter{}, err
	}
	f := store.UsageFilter{
		Since:     since,
		Until:     until,
		Status:    q.Get("status"),
		Model:     strings.TrimSpace(q.Get("model")),
		Stream:    q.Get("stream"),
		RequestID: strings.TrimSpace(q.Get("request_id")),
		Protocol:  q.Get("protocol"),
	}
	// upstream、local 是按失败来源细分的错误：上游返回的错误，本地（网关拦截、连不上上游、客户端断开）的错误。
	switch f.Status {
	case "", "success", "error":
	case "upstream":
		f.Status, f.ErrorKinds = "error", s.relay.FailureKinds(relay.SourceUpstream)
	case "local":
		f.Status, f.ErrorKinds = "error", s.relay.FailureKinds(relay.SourceGateway, relay.SourceNetwork, relay.SourceClient)
	default:
		return f, errors.New("status must be success, error, upstream or local")
	}
	// 接口筛选：用量页的选项。
	switch f.Protocol {
	case "", store.ProtocolAnthropic, store.ProtocolOpenAI, store.ProtocolOpenAIResponses, store.ProtocolOpenAIImages:
	default:
		return f, errors.New("protocol must be anthropic, openai, openai_responses or openai_images")
	}
	if f.Stream != "" && f.Stream != "stream" && f.Stream != "sync" {
		return f, errors.New("stream must be stream or sync")
	}
	if raw := q.Get("account_id"); raw != "" {
		if f.AccountID, err = strconv.ParseInt(raw, 10, 64); err != nil {
			return f, errors.New("invalid account_id")
		}
	}
	// api_key_id=0、-1 筛选管理端的账号检测、降智检测（relay.ProbeKeyID、QuizKeyID），所以不能用 0 表示不筛选。
	if raw := q.Get("api_key_id"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return f, errors.New("invalid api_key_id")
		}
		f.APIKeyID = &id
	}
	return f, nil
}

// adminUsageLogs 按条件（见 usageFilter）分页返回用量记录，limit 最大 200。
func (s *Service) adminUsageLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f, err := s.usageFilter(q)
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	logs, total, err := s.store.UsageLogs(r.Context(), f, limit, offset)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, l := range logs {
		s.fillFailureSource(l)
	}
	writeJSON(w, http.StatusOK, map[string]any{"records": logs, "total": total})
}

// adminUsageSummary 返回用量页统计卡片的数据：summary 是符合条件（同记录列表，见 usageFilter）的记录的合计，
// totals 是全部用量的累计（含已按保留期清理掉的，不随筛选变化）。
func (s *Service) adminUsageSummary(w http.ResponseWriter, r *http.Request) {
	f, err := s.usageFilter(r.URL.Query())
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	summary, err := s.store.UsageSummaryOf(r.Context(), f)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	totals, err := s.store.UsageTotals(r.Context())
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"summary": summary, "totals": totals})
}

// fillFailureSource 按用量详情里的失败分类填失败来源（成功的、没有分类的老记录不填）。
func (s *Service) fillFailureSource(l *store.UsageLog) {
	if len(l.Detail) == 0 || (l.StatusCode >= 200 && l.StatusCode < 300) {
		return
	}
	var d struct {
		Error *struct {
			Kind string `json:"kind"`
		} `json:"error"`
	}
	if json.Unmarshal(l.Detail, &d) == nil && d.Error != nil {
		l.Source = s.relay.FailureSource(d.Error.Kind)
	}
}

// adminUsageLog 返回一条用量记录的完整信息（详情弹窗用）。
func (s *Service) adminUsageLog(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	l, err := s.store.UsageLogByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		adminError(w, http.StatusNotFound, "usage record not found")
		return
	}
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.fillFailureSource(l)
	out := map[string]any{"record": l}
	// 降智检测的请求带上对应的答题记录（按请求 ID 对上；记录只留每个账号最近的，找不到时不带）。
	if l.APIKeyID == relay.QuizKeyID && l.AccountID > 0 {
		q, err := s.store.QuizResultByRequest(r.Context(), l.AccountID, l.RequestID)
		switch {
		case err == nil:
			out["quiz"] = q
		case !errors.Is(err, store.ErrNotFound):
			adminError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, out)
}

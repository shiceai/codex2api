package codex

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/shiceai/codex2api/internal/upstream"
)

// modelsResponse 是 /codex/models 的响应：{"models":[{slug, display_name, priority, visibility, context_window,
// supported_reasoning_levels, …}]}（实抓）。每个模型的整个对象原样留作 Native（官方 CLI 来网关取模型目录时转给它）。
// 通用的模型信息只用 catalogModel 里的几个字段，目录里的模型都列出：visibility 为 hide 的（官方 CLI 的模型选择里不
// 显示）能调用；available_in_plans 不限制调用（Free 账号能调用列表里没有 free 的 codex-auto-review，2026-12 实测），
// 不按它过滤。
type modelsResponse struct {
	Models []json.RawMessage `json:"models"`
}

// catalogModel 是目录里一个模型用到的字段。
type catalogModel struct {
	Slug          string `json:"slug"`
	DisplayName   string `json:"display_name"`
	Priority      *int   `json:"priority"`
	ContextWindow int    `json:"context_window"`
	// ReasoningLevels 是支持的推理强度，从低到高：[{"effort":"low","description":"…"}, …]。
	ReasoningLevels []struct {
		Effort string `json:"effort"`
	} `json:"supported_reasoning_levels"`
}

// catalog 把目录换成通用的模型列表：按 priority 排（没有的排后面），名字里带 mini 的最便宜，挪到最前面（账号检测
// 默认用第一个）。
func (r modelsResponse) catalog() []upstream.Model {
	type item struct {
		m        upstream.Model
		priority int
	}
	items := make([]item, 0, len(r.Models))
	seen := map[string]bool{}
	for _, raw := range r.Models {
		var m catalogModel
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		slug := strings.TrimSpace(m.Slug)
		if slug == "" || seen[slug] {
			continue
		}
		seen[slug] = true
		p := math.MaxInt
		if m.Priority != nil {
			p = *m.Priority
		}
		var efforts []string
		for _, l := range m.ReasoningLevels {
			if e := strings.TrimSpace(l.Effort); e != "" && !slices.Contains(efforts, e) {
				efforts = append(efforts, e)
			}
		}
		items = append(items, item{upstream.Model{ID: slug, Name: m.DisplayName, MaxInputTokens: m.ContextWindow, Efforts: efforts,
			Native: raw}, p})
	}
	slices.SortStableFunc(items, func(a, b item) int { return cmp.Compare(a.priority, b.priority) })
	out := make([]upstream.Model, 0, len(items))
	for _, it := range items {
		out = append(out, it.m)
	}
	if i := slices.IndexFunc(out, func(m upstream.Model) bool { return strings.Contains(m.ID, "mini") }); i > 0 {
		m := out[i]
		out = slices.Insert(slices.Delete(out, i, i+1), 0, m)
	}
	return out
}

// headerModelsTag 是生成响应里的模型目录版本标记（HTTP 响应头、WebSocket 握手响应头，WebSocket 上每轮的
// codex.response.metadata 里也有，实抓）：和取目录时响应的 ETag 是同一个值，变了说明账号的目录有了新版本。
const headerModelsTag = "X-Models-Etag"

// modelsTagLimit 是版本标记的最大长度，超过的不认。
const modelsTagLimit = 256

// modelsTag 整理上游给的版本标记：去掉首尾空白，太长或带控制字符的不认（返回空）。
func modelsTag(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > modelsTagLimit || strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return ""
	}
	return v
}

// usageResponse 是 /wham/usage 的响应（未实抓核对）：
//
//	{"plan_type":"pro",
//	 "rate_limit":{"allowed":true,"limit_reached":false,
//	   "primary_window":{"used_percent":25,"limit_window_seconds":18000,"reset_after_seconds":3600,"reset_at":1800000000},
//	   "secondary_window":{…}},
//	 "additional_rate_limits":[{"limit_name":"GPT-5.3-Codex-Spark","rate_limit":{…}}],
//	 "rate_limit_reset_credits":{"available_count":2}}
//
// rate_limit_reset_credits 是可用的额度重置卡张数（见 resetcredit.go，照 CLI 0.177.1 源码），没有时当 0 张。
type usageResponse struct {
	PlanType             string     `json:"plan_type"`
	RateLimit            *rateLimit `json:"rate_limit"`
	AdditionalRateLimits []struct {
		LimitName string     `json:"limit_name"`
		RateLimit *rateLimit `json:"rate_limit"`
	} `json:"additional_rate_limits"`
	ResetCredits *struct {
		AvailableCount int `json:"available_count"`
	} `json:"rate_limit_reset_credits"`
	now time.Time
}

// resetCredits 是可用的额度重置卡张数，额度接口没给时为 0。
func (u *usageResponse) resetCredits() *int {
	n := 0
	if u.ResetCredits != nil {
		n = max(u.ResetCredits.AvailableCount, 0)
	}
	return &n
}

type rateLimit struct {
	PrimaryWindow   *usageWindow `json:"primary_window"`
	SecondaryWindow *usageWindow `json:"secondary_window"`
}

type usageWindow struct {
	UsedPercent       float64 `json:"used_percent"`
	LimitWindowSecs   int64   `json:"limit_window_seconds"`
	ResetAfterSeconds int64   `json:"reset_after_seconds"`
	ResetAt           int64   `json:"reset_at"`
}

// windows 把额度换成通用的额度窗口：主额度（5 小时、每周）适用于全部模型；单独计额度的模型（additional_rate_limits，
// 名字就是模型的显示名或 slug）只适用于目录里对得上的那个模型。
func (u *usageResponse) windows(catalog []upstream.Model) []upstream.QuotaWindow {
	out := []upstream.QuotaWindow{}
	add := func(rl *rateLimit, models []string, prefix string) {
		if rl == nil {
			return
		}
		for _, w := range []*usageWindow{rl.PrimaryWindow, rl.SecondaryWindow} {
			if w == nil || (w.UsedPercent == 0 && w.LimitWindowSecs == 0 && w.ResetAt == 0 && w.ResetAfterSeconds == 0) {
				continue // 没有数据的占位窗口
			}
			out = append(out, w.quotaWindow(models, prefix, u.now))
		}
	}
	add(u.RateLimit, nil, "")
	for _, extra := range u.AdditionalRateLimits {
		model := matchModel(catalog, extra.LimitName)
		if model == "" {
			continue
		}
		add(extra.RateLimit, []string{model}, model+" ")
	}
	return out
}

// quotaWindow 把一个窗口换成通用的额度窗口，名字是 prefix 加窗口长度的叫法。
func (w *usageWindow) quotaWindow(models []string, prefix string, now time.Time) upstream.QuotaWindow {
	qw := upstream.QuotaWindow{Name: prefix + windowName(w.LimitWindowSecs), Models: models,
		Remaining: min(max(1-w.UsedPercent/100, 0), 1), Period: time.Duration(w.LimitWindowSecs) * time.Second}
	switch {
	case w.ResetAt > 0:
		qw.Reset = time.Unix(w.ResetAt, 0)
	case w.ResetAfterSeconds > 0:
		qw.Reset = now.Add(time.Duration(w.ResetAfterSeconds) * time.Second)
	}
	return qw
}

// matchModel 按名字在目录里找单独计额度的模型：slug 或显示名相同（不区分大小写）。目录没取时按名字的小写当 slug。
func matchModel(catalog []upstream.Model, name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if len(catalog) == 0 {
		return strings.ToLower(name)
	}
	for _, m := range catalog {
		if strings.EqualFold(m.ID, name) || strings.EqualFold(m.Name, name) {
			return m.ID
		}
	}
	return ""
}

// windowName 是额度窗口的显示名：5 小时、每周，其它按小时或天写。
func windowName(secs int64) string {
	switch {
	case secs == 5*3600:
		return "5 小时"
	case secs == 7*24*3600:
		return "每周"
	case secs <= 0:
		return "额度"
	case secs%(24*3600) == 0:
		return fmt.Sprintf("%d 天", secs/(24*3600))
	case secs%3600 == 0:
		return fmt.Sprintf("%d 小时", secs/3600)
	}
	return fmt.Sprintf("%d 分钟", max(secs/60, 1))
}

// planNames 是套餐的显示名（同官方 /status 的叫法）。
var planNames = map[string]string{
	"free": "Free", "go": "Go", "plus": "Plus", "pro": "Pro", "prolite": "ProLite", "promax": "ProMax",
	"team": "Business", "self_serve_business_usage_based": "Business", "self_serve_business_prolite": "Business Premium",
	"business": "Enterprise", "ent26": "Enterprise", "enterprise": "Enterprise", "hc": "Enterprise",
	"enterprise_cbp_usage_based": "Enterprise", "enterprise_cbp_automation": "Enterprise (Automation)",
	"edu": "Edu", "education": "Edu", "edu_plus": "Edu Plus", "edu_pro": "Edu Pro",
	"sci": "Academic Researchers", "sci_plus": "Academic Researchers Plus",
}

func planName(plan string) string {
	plan = strings.ToLower(strings.TrimSpace(plan))
	if n, ok := planNames[plan]; ok {
		return n
	}
	return plan
}

// planTier 把套餐归到通用的档次（决定默认并发上限）：Free、Go 是 free；Pro 系列和企业版是 ultra；其余付费是 pro。
// 不知道的套餐为空。
func planTier(plan string) string {
	switch plan = strings.ToLower(strings.TrimSpace(plan)); {
	case plan == "":
		return ""
	case plan == "free" || plan == "go":
		return upstream.TierFree
	case plan == "pro" || plan == "prolite" || plan == "promax" || strings.HasPrefix(plan, "enterprise") ||
		plan == "business" || plan == "ent26" || plan == "hc":
		return upstream.TierUltra
	}
	return upstream.TierPro
}

package kiro

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

// 控制面：额度（getUsageLimits）和模型目录（ListAvailableModels）。只在 us-east-1、eu-central-1 提供，
// 按账号区域选主端点，403 时换另一个（未实抓核对）。请求头见 setManagementHeaders。

// UsageLimits 是 getUsageLimits 的返回（只取用得到的字段）。时间戳是 Unix 秒（浮点）。
type UsageLimits struct {
	NextDateReset    *float64 `json:"nextDateReset"`
	SubscriptionInfo *struct {
		SubscriptionTitle string `json:"subscriptionTitle"`
		OverageCapability string `json:"overageCapability"`
	} `json:"subscriptionInfo"`
	UsageBreakdownList   []UsageBreakdown `json:"usageBreakdownList"`
	OverageConfiguration *struct {
		OverageEnabled *bool  `json:"overageEnabled"`
		OverageStatus  string `json:"overageStatus"`
	} `json:"overageConfiguration"`
	UserInfo *struct {
		Email string `json:"email"`
	} `json:"userInfo"`
	// Region 是查到额度的控制面区域（us-east-1 或 eu-central-1），不来自上游正文，不序列化。
	Region string `json:"-"`
}

// ParseUsageLimits 解析存下来的额度快照（MarshalUsageLimits 的结果），空或解析失败时返回 nil。
func ParseUsageLimits(raw string) *UsageLimits {
	if raw == "" {
		return nil
	}
	var u UsageLimits
	if json.Unmarshal([]byte(raw), &u) != nil {
		return nil
	}
	return &u
}

// MarshalUsageLimits 把额度快照序列化成存库的 JSON（只含用得到的字段）。
func MarshalUsageLimits(u *UsageLimits) string {
	if u == nil {
		return ""
	}
	raw, _ := json.Marshal(u)
	return string(raw)
}

// UsageBreakdown 是一类资源的用量；ResourceType 为 CREDIT 的是 credit 额度。
type UsageBreakdown struct {
	ResourceType              string   `json:"resourceType"`
	CurrentUsage              *float64 `json:"currentUsage"`
	CurrentUsageWithPrecision *float64 `json:"currentUsageWithPrecision"`
	UsageLimit                *float64 `json:"usageLimit"`
	UsageLimitWithPrecision   *float64 `json:"usageLimitWithPrecision"`
	NextDateReset             *float64 `json:"nextDateReset"`
	FreeTrialInfo             *struct {
		CurrentUsage              *float64 `json:"currentUsage"`
		CurrentUsageWithPrecision *float64 `json:"currentUsageWithPrecision"`
		UsageLimit                *float64 `json:"usageLimit"`
		UsageLimitWithPrecision   *float64 `json:"usageLimitWithPrecision"`
		FreeTrialExpiry           *float64 `json:"freeTrialExpiry"`
		FreeTrialStatus           string   `json:"freeTrialStatus"`
	} `json:"freeTrialInfo"`
	Bonuses []struct {
		CurrentUsage *float64 `json:"currentUsage"`
		UsageLimit   *float64 `json:"usageLimit"`
		Status       string   `json:"status"`
		ExpiresOn    *float64 `json:"expiresOn"`
	} `json:"bonuses"`
}

// Credits 是账号当前可用的 credit 额度：订阅本身加上有效的试用和奖励额度（未实抓核对）。
// Used、Limit 是合计，Plan、Trial、Bonus 是各部分（没有试用、奖励时为零值）。
type Credits struct {
	Used, Limit        float64
	Plan, Trial, Bonus CreditPart
	ResetAt            time.Time // 下次重置，不知道时为零值
}

// CreditPart 是额度的一部分：已用和总量。
type CreditPart struct {
	Used, Limit float64
}

// Subscription 返回订阅名（如 KIRO FREE），没有时为空。
func (u *UsageLimits) Subscription() string {
	if u.SubscriptionInfo == nil {
		return ""
	}
	return strings.TrimSpace(u.SubscriptionInfo.SubscriptionTitle)
}

// Email 返回账号邮箱，上游没给时为空。
func (u *UsageLimits) Email() string {
	if u.UserInfo == nil {
		return ""
	}
	return strings.TrimSpace(u.UserInfo.Email)
}

// primary 选 CREDIT 那一项；旧响应只有一项且没写类型时用它。
func (u *UsageLimits) primary() *UsageBreakdown {
	for i := range u.UsageBreakdownList {
		if strings.EqualFold(u.UsageBreakdownList[i].ResourceType, "CREDIT") {
			return &u.UsageBreakdownList[i]
		}
	}
	if len(u.UsageBreakdownList) == 1 && u.UsageBreakdownList[0].ResourceType == "" {
		return &u.UsageBreakdownList[0]
	}
	return nil
}

// Credits 汇总 now 时刻的 credit 额度。缺字段或数值无效时 ok 为 false（不能把缺失当成用了 0）。
func (u *UsageLimits) Credits(now time.Time) (c Credits, ok bool) {
	b := u.primary()
	if b == nil {
		return Credits{}, false
	}
	nowSec := float64(now.UnixMilli()) / 1000
	used, ok1 := pick(b.CurrentUsageWithPrecision, b.CurrentUsage)
	limit, ok2 := pick(b.UsageLimitWithPrecision, b.UsageLimit)
	if !ok1 || !ok2 {
		return Credits{}, false
	}
	c.Plan = CreditPart{Used: used, Limit: limit}
	if t := b.FreeTrialInfo; t != nil && t.FreeTrialStatus == "ACTIVE" && (t.FreeTrialExpiry == nil || *t.FreeTrialExpiry > nowSec) {
		tu, ok1 := pick(t.CurrentUsageWithPrecision, t.CurrentUsage)
		tl, ok2 := pick(t.UsageLimitWithPrecision, t.UsageLimit)
		if !ok1 || !ok2 {
			return Credits{}, false
		}
		c.Trial = CreditPart{Used: tu, Limit: tl}
	}
	for _, bonus := range b.Bonuses {
		if bonus.Status != "ACTIVE" || (bonus.ExpiresOn != nil && *bonus.ExpiresOn <= nowSec) {
			continue
		}
		bu, ok1 := pick(bonus.CurrentUsage)
		bl, ok2 := pick(bonus.UsageLimit)
		if !ok1 || !ok2 {
			return Credits{}, false
		}
		c.Bonus.Used += bu
		c.Bonus.Limit += bl
	}
	c.Used = c.Plan.Used + c.Trial.Used + c.Bonus.Used
	c.Limit = c.Plan.Limit + c.Trial.Limit + c.Bonus.Limit
	reset := u.NextDateReset
	if reset == nil {
		reset = b.NextDateReset
	}
	if reset != nil && *reset > 0 {
		c.ResetAt = time.UnixMilli(int64(*reset * 1000))
	}
	return c, true
}

// pick 取第一个非空且有效（有限、非负）的值。
func pick(vs ...*float64) (float64, bool) {
	for _, v := range vs {
		if v != nil {
			if math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
				return 0, false
			}
			return *v, true
		}
	}
	return 0, false
}

// ModelInfo 是 ListAvailableModels 返回的一个模型。
type ModelInfo struct {
	ID              string `json:"modelId"`
	Name            string `json:"modelName,omitempty"`
	Description     string `json:"description,omitempty"`
	MaxInputTokens  int    `json:"maxInputTokens,omitempty"`
	MaxOutputTokens int    `json:"maxOutputTokens,omitempty"`
}

// UsageLimits 查账号的订阅和额度。先用旧版本号（兼容老账号，未实抓核对），上游说版本太旧时换当前版本号再查。
func (c *Client) UsageLimits(ctx context.Context, proxy string, cred Credential) (*UsageLimits, error) {
	const path = "/getUsageLimits?origin=AI_EDITOR&resourceType=AGENTIC_REQUEST&isEmailRequired=true"
	var out UsageLimits
	region, err := c.management(ctx, proxy, cred, path, usageAPIVersion, &out)
	var ue *UpstreamError
	if asUpstream(err, &ue) && ue.Kind == KindVersionUnsupported {
		region, err = c.management(ctx, proxy, cred, path, c.Version(), &out)
	}
	if err != nil {
		return nil, err
	}
	out.Region = region
	return &out, nil
}

// ListModels 列出账号能用的模型（上游要求当前版本号的 UA）。
func (c *Client) ListModels(ctx context.Context, proxy string, cred Credential) ([]ModelInfo, error) {
	var out struct {
		Models []struct {
			ModelID     string `json:"modelId"`
			ModelName   string `json:"modelName"`
			Description string `json:"description"`
			TokenLimits *struct {
				MaxInputTokens  int `json:"maxInputTokens"`
				MaxOutputTokens int `json:"maxOutputTokens"`
			} `json:"tokenLimits"`
		} `json:"models"`
	}
	if _, err := c.management(ctx, proxy, cred, "/ListAvailableModels?origin=AI_EDITOR", c.Version(), &out); err != nil {
		return nil, err
	}
	models := make([]ModelInfo, 0, len(out.Models))
	for _, m := range out.Models {
		if strings.TrimSpace(m.ModelID) == "" {
			continue
		}
		info := ModelInfo{ID: m.ModelID, Name: m.ModelName, Description: m.Description}
		if m.TokenLimits != nil {
			info.MaxInputTokens, info.MaxOutputTokens = m.TokenLimits.MaxInputTokens, m.TokenLimits.MaxOutputTokens
		}
		models = append(models, info)
	}
	return models, nil
}

// managementRegions 是控制面的端点顺序：账号在欧洲区时先 eu-central-1，否则先 us-east-1。
func managementRegions(region string) []string {
	if strings.HasPrefix(region, "eu-") {
		return []string{"eu-central-1", "us-east-1"}
	}
	return []string{"us-east-1", "eu-central-1"}
}

// management 发一个控制面 GET，2xx 时把正文解到 out 并返回成功的区域；403 换下一个区域（版本太旧除外），
// 都不行时返回最后一个错误（*UpstreamError 或网络错误）。
func (c *Client) management(ctx context.Context, proxy string, cred Credential, path, version string, out any) (string, error) {
	rt, err := c.routes.Get(proxy)
	if err != nil {
		return "", err
	}
	var last error
	for _, region := range managementRegions(cred.region()) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.managementURL(region)+path, nil)
		if err != nil {
			return "", err
		}
		setManagementHeaders(req.Header, cred, version)
		req.Close = true // Connection: close（未实抓核对）
		resp, err := rt.Control.Do(req)
		if err != nil {
			return "", err
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if err != nil {
			return "", err
		}
		if resp.StatusCode/100 == 2 {
			if err := json.Unmarshal(raw, out); err != nil {
				return "", fmt.Errorf("kiro: decode %s: %w", strings.SplitN(path, "?", 2)[0], err)
			}
			return region, nil
		}
		ue := ClassifyError(resp.StatusCode, resp.Header, raw, time.Now())
		last = &ue
		if resp.StatusCode != http.StatusForbidden || ue.Kind == KindVersionUnsupported || c.managementBase != "" {
			break
		}
	}
	return "", last
}

// MarshalModels 把模型目录序列化成存库的 JSON。
func MarshalModels(models []ModelInfo) string {
	if models == nil {
		models = []ModelInfo{}
	}
	raw, _ := json.Marshal(models)
	return string(raw)
}

// UnmarshalModels 解析存下来的模型目录，空或解析失败时返回 nil。
func UnmarshalModels(raw string) []ModelInfo {
	var out []ModelInfo
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

func asUpstream(err error, target **UpstreamError) bool {
	ue, ok := err.(*UpstreamError)
	if ok {
		*target = ue
	}
	return ok
}

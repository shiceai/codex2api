package upstream

import (
	"encoding/json"
	"net/http"
	"time"
)

// Credits 是账号的付费点数：套餐额度用完后，上游可以改扣点数接着服务（官方客户端也这样用）。账号开了点数续用时，
// 通用层在套餐额度用完、点数能用时照常派请求（排在别的账号后面），没开时到重置为止不派，免得扣点数。
type Credits struct {
	// Usable 报告点数现在能接着用：有点数或不限量，并且没到消费上限、没有别的限制（由适配判断；余额不为 0 不等于能用）。
	Usable bool `json:"usable"`
	// Unlimited 是不限量。
	Unlimited bool `json:"unlimited,omitempty"`
	// Balance 是余额，上游给的十进制文本（不换成浮点数，保留精度），不知道时为空。
	Balance string `json:"balance,omitempty"`
}

// CreditReporter 是适配可以另外实现的接口：上游在生成请求的响应头里报点数时取出来，执行层顺带更新账号的点数（同
// QuotaReporter）。实现了它的适配，账号才有点数续用的开关；点数也随 Refresh 的额度一起给（Snapshot.Credits）。
type CreditReporter interface {
	// CreditsFromHeader 从生成请求的响应头（任何状态码）取点数，没报时 credits 为 nil；paid 报告这次是套餐额度用完、
	// 靠点数放行的（记进用量，额度预测不算它）。
	CreditsFromHeader(h http.Header) (credits *Credits, paid bool)
}

// MarshalCredits 把点数序列化成存库的 JSON，nil 为空串。
func MarshalCredits(c *Credits) string {
	if c == nil {
		return ""
	}
	raw, _ := json.Marshal(c)
	return string(raw)
}

// UnmarshalCredits 解析存下来的点数，空或解析失败时返回 nil。
func UnmarshalCredits(raw string) *Credits {
	if raw == "" {
		return nil
	}
	var c Credits
	if json.Unmarshal([]byte(raw), &c) != nil {
		return nil
	}
	return &c
}

// PlanExhausted 返回账号共用的窗口（不限模型的，即套餐额度，适用于全部模型）里用完了、还没到重置时间的，有几个时取
// 重置最晚的（要等它们都恢复，不知道重置时间的算最晚）；没有时 ok 为 false。不知道重置时间的也算（到刷新出新额度为止）。
// 单独计额度的模型自己的窗口不算：那是这个模型的额度，用完了由冷却处理。
func PlanExhausted(windows []QuotaWindow, now time.Time) (w QuotaWindow, ok bool) {
	for _, x := range windows {
		if len(x.Models) > 0 || x.Remaining > 0 || (!x.Reset.IsZero() && !now.Before(x.Reset)) {
			continue
		}
		if !ok || x.Reset.IsZero() || (!w.Reset.IsZero() && x.Reset.After(w.Reset)) {
			w, ok = x, true
		}
	}
	return w, ok
}

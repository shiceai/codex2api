package codex

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 生成请求的响应头里带着主额度（真实账号的响应里核对过头名）：
//
//	x-codex-primary-used-percent: 25
//	x-codex-primary-window-minutes: 300
//	x-codex-primary-reset-at: 1800000000（Unix 秒）
//	x-codex-secondary-…（同上，一般是每周）
//
// 没有的窗口也给头，窗口长度是 0、重置时间为空（Free 套餐只有一个 30 天窗口，secondary 就是这样，额度接口给的是
// null），不算一个窗口。
//
// 单独计额度的模型另有一组 x-<计量项>-primary-… 等；请求的是这种模型时，x-codex-primary-* 可能只是它那组的镜像，
// 这时不当主额度用。单独计额度的模型的窗口只靠后台刷新（对上模型要用模型目录）。

var _ upstream.QuotaReporter = (*Adapter)(nil)

// QuotaFromHeader 从响应头取主额度窗口，换掉账号现在的主额度窗口，单独计额度的模型的窗口保留。
func (a *Adapter) QuotaFromHeader(h http.Header, current []upstream.QuotaWindow, now time.Time) ([]upstream.QuotaWindow, bool) {
	primary, hasPrimary := headerWindow(h, "x-codex-primary")
	secondary, hasSecondary := headerWindow(h, "x-codex-secondary")
	if !hasPrimary && !hasSecondary {
		return nil, false
	}
	if hasPrimary && mirrorsNamedLimit(h, primary) {
		return nil, false
	}
	out := []upstream.QuotaWindow{}
	if hasPrimary {
		out = append(out, primary.quotaWindow(nil, "", now))
	}
	if hasSecondary {
		out = append(out, secondary.quotaWindow(nil, "", now))
	}
	for _, w := range current {
		if w.Models != nil {
			out = append(out, w)
		}
	}
	return out, true
}

// headerWindow 读 prefix-used-percent、prefix-window-minutes、prefix-reset-at 三个头；没有已用比例或窗口长度是 0 时
// ok 为 false。
func headerWindow(h http.Header, prefix string) (w usageWindow, ok bool) {
	used, err := strconv.ParseFloat(strings.TrimSpace(h.Get(prefix+"-used-percent")), 64)
	if err != nil || math.IsNaN(used) || math.IsInf(used, 0) {
		return w, false
	}
	w.UsedPercent = used
	mins, err := strconv.ParseInt(strings.TrimSpace(h.Get(prefix+"-window-minutes")), 10, 64)
	switch {
	case err == nil && mins > 0:
		w.LimitWindowSecs = mins * 60
	case err == nil:
		return w, false
	}
	if at, err := strconv.ParseInt(strings.TrimSpace(h.Get(prefix+"-reset-at")), 10, 64); err == nil && at > 0 {
		w.ResetAt = at
	}
	return w, true
}

// mirrorsNamedLimit 判断主额度的 primary 是不是某个单独计额度的模型那组的镜像（三个值都相同）。
func mirrorsNamedLimit(h http.Header, primary usageWindow) bool {
	const suffix = "-primary-used-percent"
	for name := range h {
		name = strings.ToLower(name)
		id, ok := strings.CutSuffix(strings.TrimPrefix(name, "x-"), suffix)
		if !ok || !strings.HasPrefix(name, "x-") || id == "" || id == "codex" {
			continue
		}
		if w, ok := headerWindow(h, "x-"+id+"-primary"); ok && w == primary {
			return true
		}
	}
	return false
}

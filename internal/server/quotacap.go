package server

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 账号按额度窗口的调度上限：窗口已用到上限时这个窗口管的模型不再派新请求，到重置为止（号池见 pool.Account.QuotaCap）。

const (
	// quotaSettingsMax 是一次最多改的窗口数，quotaWindowNameMax 是窗口名的长度上限：只防明显不对的请求。
	quotaSettingsMax   = 20
	quotaWindowNameMax = 64
	// openModelMax 是重置后开窗模型名的长度上限。
	openModelMax = 128
)

// quotaCappedNames 返回账号此刻用到了调度上限的窗口名，按额度窗口的顺序；没有时为空切片。
func quotaCappedNames(a *store.Account, now time.Time) []string {
	out := []string{}
	for _, w := range quotaCapped(a, now) {
		out = append(out, w.Name)
	}
	return out
}

// quotaCapped 返回账号此刻用到了调度上限的窗口（见 upstream.QuotaWindow.Capped）。
func quotaCapped(a *store.Account, now time.Time) []upstream.QuotaWindow {
	if len(a.QuotaSettings) == 0 {
		return nil
	}
	var out []upstream.QuotaWindow
	for _, w := range upstream.UnmarshalQuota(a.QuotaJSON) {
		if w.Capped(a.QuotaSettings[w.Name].Limit, now) {
			out = append(out, w)
		}
	}
	return out
}

// planState 看账号的套餐额度：exhausted 是全账号的额度窗口用完了、还没到重置（见 upstream.PlanExhausted），
// onCredits 是这时开了点数续用、点数能用，号池接着派新请求（上游扣点数）；和号池的判断一致（见 pool.Account.OnCredits）。
func planState(a *store.Account, quota []upstream.QuotaWindow, now time.Time) (exhausted, onCredits bool) {
	if _, exhausted = upstream.PlanExhausted(quota, now); !exhausted {
		return false, false
	}
	c := upstream.UnmarshalCredits(a.CreditsJSON)
	return true, a.UseCredits && c != nil && c.Usable
}

// checkQuotaPatch 校验额度窗口设置的修改：窗口名不为空、不太长，调度上限 0～100（0 表示取消），开窗模型不太长、
// 前后没有空白和控制字符（空串表示取消；模型在不在账号的目录里到开窗时再看，批量设置时各账号的目录可能不同）。
func checkQuotaPatch(patch map[string]store.QuotaSettingPatch) error {
	if len(patch) == 0 {
		return errors.New("quota: nothing to change")
	}
	if len(patch) > quotaSettingsMax {
		return fmt.Errorf("quota: at most %d windows", quotaSettingsMax)
	}
	for name, p := range patch {
		if name == "" || utf8.RuneCountInString(name) > quotaWindowNameMax {
			return fmt.Errorf("quota: invalid window name %q", name)
		}
		if p.Limit != nil && (*p.Limit < 0 || *p.Limit > 100) {
			return errors.New("调度上限应在 0～100 之间（0 表示不设）")
		}
		if p.OpenModel != nil && !validModelName(*p.OpenModel) {
			return errors.New("开窗模型名无效")
		}
	}
	return nil
}

// validModelName 判断开窗用的模型名能不能存：可以为空（不开窗），否则不超过 openModelMax 个字符、前后没有空白、
// 不含控制字符。
func validModelName(m string) bool {
	if m == "" {
		return true
	}
	if utf8.RuneCountInString(m) > openModelMax || strings.TrimSpace(m) != m {
		return false
	}
	return !strings.ContainsFunc(m, unicode.IsControl)
}

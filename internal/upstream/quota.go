package upstream

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"
)

// QuotaWindow 是一个额度窗口：一段时间内能用的量，用完后到重置时间恢复。上游的额度统一成这个形态，号池按它避让、
// 冷却到重置，管理端按它显示。
type QuotaWindow struct {
	// Name 是窗口的显示名（如"5 小时""每周"）。
	Name string
	// Models 是适用的模型，空表示账号的全部模型。
	Models []string
	// Remaining 是剩余比例（0～1）。
	Remaining float64
	// Reset 是下次重置的时间，不知道时为零值；Period 是窗口长度，不知道时为 0。
	Reset  time.Time
	Period time.Duration
}

// quotaWindowJSON 是 QuotaWindow 存库和给管理端的形态：时间是 Unix 毫秒。
type quotaWindowJSON struct {
	Name      string   `json:"name"`
	Models    []string `json:"models,omitempty"`
	Remaining float64  `json:"remaining"`
	ResetAt   int64    `json:"reset_at,omitempty"`
	PeriodMs  int64    `json:"period_ms,omitempty"`
}

func (w QuotaWindow) MarshalJSON() ([]byte, error) {
	v := quotaWindowJSON{Name: w.Name, Models: w.Models, Remaining: w.Remaining, PeriodMs: w.Period.Milliseconds()}
	if !w.Reset.IsZero() {
		v.ResetAt = w.Reset.UnixMilli()
	}
	return json.Marshal(v)
}

func (w *QuotaWindow) UnmarshalJSON(raw []byte) error {
	var v quotaWindowJSON
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	*w = QuotaWindow{Name: v.Name, Models: v.Models, Remaining: min(max(v.Remaining, 0), 1),
		Period: time.Duration(v.PeriodMs) * time.Millisecond}
	if v.ResetAt > 0 {
		w.Reset = time.UnixMilli(v.ResetAt)
	}
	return nil
}

// Applies 报告窗口是否适用于这个模型。
func (w QuotaWindow) Applies(model string) bool {
	return len(w.Models) == 0 || slices.Contains(w.Models, model)
}

// Capped 报告窗口是否到了调度上限 limit（已用百分比，1～100）：已用不少于 limit，并且还没到重置时间（过了重置时间时额度
// 多半已经恢复，只是还没刷新，不算）。limit 为 0 时不算。
func (w QuotaWindow) Capped(limit int, now time.Time) bool {
	if limit <= 0 || (!w.Reset.IsZero() && !now.Before(w.Reset)) {
		return false
	}
	return (1-w.Remaining)*100 >= float64(limit)-1e-6
}

// QuotaFor 汇总适用于 model 的窗口：剩余取最紧的（最小的）；重置时间在有窗口用完时取用完的窗口里最晚重置的
// （要等它们都恢复），否则取最紧那个窗口的。没有适用的窗口时 ok 为 false。model 为空时看全部窗口。
func QuotaFor(windows []QuotaWindow, model string) (remaining float64, reset time.Time, ok bool) {
	var exhausted time.Time
	anyExhausted := false
	for _, w := range windows {
		if model != "" && !w.Applies(model) {
			continue
		}
		if !ok || w.Remaining < remaining {
			remaining, reset = w.Remaining, w.Reset
		}
		ok = true
		if w.Remaining <= 0 {
			anyExhausted = true
			if w.Reset.After(exhausted) {
				exhausted = w.Reset
			}
		}
	}
	if anyExhausted {
		reset = exhausted
	}
	return remaining, reset, ok
}

// MarshalQuota 把额度窗口序列化成存库的 JSON；nil 为空串（没查过）。
func MarshalQuota(windows []QuotaWindow) string {
	if windows == nil {
		return ""
	}
	raw, _ := json.Marshal(windows)
	return string(raw)
}

// UnmarshalQuota 解析存下来的额度窗口，空或解析失败时返回 nil。
func UnmarshalQuota(raw string) []QuotaWindow {
	if raw == "" {
		return nil
	}
	var out []QuotaWindow
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

// MarshalModels 把模型目录序列化成存库的 JSON：原样对象（Native）不进 JSON，只记内容标识（NativeID），对象本身
// 另存（见 ModelNatives）。
func MarshalModels(models []Model) string {
	out := make([]Model, len(models))
	for i, m := range models {
		if len(m.Native) > 0 {
			m.NativeID = NativeKey(m.Native)
		}
		out[i] = m
	}
	raw, _ := json.Marshal(out)
	return string(raw)
}

// ModelNatives 返回目录里各模型的原样对象，键是内容标识（见 NativeKey），没有时为 nil。
func ModelNatives(models []Model) map[string]string {
	var out map[string]string
	for _, m := range models {
		if len(m.Native) == 0 {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[NativeKey(m.Native)] = string(m.Native)
	}
	return out
}

// NativeKey 是原样对象的内容标识：SHA-256 的十六进制。
func NativeKey(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// UnmarshalModels 解析存下来的模型目录，解析失败时返回 nil。
func UnmarshalModels(raw string) []Model {
	var out []Model
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

package upstream

import (
	"testing"
	"time"
)

// 汇总额度：剩余取适用窗口里最紧的；有窗口用完时要等用完的窗口都恢复，重置时间取其中最晚的。
func TestQuotaFor(t *testing.T) {
	now := time.Now()
	h5, week := now.Add(3*time.Hour), now.Add(96*time.Hour)
	windows := []QuotaWindow{
		{Name: "5 小时", Remaining: 0.4, Reset: h5},
		{Name: "每周", Remaining: 0.7, Reset: week},
		{Name: "大模型", Models: []string{"big"}, Remaining: 0.1, Reset: week},
	}
	if rem, reset, ok := QuotaFor(windows, "small"); !ok || rem != 0.4 || !reset.Equal(h5) {
		t.Fatalf("small: %v %v %v", rem, reset, ok)
	}
	if rem, reset, ok := QuotaFor(windows, "big"); !ok || rem != 0.1 || !reset.Equal(week) {
		t.Fatalf("big: %v %v %v", rem, reset, ok)
	}
	if rem, _, ok := QuotaFor(windows, ""); !ok || rem != 0.1 {
		t.Fatalf("all: %v %v", rem, ok)
	}

	windows[0].Remaining, windows[1].Remaining = 0, 0
	if rem, reset, ok := QuotaFor(windows, "small"); !ok || rem != 0 || !reset.Equal(week) {
		t.Fatalf("both exhausted: %v %v %v", rem, reset, ok)
	}
	if _, _, ok := QuotaFor(windows[2:], "small"); ok {
		t.Fatal("no applicable window should report unknown")
	}
	if _, _, ok := QuotaFor(nil, "small"); ok {
		t.Fatal("no windows should report unknown")
	}
}

// 存库的形态：时间是 Unix 毫秒，剩余比例夹在 0～1；nil 表示没查过（空串），空切片是查过但没有窗口。
func TestQuotaJSON(t *testing.T) {
	reset := time.UnixMilli(1_800_000_000_000)
	raw := MarshalQuota([]QuotaWindow{{Name: "5 小时", Models: []string{"m"}, Remaining: 0.25, Reset: reset, Period: 5 * time.Hour}})
	want := `[{"name":"5 小时","models":["m"],"remaining":0.25,"reset_at":1800000000000,"period_ms":18000000}]`
	if raw != want {
		t.Fatalf("marshal: %s", raw)
	}
	got := UnmarshalQuota(raw)
	if len(got) != 1 || !got[0].Reset.Equal(reset) || got[0].Period != 5*time.Hour || got[0].Remaining != 0.25 || got[0].Models[0] != "m" {
		t.Fatalf("round trip: %+v", got)
	}
	if MarshalQuota(nil) != "" || MarshalQuota([]QuotaWindow{}) != "[]" {
		t.Fatal("nil should be empty, empty slice should be []")
	}
	if w := UnmarshalQuota(`[{"name":"x","remaining":1.5},{"name":"y","remaining":-1}]`); w[0].Remaining != 1 || w[1].Remaining != 0 {
		t.Fatalf("clamp: %+v", w)
	}
	if UnmarshalQuota("") != nil || UnmarshalQuota("{") != nil {
		t.Fatal("empty or broken JSON should be nil")
	}
}

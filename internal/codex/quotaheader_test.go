package codex

import (
	"net/http"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/upstream"
)

func TestQuotaFromHeader(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	current := []upstream.QuotaWindow{
		{Name: "5 小时", Remaining: 0.9, Period: 5 * time.Hour},
		{Name: "每周", Remaining: 0.8, Period: 7 * 24 * time.Hour},
		{Name: "gpt-5.3-codex-spark 5 小时", Models: []string{"gpt-5.3-codex-spark"}, Remaining: 0.5},
	}
	a := &Adapter{}

	h := http.Header{}
	h.Set("X-Codex-Primary-Used-Percent", "25")
	h.Set("X-Codex-Primary-Window-Minutes", "300")
	h.Set("X-Codex-Primary-Reset-At", "1800003600")
	h.Set("X-Codex-Secondary-Used-Percent", "140")
	h.Set("X-Codex-Secondary-Window-Minutes", "10080")
	got, ok := a.QuotaFromHeader(h, current, now)
	if !ok || len(got) != 3 {
		t.Fatalf("应换掉两个主额度窗口、保留单独计额度的：%v %+v", ok, got)
	}
	if w := got[0]; w.Name != "5 小时" || w.Remaining != 0.75 || w.Period != 5*time.Hour || !w.Reset.Equal(now.Add(time.Hour)) || w.Models != nil {
		t.Fatalf("primary：%+v", w)
	}
	if w := got[1]; w.Name != "每周" || w.Remaining != 0 || !w.Reset.IsZero() {
		t.Fatalf("secondary（超过 100%% 记 0，没有重置时间）：%+v", w)
	}
	if w := got[2]; w.Remaining != 0.5 || len(w.Models) != 1 {
		t.Fatalf("单独计额度的窗口应保留：%+v", w)
	}

	// Free 套餐：没有的 secondary 也给头，窗口长度 0、重置时间为空，不算窗口。
	free := http.Header{}
	free.Set("X-Codex-Primary-Used-Percent", "2")
	free.Set("X-Codex-Primary-Window-Minutes", "43200")
	free.Set("X-Codex-Primary-Reset-At", "1800003600")
	free.Set("X-Codex-Secondary-Used-Percent", "0")
	free.Set("X-Codex-Secondary-Window-Minutes", "0")
	free.Set("X-Codex-Secondary-Reset-At", "")
	if got, ok := a.QuotaFromHeader(free, nil, now); !ok || len(got) != 1 || got[0].Name != "30 天" || got[0].Remaining != 0.98 {
		t.Fatalf("Free 套餐只有一个 30 天窗口：%v %+v", ok, got)
	}

	if _, ok := a.QuotaFromHeader(http.Header{"X-Request-Id": {"x"}}, current, now); ok {
		t.Fatal("没有额度头时 ok 应为 false")
	}
	bad := http.Header{}
	bad.Set("X-Codex-Primary-Used-Percent", "NaN")
	if _, ok := a.QuotaFromHeader(bad, current, now); ok {
		t.Fatal("已用比例不是数时 ok 应为 false")
	}

	// 请求单独计额度的模型时，x-codex-primary-* 是那组的镜像，不当主额度用。
	h.Set("X-Codex-Bengalfox-Primary-Used-Percent", "25")
	h.Set("X-Codex-Bengalfox-Primary-Window-Minutes", "300")
	h.Set("X-Codex-Bengalfox-Primary-Reset-At", "1800003600")
	h.Set("X-Codex-Bengalfox-Limit-Name", "GPT-5.3-Codex-Spark")
	if _, ok := a.QuotaFromHeader(h, current, now); ok {
		t.Fatal("主额度是镜像时 ok 应为 false")
	}
	h.Set("X-Codex-Bengalfox-Primary-Used-Percent", "60")
	if got, ok := a.QuotaFromHeader(h, current, now); !ok || got[0].Remaining != 0.75 {
		t.Fatalf("不是镜像时照常取主额度：%v %+v", ok, got)
	}
}

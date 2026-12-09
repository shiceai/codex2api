package codex

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 目录去掉账号的套餐用不了的模型（available_in_plans 不含它）；没给 available_in_plans 或不知道套餐时不去掉，
// 不显示的（visibility 为 hide）照常列出。
func TestCatalogPlans(t *testing.T) {
	var r modelsResponse
	err := json.Unmarshal([]byte(`{"models":[
		{"slug":"gpt-6-luna","priority":2,"visibility":"list","available_in_plans":["free","plus"]},
		{"slug":"gpt-reserve","priority":1,"visibility":"hide","available_in_plans":["Free"]},
		{"slug":"codex-auto-review","priority":5,"visibility":"hide","available_in_plans":["plus","pro"]},
		{"slug":"legacy","priority":3}]}`), &r)
	if err != nil {
		t.Fatal(err)
	}
	ids := func(ms []upstream.Model) []string {
		out := []string{}
		for _, m := range ms {
			out = append(out, m.ID)
		}
		return out
	}
	if got := ids(r.catalog("free")); !slices.Equal(got, []string{"gpt-reserve", "gpt-6-luna", "legacy"}) {
		t.Fatalf("free：%v", got)
	}
	if got := ids(r.catalog("pro")); !slices.Equal(got, []string{"legacy", "codex-auto-review"}) {
		t.Fatalf("pro：%v", got)
	}
	if got := ids(r.catalog("")); len(got) != 4 {
		t.Fatalf("不知道套餐时全留：%v", got)
	}
}

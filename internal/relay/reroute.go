package relay

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
)

// KindModelRerouted 是上游把请求改派到别的模型后，账号这个模型的冷却原因。
const KindModelRerouted = "model_rerouted"

// noteServedModel 处理上游报的实际模型（见 upstream.Call.ServedModel）：和请求的模型不同（不分大小写）时是上游把请求
// 改派到了别的模型。当次照常返回（客户端拿到的就是上游给的），账号的这个模型按 Policy.RerouteCooldown 冷却，再发告警。
func (r *Relay) noteServedModel(ctx context.Context, p Policy, account *pool.Account, model, served string) {
	if served == "" || strings.EqualFold(served, model) {
		return
	}
	var until time.Time
	if p.RerouteCooldown > 0 {
		until = time.Now().Add(p.RerouteCooldown)
		r.pool.Cooldown(ctx, account.ID, until, KindModelRerouted, model)
	}
	slog.WarnContext(ctx, "上游把请求换成了其他模型", "account_id", account.ID, "model", model, "served", served,
		"cooldown", p.RerouteCooldown.String())
	r.emit(Event{Type: EventModelRerouted, AccountID: account.ID, Model: model, Served: served, Until: until})
}

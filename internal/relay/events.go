package relay

import "time"

// 值得告警的事件类型（见 Event）。
const (
	EventAccountBanned = "account_banned" // 账号被上游停用（suspended）
	EventTokenInvalid  = "token_invalid"  // 账号因凭据无效或已失效被停用（请求或后台刷新发现）
	EventNoAccount     = "no_account"     // 请求的模型没有可用账号（都在冷却、暂停或已停用，不含并发满）
	EventPoolPaused    = "pool_paused"    // 封禁后全池暂停开始
	EventPoolResumed   = "pool_resumed"   // 全池暂停结束（到时或管理端手动恢复）
	// EventTokenRenewFailed 是账号的访问令牌提前续期失败，到期前还能用（见 upstream.Token.RenewErr）。
	EventTokenRenewFailed = "token_renew_failed"
	// EventPlanExpired 是启用的账号刷新时发现从付费套餐降成了 Free（订阅到期没续上）。
	EventPlanExpired = "plan_expired"
	// EventQuotaRefreshed 是后台刷新了账号的额度或模型目录（号池已重新加载），服务层据此检查额度告警。
	EventQuotaRefreshed = "quota_refreshed"
	// EventResetCreditUsed 是自动用掉了账号的一张额度重置卡（额度已刷新）。
	EventResetCreditUsed = "reset_credit_used"
	// EventModelRerouted 是上游把账号的请求改派到了别的模型（见 upstream.Call.ServedModel）。
	EventModelRerouted = "model_rerouted"
	// EventProxyUnreachable 是请求连不上账号绑定的代理（每次都发，含同号重试的），服务层据此马上测试代理，限频也在那边。
	EventProxyUnreachable = "proxy_unreachable"
)

// Event 是执行层里管理员应该知道的事，由服务层转成告警通知（见 SetEventHandler）。
type Event struct {
	Type      string
	AccountID int64     // 涉及的账号（没有时为 0）
	ProxyID   int64     // EventProxyUnreachable：连不上的代理
	Model     string    // 涉及的模型（客户端请求的名字；EventModelRerouted 是发给上游的模型 ID）
	Served    string    // EventModelRerouted：上游实际用的模型
	RetryAt   time.Time // EventNoAccount：最早有账号恢复的时间，不知道时为零值
	Groups    []int64   // EventNoAccount：请求的 Key 限定的分组，不限时为空
	Until     time.Time // EventPoolPaused：暂停到什么时候；EventPlanExpired：订阅的到期时间，不知道时为零值；EventTokenRenewFailed：令牌的到期时间；EventModelRerouted：冷却到什么时候，不冷却时为零值
	Manual    bool      // EventPoolResumed：是否管理端手动恢复
	Plan      string    // EventPlanExpired：降级前的套餐（显示名）
	Credit    string    // EventResetCreditUsed：用掉的卡的名称（上游给的，可能为空）
	Rule      string    // EventResetCreditUsed：按哪条规则用的（ResetRule*）
	Err       error     // EventTokenRenewFailed：失败的原因，上游拒绝时是 *upstream.Failure
	At        time.Time
}

// SetEventHandler 设置事件回调，只能在开始服务前调用一次。回调在请求路径上同步执行，要快（不读库、不发网络请求）。
func (r *Relay) SetEventHandler(fn func(Event)) {
	r.onEvent = fn
}

func (r *Relay) emit(e Event) {
	if r.onEvent == nil {
		return
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	r.onEvent(e)
}

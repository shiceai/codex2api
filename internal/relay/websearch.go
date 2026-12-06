package relay

import (
	"context"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
)

// 联网搜索（见 kiro.Request.WebSearch）：转换时识别出单独的搜索请求后，Generate 照常选号、换号重试、冷却或停用账号，
// 只是每次尝试调上游的搜索接口（kiro.Client.WebSearch），不调用模型。搜索不扣 credit，所以不模拟提示缓存、不按 credit
// 对齐；用量按官方价另算搜索费（见 pricing.WebSearchPrice），详情里记搜索词、次数和结果条数。

// webSearchQueryMax 是用量详情里搜索词的最大字数。
const webSearchQueryMax = 200

// webSearchDetail 返回记进用量详情的搜索词（过长截断），不是搜索请求时为 nil。次数和结果条数在成功时补上。
func webSearchDetail(built *kiro.Request) *store.UsageWebSearch {
	if built == nil || built.WebSearch == nil {
		return nil
	}
	q := []rune(built.WebSearch.Query)
	if len(q) > webSearchQueryMax {
		q = append(q[:webSearchQueryMax], '…')
	}
	return &store.UsageWebSearch{Query: string(q)}
}

// callWebSearch 用选中的账号搜一次：一次很快的非流式请求，时间限制同非流式生成。客户端要流式时结果整段写成流式事件。
func (r *Relay) callWebSearch(ctx context.Context, account *pool.Account, req Request) (*kiro.Response, []byte, error) {
	callCtx, cancel, _, _ := startCall(ctx, false)
	resp, payload, err := r.client.WebSearch(callCtx, account.ProxyURL, account.Credential(), req.built, req.Stream)
	if err != nil {
		cancel()
		return nil, payload, err
	}
	resp.Body = withCancel(resp.Body, cancel)
	return resp, payload, nil
}

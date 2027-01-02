package relay

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// rotatingUpstream 在模拟适配外面包一层会轮换凭据的取令牌：凭据是"令牌#版本"，访问令牌是"令牌"（模拟上游按它认
// 账号），令牌一小时后过期；force 时版本加一（像刷新后 refresh token 轮换）。记下每次收到的凭据。
type rotatingUpstream struct {
	*mockupstream.Adapter
	mu    sync.Mutex
	calls []string
}

func (u *rotatingUpstream) Token(_ context.Context, _ *http.Client, acc upstream.Account, force bool) (upstream.Token, error) {
	u.mu.Lock()
	u.calls = append(u.calls, fmt.Sprintf("%s force=%v", acc.Credential, force))
	u.mu.Unlock()
	key, ver, _ := strings.Cut(acc.Credential, "#")
	tok := upstream.Token{Access: key, Expires: time.Now().Add(time.Hour)}
	if force {
		n := 0
		fmt.Sscan(ver, &n)
		tok.Credential = fmt.Sprintf("%s#%d", key, n+1)
	}
	return tok, nil
}

func (u *rotatingUpstream) Calls() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.calls...)
}

// 访问令牌按过期时间缓存，不每个请求都取；上游拒绝令牌时强制刷新一次、换上轮换后的凭据（落库）并重试成功，
// 之后的取令牌用新凭据。
func TestTokenCacheAndForcedRefresh(t *testing.T) {
	e := newEnv(t, "a")
	up := &rotatingUpstream{Adapter: &mockupstream.Adapter{Base: e.base}}
	e.relay.up = up

	for range 2 {
		if status, _, _, err := e.generate("mock-standard", false); err != nil || status != http.StatusOK {
			t.Fatalf("generate: %d %v", status, err)
		}
	}
	if calls := up.Calls(); len(calls) != 1 || calls[0] != "a force=false" {
		t.Fatalf("令牌没过期时应只取一次：%v", calls)
	}

	e.up.Script("a", mockupstream.InvalidToken)
	if status, _, key, err := e.generate("mock-standard", false); err != nil || status != http.StatusOK || key != "a" {
		t.Fatalf("上游拒绝令牌后刷新重试应成功：%d %s %v", status, key, err)
	}
	if calls := up.Calls(); len(calls) != 2 || calls[1] != "a force=true" {
		t.Fatalf("应强制刷新一次：%v", calls)
	}
	acc, err := e.store.GetAccount(context.Background(), e.enc, e.ids["a"])
	if err != nil || acc.Credential != "a#1" || acc.Status != store.StatusEnabled {
		t.Fatalf("轮换后的凭据应落库、账号不停用：%+v %v", acc, err)
	}

	// 号池里的凭据还是旧的（没重新加载），再次刷新时用的是缓存里最新的。刷新后的重发不算在"最多尝试"里，只许尝试
	// 一次时照样重发。
	p := e.relay.Policy()
	p.MaxAttempts = 1
	e.relay.SetPolicy(p)
	e.up.Script("a", mockupstream.InvalidToken)
	if status, _, _, err := e.generate("mock-standard", false); err != nil || status != http.StatusOK {
		t.Fatalf("第二次刷新重试应成功：%d %v", status, err)
	}
	if calls := up.Calls(); len(calls) != 3 || calls[2] != "a#1 force=true" {
		t.Fatalf("应用最新的凭据刷新：%v", calls)
	}

	// 重新导入换了凭据：缓存作废，用号池里的新凭据。
	if err := e.store.SetAccountCredential(context.Background(), e.enc, e.ids["a"], "a#9"); err != nil {
		t.Fatal(err)
	}
	if err := e.relay.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, _, _, err := e.generate("mock-standard", false); err != nil || status != http.StatusOK {
		t.Fatalf("generate: %d %v", status, err)
	}
	if calls := up.Calls(); len(calls) != 4 || calls[3] != "a#9 force=false" {
		t.Fatalf("凭据换了应重新取令牌：%v", calls)
	}
}

// renewingUpstream 取令牌时按 tok 回，记下次数。
type renewingUpstream struct {
	*mockupstream.Adapter
	tok   upstream.Token
	calls int
}

func (u *renewingUpstream) Token(context.Context, *http.Client, upstream.Account, bool) (upstream.Token, error) {
	u.calls++
	return u.tok, nil
}

// 适配说提前续期失败、原来的令牌还能用：请求照常成功，不停用账号，发一次事件；到适配给的时间之前一直用缓存的令牌，
// 到了才再去取。
func TestTokenRenewFailure(t *testing.T) {
	e := newEnv(t, "a")
	events := e.collectEvents()
	expires := time.Now().Add(20 * time.Hour)
	f := upstream.NewFailure(http.StatusUnauthorized, upstream.KindUnauthorized, "refresh token 已作废", nil)
	up := &renewingUpstream{Adapter: &mockupstream.Adapter{Base: e.base},
		tok: upstream.Token{Access: "a", Expires: expires, RenewAt: time.Now().Add(time.Hour), RenewErr: &f}}
	e.relay.up = up
	send := func() {
		t.Helper()
		if status, _, _, err := e.generate(standard, false); err != nil || status != http.StatusOK {
			t.Fatalf("令牌还能用，请求应成功：%d %v", status, err)
		}
	}
	send()
	send()
	if up.calls != 1 {
		t.Fatalf("没到再试的时间不应再取令牌：%d 次", up.calls)
	}
	ev := events.of(EventTokenRenewFailed)
	if len(ev) != 1 || ev[0].AccountID != e.ids["a"] || !ev[0].Until.Equal(expires) || ev[0].Err == nil {
		t.Fatalf("应发一次续期失败：%+v", ev)
	}
	if a, err := e.store.GetAccount(context.Background(), e.enc, e.ids["a"]); err != nil || a.Status != store.StatusEnabled {
		t.Fatalf("不应停用账号：%+v %v", a, err)
	}

	up.tok = upstream.Token{Access: "a", Expires: expires, RenewAt: time.Now().Add(time.Hour)}
	entry := e.relay.tokens.entry(e.ids["a"])
	entry.mu.Lock()
	entry.renew = time.Now().Add(-time.Second)
	entry.mu.Unlock()
	send()
	if up.calls != 2 || len(events.of(EventTokenRenewFailed)) != 1 {
		t.Fatalf("到了时间应再续期：%d 次", up.calls)
	}
}

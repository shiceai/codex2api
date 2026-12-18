package codex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/upstream"
)

const (
	testSession = "01a259a6-c599-7562-a66d-08daabfa1521" // 官方 CLI 的会话 ID 是 UUIDv7
	testTurn    = "01a259a6-c9b1-7482-a5e2-8d01eb66038c"
)

// 映射结果固定（派生规则改了上游的缓存键会全变）；同一账号同一原值结果相同，不同账号不同；UUIDv7 保留毫秒时间戳。
func TestScopedID(t *testing.T) {
	if got := scopedID("inst-a", testSession); got != "01a259a6-c599-7885-bc19-80968d69e52a" {
		t.Errorf("UUIDv7 映射 = %s", got)
	}
	if got := scopedID("inst-a", "my-cache-key"); got != "5ac731f7-de71-43d6-88d6-2fbbfba288e2" {
		t.Errorf("普通值映射 = %s", got)
	}
	if scopedID("inst-b", testSession) == scopedID("inst-a", testSession) {
		t.Error("不同账号应得到不同的结果")
	}
	if got := scopedID("inst-b", strings.ToUpper(testSession)); !strings.HasPrefix(got, "01a259a6-c599-7") {
		t.Errorf("大写的 UUIDv7 也应保留时间戳：%s", got)
	}
}

func TestScopedWindowAndCacheKey(t *testing.T) {
	s := scopedID("i", testSession)
	cases := map[string]string{
		testSession + ":0":  s + ":0",
		testSession + ":12": s + ":12",
		testSession + ":x":  scopedID("i", testSession+":x"),
		"window-1":          scopedID("i", "window-1"),
	}
	for in, want := range cases {
		if got := scopedWindowID("i", in); got != want {
			t.Errorf("窗口 ID %q → %q，应为 %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		testSession:                  s,
		"guardian:" + testSession:    "guardian:" + s,
		"guardian-v2:" + testSession: "guardian-v2:" + s,
		"guardian:abc":               scopedID("i", "guardian:abc"),
	} {
		if got := scopedCacheKey("i", in); got != want {
			t.Errorf("缓存键 %q → %q，应为 %q", in, got, want)
		}
	}
}

// turn metadata：会话类标识映射、安装身份换掉，轮次 ID、其他字段、嵌套对象、顺序和写法都不变；不是 JSON 对象时原样。
func TestScopeTurnMetadata(t *testing.T) {
	s := scopedID("i", testSession)
	raw := `{"installation_id":"old","session_id":"` + testSession + `","thread_id":"` + testSession + `","agent_name":"/root",` +
		`"turn_id":"` + testTurn + `","window_id":"` + testSession + `:0","window_number":0,"context_window_id":"ctx-1",` +
		`"root_turn_id":"` + testTurn + `","sandbox":"none","auto_review_enabled":false,"nested":{"session_id":"keep"}}`
	want := `{"installation_id":"i","session_id":"` + s + `","thread_id":"` + s + `","agent_name":"/root",` +
		`"turn_id":"` + testTurn + `","window_id":"` + s + `:0","window_number":0,"context_window_id":"` + scopedID("i", "ctx-1") + `",` +
		`"root_turn_id":"` + testTurn + `","sandbox":"none","auto_review_enabled":false,"nested":{"session_id":"keep"}}`
	if got := scopeTurnMetadata("i", raw, false); got != want {
		t.Errorf("turn metadata =\n%s\n应为\n%s", got, want)
	}
	for _, bad := range []string{"", "not json", `["a"]`, `{"session_id":`} {
		if got := scopeTurnMetadata("i", bad, false); got != bad {
			t.Errorf("%q 应原样返回，得到 %q", bad, got)
		}
	}
}

// 去掉工作区 Git 信息：workspaces 字段整个去掉（在开头、中间、结尾都行），其余字段、顺序和写法不变；关着时原样保留。
func TestScopeTurnMetadataStripGit(t *testing.T) {
	ws := `"workspaces":{"/home/alice/proj":{"associated_remote_urls":{"origin":"https://github.com/alice/proj.git"},"latest_git_commit_hash":"abc","has_changes":true}}`
	for _, c := range []struct{ raw, want string }{
		{`{"turn_id":"t",` + ws + `,"sandbox":"none"}`, `{"turn_id":"t","sandbox":"none"}`},
		{`{` + ws + `,"turn_id":"t"}`, `{"turn_id":"t"}`},
		{`{"turn_id":"t",` + ws + `}`, `{"turn_id":"t"}`},
		{`{` + ws + `}`, `{}`},
		{`{"turn_id":"t","workspace_kind":"local"}`, `{"turn_id":"t","workspace_kind":"local"}`},
	} {
		if got := scopeTurnMetadata("i", c.raw, true); got != c.want {
			t.Errorf("%s →\n%s\n应为\n%s", c.raw, got, c.want)
		}
		if got := scopeTurnMetadata("i", c.raw, false); got != c.raw {
			t.Errorf("关着时应原样：%s → %s", c.raw, got)
		}
	}
}

// 去掉工作区 Git 信息时，请求头和请求体 client_metadata 里的 turn metadata 都去掉 workspaces。
func TestSendStripWorkspaceGit(t *testing.T) {
	f := &fakeBackend{}
	a, hc := newTestAdapter(t, f, time.Unix(1_800_000_000, 0))
	meta := `{"turn_id":"` + testTurn + `","workspaces":{"/home/alice/proj":{"latest_git_commit_hash":"abc"}},"sandbox":"none"}`
	in := http.Header{}
	in.Set("X-Codex-Turn-Metadata", meta)
	raw, _ := json.Marshal(map[string]any{"input": "hi", "client_metadata": map[string]any{"x-codex-turn-metadata": meta}})
	c := &credential{AccessToken: "at-1", AccountID: "acct-1", InstallationID: "inst-1"}
	for _, strip := range []bool{true, false} {
		call, err := a.Send(context.Background(), hc, upstream.Account{ID: 1, Credential: c.encode()}, "at-live",
			&upstream.Request{Model: "gpt-5.5", Body: raw, Header: in, StripWorkspaceGit: strip})
		if err != nil || call.Status != http.StatusOK {
			t.Fatalf("send: %+v %v", call, err)
		}
		_, _ = io.ReadAll(call.Body)
		got := []string{f.lastHeader.Get("X-Codex-Turn-Metadata")}
		m, _ := f.lastBody["client_metadata"].(map[string]any)
		s, _ := m["x-codex-turn-metadata"].(string)
		got = append(got, s)
		for _, g := range got {
			if strings.Contains(g, "workspaces") == strip || !strings.Contains(g, `"sandbox":"none"`) {
				t.Errorf("strip=%v：%s", strip, g)
			}
		}
	}
}

// 转发 Codex 协议的请求头并按账号映射；SDK、浏览器、链路追踪、账号路由、设备证明这类不转；身份头、安装身份和路由
// 提示用适配自己的；请求体里的 prompt_cache_key、client_metadata 一起映射，轮次 ID 不动。
func TestSendForwardsClientHeaders(t *testing.T) {
	f := &fakeBackend{}
	a, hc := newTestAdapter(t, f, time.Unix(1_800_000_000, 0))
	in := http.Header{}
	for k, v := range map[string]string{
		"Session-Id": testSession, "Thread-Id": testSession, "X-Codex-Window-Id": testSession + ":0",
		"X-Codex-Turn-Metadata": `{"installation_id":"client-inst","session_id":"` + testSession + `","turn_id":"` + testTurn + `"}`,
		"X-Codex-Beta-Features": "remote_compaction_v2", "X-Codex-Exclude": "tools,usage.attribution",
		"X-Openai-Internal-Codex-Responses-Lite": "true", "X-Openai-Subagent": "review",
		"X-Codex-Installation-Id": "client-inst", "X-Codex-Routing-Hint": "model=client",
		"Originator": "codex_exec", "User-Agent": "codex_exec/0.175.0", "Version": "0.175.0",
		"X-Stainless-Os": "Linux", "Traceparent": "00-abc-def-01", "Origin": "https://example.com",
		"X-Openai-Account-Routing-Override": "other", "X-Oai-Attestation": "x", "Chatgpt-Account-Id": "acct-other",
	} {
		in.Set(k, v)
	}
	body := `{"input":"hi","prompt_cache_key":"` + testSession + `","client_metadata":{"originator":"Codex Desktop","session_id":"` + testSession +
		`","turn_id":"` + testTurn + `","x-codex-installation-id":"client-inst","x-codex-window-id":"` + testSession + `:0",` +
		`"x-codex-turn-metadata":"{\"session_id\":\"` + testSession + `\",\"turn_id\":\"` + testTurn + `\"}"}}`
	c := &credential{AccessToken: "at-1", AccountID: "acct-1", InstallationID: "inst-1"}
	call, err := a.Send(context.Background(), hc, upstream.Account{ID: 1, Credential: c.encode()}, "at-live",
		&upstream.Request{Model: "gpt-5.5", Body: []byte(body), Header: in})
	if err != nil || call.Status != http.StatusOK {
		t.Fatalf("send: %+v %v", call, err)
	}
	_, _ = io.ReadAll(call.Body)
	s := scopedID("inst-1", testSession)
	h := f.lastHeader
	for k, want := range map[string]string{
		"Session-Id": s, "Thread-Id": s, "X-Client-Request-Id": s, "X-Codex-Window-Id": s + ":0",
		"X-Codex-Turn-Metadata": `{"installation_id":"inst-1","session_id":"` + s + `","turn_id":"` + testTurn + `"}`,
		"X-Codex-Beta-Features": "remote_compaction_v2", "X-Codex-Exclude": "tools,usage.attribution",
		"X-Openai-Internal-Codex-Responses-Lite": "true", "X-Openai-Subagent": "review",
		"X-Codex-Installation-Id": "inst-1", "X-Codex-Routing-Hint": "model=gpt-5.5",
		"Originator": clientOriginator, "User-Agent": "codex_exec/" + builtinVersion + " (Debian 12.0.0; x86_64) xterm-256color (codex_exec; " + builtinVersion + ")", "Version": "", "Chatgpt-Account-Id": "acct-1",
		"X-Stainless-Os": "", "Traceparent": "", "Origin": "", "X-Openai-Account-Routing-Override": "", "X-Oai-Attestation": "",
	} {
		if got := h.Get(k); got != want {
			t.Errorf("请求头 %s = %q，应为 %q", k, got, want)
		}
	}
	b := f.lastBody
	meta, _ := b["client_metadata"].(map[string]any)
	if b["prompt_cache_key"] != s || meta["session_id"] != s || meta["turn_id"] != testTurn || meta["x-codex-installation-id"] != "inst-1" ||
		meta["x-codex-window-id"] != s+":0" || meta["x-codex-turn-metadata"] != `{"session_id":"`+s+`","turn_id":"`+testTurn+`"}` ||
		meta["originator"] != clientOriginator {
		t.Errorf("请求体映射不对：prompt_cache_key=%v client_metadata=%v", b["prompt_cache_key"], meta)
	}

	// 另一个账号映射成不同的值；session_id 的写法也认；没给线程 ID 时请求 ID 用会话 ID；自动审核不带路由提示。
	in = http.Header{}
	in.Set("session_id", testSession)
	in.Set("X-Codex-Guardian", "reviewer")
	c2 := &credential{AccessToken: "at-2", AccountID: "acct-2", InstallationID: "inst-2"}
	call, err = a.Send(context.Background(), hc, upstream.Account{ID: 2, Credential: c2.encode()}, "at-2",
		&upstream.Request{Model: "gpt-5.5", Body: []byte(`{"input":"hi"}`), Header: in})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(call.Body)
	s2 := scopedID("inst-2", testSession)
	if h := f.lastHeader; s2 == s || h.Get("Session-Id") != s2 || h.Get("X-Client-Request-Id") != s2 || h.Get("X-Codex-Routing-Hint") != "" ||
		h.Get("X-Codex-Guardian") != "reviewer" {
		t.Errorf("第二个账号：Session-Id=%q X-Client-Request-Id=%q routing=%q guardian=%q", h.Get("Session-Id"),
			h.Get("X-Client-Request-Id"), h.Get("X-Codex-Routing-Hint"), h.Get("X-Codex-Guardian"))
	}
}

// 上游签发的轮次状态回给客户端；客户端带回来时只转给签发它的账号，不知道归属的照常转。
func TestSendTurnState(t *testing.T) {
	f := &fakeBackend{turnState: "ts-1"}
	a, hc := newTestAdapter(t, f, time.Unix(1_800_000_000, 0))
	send := func(id int64, state string) *upstream.Call {
		t.Helper()
		c := &credential{AccessToken: "at", AccountID: "acct", InstallationID: "inst"}
		in := http.Header{}
		if state != "" {
			in.Set("X-Codex-Turn-State", state)
		}
		call, err := a.Send(context.Background(), hc, upstream.Account{ID: id, Credential: c.encode()}, "at",
			&upstream.Request{Model: "gpt-5.5", Body: []byte(`{"input":"hi"}`), Header: in})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(call.Body)
		return call
	}
	if call := send(1, ""); call.ClientHeader.Get("X-Codex-Turn-State") != "ts-1" {
		t.Fatalf("轮次状态应回给客户端：%v", call.ClientHeader)
	}
	f.turnState = ""
	for _, c := range []struct {
		account int64
		state   string
		want    string
	}{{1, "ts-1", "ts-1"}, {2, "ts-1", ""}, {2, "ts-unknown", "ts-unknown"}} {
		if call := send(c.account, c.state); f.lastHeader.Get("X-Codex-Turn-State") != c.want || call.ClientHeader != nil {
			t.Errorf("账号 %d 带 %s：转发了 %q，应为 %q；回给客户端 %v", c.account, c.state,
				f.lastHeader.Get("X-Codex-Turn-State"), c.want, call.ClientHeader)
		}
	}
}

func TestTurnStatesExpireAndEvict(t *testing.T) {
	var ts turnStates
	now := time.Unix(1_800_000_000, 0)
	ts.note("a", 1, now)
	if id, ok := ts.owner("a", now.Add(time.Hour)); !ok || id != 1 {
		t.Fatalf("owner = %d %v", id, ok)
	}
	if _, ok := ts.owner("a", now.Add(time.Hour+turnStateTTL+time.Second)); ok {
		t.Fatal("闲置过期的应忘掉")
	}
	for i := range turnStateLimit + 1 {
		ts.note(strconv.Itoa(i), 1, now)
	}
	if n := len(ts.m); n > turnStateLimit {
		t.Fatalf("记录数 %d 超过上限", n)
	}
}

func TestRequestID(t *testing.T) {
	h := http.Header{"Cf-Ray": {"ray"}}
	if got := requestID(h); got != "ray" {
		t.Fatalf("got %q", got)
	}
	h.Set("X-Request-Id", "req")
	h.Set("X-Oai-Request-Id", "oai")
	if got := requestID(h); got != "oai" {
		t.Fatalf("got %q", got)
	}
}

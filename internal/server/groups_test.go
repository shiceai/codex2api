package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/notify"
	"github.com/shiceai/codex2api/internal/relay"
)

// 账号分组：Key 限定了分组时只列、只用这些分组的账号；还有 Key 限定着的分组不能删（说明是哪个 Key），
// 不存在的分组不能分配给 Key 和账号。
func TestAccountGroupsScopeKeys(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importAndKey(t, srv)

	var accounts struct {
		Accounts []struct {
			ID      int64 `json:"id"`
			GroupID int64 `json:"group_id"`
		} `json:"accounts"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, ""), &accounts)
	accountID := accounts.Accounts[0].ID

	var created struct {
		Group struct {
			ID int64 `json:"id"`
		} `json:"group"`
	}
	decode(t, doReq(t, srv, http.MethodPost, "/api/admin/account-groups", nil, `{"name":" 自用 "}`), &created)
	g := created.Group.ID
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/account-groups", nil, `{"name":"自用"}`); resp.StatusCode != http.StatusConflict {
		t.Fatalf("同名分组应返回 409，实际 %d", resp.StatusCode)
	}
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/keys", nil, `{"name":"bad","group_ids":[999]}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("限定不存在的分组应返回 400，实际 %d", resp.StatusCode)
	}

	var key struct {
		Secret string `json:"secret"`
	}
	decode(t, doReq(t, srv, http.MethodPost, "/api/admin/keys", nil, fmt.Sprintf(`{"name":"friend","group_ids":[%d,%d]}`, g, g)), &key)
	auth := map[string]string{"x-api-key": key.Secret}
	body := messagesBody("hi")

	// 账号还没分进这个组：列表为空，生成返回 503。
	if out := readBody(doReq(t, srv, http.MethodGet, "/v1/models", auth, "")); strings.Contains(out, "claude") {
		t.Fatalf("分组里没有账号时模型列表应为空，实际 %s", out)
	}
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, body); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("分组里没有账号时应返回 503，实际 %d", resp.StatusCode)
	}

	if resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/batch", nil, `{"action":"set_group","ids":[1],"group_id":999}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("分到不存在的分组应返回 404，实际 %d", resp.StatusCode)
	}
	if resp := doReq(t, srv, http.MethodPut, fmt.Sprintf("/api/admin/accounts/%d/settings", accountID), nil, fmt.Sprintf(`{"group_id":%d}`, g)); resp.StatusCode != http.StatusOK {
		t.Fatalf("设置分组：%d %s", resp.StatusCode, readBody(resp))
	}
	if out := readBody(doReq(t, srv, http.MethodGet, "/v1/models", auth, "")); !strings.Contains(out, "claude-sonnet-4.5") {
		t.Fatalf("账号分进分组后应列出它的模型，实际 %s", out)
	}
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("账号分进分组后应能生成，实际 %d %s", resp.StatusCode, readBody(resp))
	}

	resp := doReq(t, srv, http.MethodDelete, fmt.Sprintf("/api/admin/account-groups/%d", g), nil, "")
	if out := readBody(resp); resp.StatusCode != http.StatusConflict || !strings.Contains(out, "friend") {
		t.Fatalf("还有 Key 限定着的分组应拒绝删除并说明是哪个 Key，实际 %d %s", resp.StatusCode, out)
	}
	var groups struct {
		Groups []struct {
			Name     string `json:"name"`
			Accounts int    `json:"accounts"`
			Keys     int    `json:"keys"`
		} `json:"groups"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/account-groups", nil, ""), &groups)
	if len(groups.Groups) != 1 || groups.Groups[0].Name != "自用" || groups.Groups[0].Accounts != 1 || groups.Groups[0].Keys != 1 {
		t.Fatalf("分组列表：%+v", groups.Groups)
	}
}

// 没号告警：Key 限定了分组时写明分组名称、影响只说这些分组的 Key，按模型和分组分别限频；不限时没有分组一项。
func TestNoAccountAlertGroups(t *testing.T) {
	svc, st := newTestService(t)
	ctx := context.Background()
	g, err := st.CreateAccountGroup(ctx, "自用")
	if err != nil {
		t.Fatal(err)
	}
	field := func(m notify.Message, label string) string {
		for _, f := range m.Fields {
			if f.Label == label {
				return f.Value
			}
		}
		return ""
	}
	scoped, ok := svc.relayEventMessage(ctx, relay.Event{Type: relay.EventNoAccount, Model: "claude-sonnet-4.5", Groups: []int64{g.ID, 999}})
	if !ok || field(scoped, "分组") != "自用、#999" || !strings.Contains(field(scoped, "影响"), "限定这些分组") {
		t.Fatalf("限定分组的告警：%+v", scoped.Fields)
	}
	all, _ := svc.relayEventMessage(ctx, relay.Event{Type: relay.EventNoAccount, Model: "claude-sonnet-4.5"})
	if field(all, "分组") != "" || all.Key == scoped.Key {
		t.Fatalf("不限分组的告警不应有分组一项，且和限定分组的分别限频：%+v %q %q", all.Fields, all.Key, scoped.Key)
	}
}

package codex

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/upstream"
)

// makeJWT 造一个不签名的 JWT（适配只解码不验签）。
func makeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	enc := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	return enc(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." + enc(claims) + ".sig"
}

func accessToken(t *testing.T, exp time.Time, plan string) string {
	return makeJWT(t, map[string]any{"exp": exp.Unix(), "https://api.openai.com/profile": map[string]any{"email": "alice@example.com"},
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-1", "chatgpt_user_id": "user-1", "chatgpt_plan_type": plan}})
}

// fakeBackend 是假的 ChatGPT 后端和 OAuth：记下收到的请求，令牌刷新时轮换 refresh token。
type fakeBackend struct {
	t           *testing.T
	mu          sync.Mutex
	refreshes   int
	refreshErr  string // 非空时刷新回 400，error.code 是它，refreshMsg 非空时是错误说明
	refreshMsg  string
	rt          string // 当前有效的 refresh token
	newAccess   string
	lastHeader  http.Header
	lastBody    map[string]any
	genStatus   int
	genBody     string
	turnState   string // 非空时生成请求的响应头带上这个轮次状态
	usageStatus int
	// authCode、authVerifier 是登录换令牌时认的授权码和 PKCE verifier，lastForm 是收到的表单。
	authCode     string
	authVerifier string
	lastForm     url.Values
	tokenUA      string // 最近一次 /oauth/token 请求的 User-Agent
	tokenHeader  http.Header
	tokenBody    string // 最近一次 /oauth/token 请求的原始请求体
	whoamiHeader http.Header
	// resetHeader、resetBody 是最近一次用卡请求的请求头和原始请求体，resetCode 是用卡回的结果（空时回 reset），
	// resetStatus 非 0 时用卡回这个状态码。
	resetHeader http.Header
	resetBody   string
	resetCode   string
	resetStatus int
	// imagePath、imageBody 是最近一次生图、改图请求的路径和原始请求体（请求头在 lastHeader）。
	imagePath string
	imageBody string
}

func (f *fakeBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/oauth/token":
		f.tokenUA = r.Header.Get("User-Agent")
		f.tokenHeader = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		f.tokenBody = string(raw)
		r.Body = io.NopCloser(strings.NewReader(f.tokenBody))
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
			_ = r.ParseForm()
			f.lastForm = r.PostForm
			if r.PostForm.Get("code") != f.authCode || r.PostForm.Get("code_verifier") != f.authVerifier {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"Invalid authorization code"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": f.newAccess, "refresh_token": "rt-login", "id_token": "x.y.z"})
			return
		}
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["client_id"] != oauthClientID || req["grant_type"] != "refresh_token" {
			f.t.Errorf("刷新请求不对：%v", req)
		}
		f.refreshes++
		if f.refreshErr != "" || req["refresh_token"] != f.rt {
			code := f.refreshErr
			if code == "" {
				code = "refresh_token_reused"
			}
			msg := f.refreshMsg
			if msg == "" {
				msg = "bad refresh token " + req["refresh_token"]
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"`+code+`","message":"`+msg+`"}}`)
			return
		}
		f.rt = "rt-new"
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": f.newAccess, "refresh_token": f.rt})
	case whoamiPath:
		f.whoamiHeader = r.Header.Clone()
		if r.Header.Get("Authorization") != "Bearer at-good" || r.Header.Get("Originator") != clientOriginator {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body := `{"email":"pat@example.com","chatgpt_user_id":"user-2","chatgpt_account_id":"acct-2","chatgpt_plan_type":"plus","chatgpt_account_is_fedramp":false}`
		// 客户端接受 zstd 时压缩回，核对能解开。
		if strings.Contains(r.Header.Get("Accept-Encoding"), "zstd") {
			zw, _ := zstd.NewWriter(nil)
			w.Header().Set("Content-Encoding", "zstd")
			_, _ = w.Write(zw.EncodeAll([]byte(body), nil))
			return
		}
		_, _ = io.WriteString(w, body)
	case "/backend-api/codex/models":
		f.lastHeader = r.Header.Clone()
		if r.URL.Query().Get("client_version") != builtinVersion {
			f.t.Errorf("模型目录没带 client_version：%s", r.URL.RawQuery)
		}
		w.Header().Set("Etag", `W/"m1"`)
		body := `{"models":[{"slug":"gpt-5.5","display_name":"GPT-5.5","priority":1,"context_window":272000,
			"supported_reasoning_levels":[{"effort":"low","description":"x"},{"effort":"medium"},{"effort":"high"},{"effort":"xhigh"}],
			"input_modalities":["text","image","audio"]},
			{"slug":"gpt-5.5-codex-mini","display_name":"GPT-5.5-Codex-Mini","priority":5},
			{"slug":"gpt-5.3-codex-spark","display_name":"GPT-5.3-Codex-Spark","priority":3}]}`
		// 客户端接受 zstd 时按 zstd 压缩回（和上游一样），核对能解开。
		if strings.Contains(r.Header.Get("Accept-Encoding"), "zstd") {
			zw, _ := zstd.NewWriter(nil)
			w.Header().Set("Content-Encoding", "zstd")
			_, _ = w.Write(zw.EncodeAll([]byte(body), nil))
			return
		}
		_, _ = io.WriteString(w, body)
	case "/backend-api/wham/usage":
		f.lastHeader = r.Header.Clone()
		if f.usageStatus != 0 {
			w.WriteHeader(f.usageStatus)
			_, _ = io.WriteString(w, `{"detail":"Unauthorized"}`)
			return
		}
		_, _ = io.WriteString(w, `{"plan_type":"pro","rate_limit":{"allowed":true,"limit_reached":false,
			"primary_window":{"used_percent":25,"limit_window_seconds":18000,"reset_at":1900000000},
			"secondary_window":{"used_percent":60,"limit_window_seconds":604800,"reset_after_seconds":3600}},
			"additional_rate_limits":[{"limit_name":"GPT-5.3-Codex-Spark","rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":604800,"reset_at":1900000100}}},
			{"limit_name":"unknown-model","rate_limit":{"primary_window":{"used_percent":5}}}],
			"rate_limit_reset_credits":{"available_count":2}}`)
	case "/backend-api/wham/rate-limit-reset-credits":
		f.lastHeader = r.Header.Clone()
		_, _ = io.WriteString(w, `{"credits":[{"id":"c1","reset_type":"codex_rate_limits","status":"available","granted_at":"2026-12-01T00:00:00Z",
			"expires_at":"2027-01-01T08:00:00.5+08:00","title":"Usage limit reset","description":"Resets your Codex usage limits"},
			{"id":"c2","reset_type":"codex_rate_limits","status":"redeemed","granted_at":"2026-11-01T00:00:00Z","expires_at":null,"title":null,"description":null}],
			"available_count":1}`)
	case "/backend-api/wham/rate-limit-reset-credits/consume":
		f.resetHeader = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		f.resetBody = string(raw)
		if f.resetStatus != 0 {
			w.WriteHeader(f.resetStatus)
			_, _ = io.WriteString(w, `{"detail":"Unauthorized"}`)
			return
		}
		code := f.resetCode
		if code == "" {
			code = "reset"
		}
		_, _ = io.WriteString(w, `{"code":"`+code+`","windows_reset":2}`)
	case "/backend-api/codex/images/generations", "/backend-api/codex/images/edits":
		f.lastHeader = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		f.imagePath, f.imageBody = r.URL.Path, string(raw)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Add("Set-Cookie", "__cf_bm=img1; Path=/; Max-Age=3600")
		_, _ = io.WriteString(w, `{"created":1,"data":[{"b64_json":"AAAA"}],"usage":{"input_tokens":12,"output_tokens":1056}}`)
	case "/backend-api/codex/responses":
		f.lastHeader = r.Header.Clone()
		zr, err := zstd.NewReader(r.Body)
		if err != nil {
			f.t.Fatal(err)
		}
		raw, err := io.ReadAll(zr)
		if err != nil {
			f.t.Errorf("请求体不是 zstd：%v", err)
		}
		f.lastBody = nil
		_ = json.Unmarshal(raw, &f.lastBody)
		if f.genStatus != 0 {
			w.WriteHeader(f.genStatus)
			_, _ = io.WriteString(w, f.genBody)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Models-Etag", ` W/"m1" `)
		if f.turnState != "" {
			w.Header().Set("X-Codex-Turn-State", f.turnState)
		}
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n"+
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"+
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[],"+
			"\"usage\":{\"input_tokens\":10,\"input_tokens_details\":{\"cached_tokens\":4},\"output_tokens\":7,\"output_tokens_details\":{\"reasoning_tokens\":3}}}}\n\n")
	default:
		http.NotFound(w, r)
	}
}

func newTestAdapter(t *testing.T, f *fakeBackend, now time.Time) (*Adapter, *http.Client) {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return &Adapter{now: func() time.Time { return now }, backend: srv.URL + "/backend-api", token: srv.URL + "/oauth/token"}, srv.Client()
}

func TestParseImport(t *testing.T) {
	at := makeJWT(t, map[string]any{"exp": 1})
	cases := []struct {
		name, raw             string
		access, refresh, acct string
		bad                   bool
	}{
		{name: "auth.json", raw: `{"OPENAI_API_KEY":null,"tokens":{"id_token":"x.y.z","access_token":"` + at + `","refresh_token":"rt-1","account_id":"acct-9"},"last_refresh":"2026-12-01T00:00:00Z"}`,
			access: at, refresh: "rt-1", acct: "acct-9"},
		{name: "驼峰三件套", raw: `{"accessToken":"` + at + `","refreshToken":"rt-2"}`, access: at, refresh: "rt-2"},
		{name: "accounts 一项", raw: `{"accounts":[{"credentials":{"refresh_token":"rt-3"}}]}`, refresh: "rt-3"},
		{name: "data.accounts 一项", raw: `{"data":{"accounts":[{"refreshToken":"rt-4"}]}}`, refresh: "rt-4"},
		{name: "单个 access token", raw: at, access: at},
		{name: "单个 refresh token", raw: "rt_abc", refresh: "rt_abc"},
		{name: "单个 PAT", raw: "at-abc123", access: "at-abc123"},
		{name: "auth.json 的 PAT", raw: `{"auth_mode":"pat","personal_access_token":"at-xyz"}`, access: "at-xyz"},
		{name: "PAT 不要附带的 refresh token", raw: `{"accessToken":"at-xyz","refreshToken":"rt-9"}`, access: "at-xyz"},
		{name: "有 OAuth 令牌时不用 PAT", raw: `{"personal_access_token":"at-xyz","tokens":{"refresh_token":"rt-8"}}`, refresh: "rt-8"},
		{name: "导出文件的一项", raw: `{"type":"sub2api-data","proxies":[],"accounts":[{"platform":"openai","type":"oauth","proxy_key":"p1",` +
			`"credentials":{"access_token":"` + at + `","refresh_token":"rt-5","chatgpt_account_id":"acct-5"}}]}`,
			access: at, refresh: "rt-5", acct: "acct-5"},
		{name: "按平台分组的账号文件", raw: `{"version":1,"exportedAt":"2026-12-12T18:00:00+00:00","documents":[{"provider":"openai","accounts":[` +
			`{"authenticationKind":"oauth","label":"x","accountId":"acct-6","credentials":{"schemaVersion":2,"accessToken":"` + at +
			`","refreshToken":"rt-6","idToken":null,"cookies":[{"name":"oai-did","value":"v"}]},"connection":{"transport":"websocket"}}]}]}`,
			access: at, refresh: "rt-6", acct: "acct-6"},
		{name: "账号文件里别的平台", raw: `{"version":1,"documents":[{"provider":"xai","accounts":[{"authenticationKind":"oauth",` +
			`"credentials":{"refreshToken":"rt"}}]}]}`, bad: true},
		{name: "账号文件里的 SIWC", raw: `{"version":1,"documents":[{"provider":"openai","accounts":[{"authenticationKind":"siwc",` +
			`"credentials":{"accessToken":"` + at + `","refreshToken":"rt"}}]}]}`, bad: true},
		{name: "账号文件多个账号", raw: `{"version":1,"documents":[{"provider":"openai","accounts":[{"credentials":{"refreshToken":"a"}}]},` +
			`{"provider":"openai","accounts":[{"credentials":{"refreshToken":"b"}}]}]}`, bad: true},
		{name: "API Key 账号", raw: `{"platform":"openai","type":"apikey","credentials":{"api_key":"sk-x","refresh_token":"rt"}}`, bad: true},
		{name: "别的平台的账号", raw: `{"platform":"anthropic","type":"oauth","credentials":{"refresh_token":"rt"}}`, bad: true},
		{name: "accounts 多项", raw: `{"accounts":[{"refresh_token":"a"},{"refresh_token":"b"}]}`, bad: true},
		{name: "没有令牌", raw: `{"OPENAI_API_KEY":"sk-x"}`, bad: true},
		{name: "带空白的文本", raw: "not a token", bad: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseImport(c.raw)
			if c.bad {
				if !errors.Is(err, upstream.ErrInvalidCredential) {
					t.Fatalf("应拒绝：%v %+v", err, got)
				}
				return
			}
			if err != nil || got.access != c.access || got.refresh != c.refresh || got.accountID != c.acct {
				t.Fatalf("got %+v err %v", got, err)
			}
		})
	}
}

// 只有 refresh token 时导入先换一份令牌；身份、套餐、目录（mini 排最前）、额度窗口都从上游认出，凭据存的是轮换后的。
func TestImportWithRefreshToken(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeBackend{rt: "rt-old"}
	f.newAccess = accessToken(t, now.Add(10*24*time.Hour), "plus")
	a, hc := newTestAdapter(t, f, now)
	imp, err := a.Import(context.Background(), hc, `{"refresh_token":"rt-old"}`, "")
	if err != nil {
		t.Fatal(err)
	}
	if imp.Identity != "acct-1/user-1" || imp.Hint != "a***@example.com" || f.refreshes != 1 {
		t.Fatalf("身份不对：%+v refreshes=%d", imp, f.refreshes)
	}
	c, err := parseCredential(imp.Credential)
	if err != nil || c.RefreshToken != "rt-new" || c.AccessToken != f.newAccess || c.InstallationID == "" || c.AccountID != "acct-1" {
		t.Fatalf("凭据不对：%+v %v", c, err)
	}
	s := imp.Snapshot
	if s.Email != "alice@example.com" || s.Plan != "Pro 200" || s.Tier != "pro200" {
		t.Fatalf("快照不对（额度接口的套餐优先）：%+v", s)
	}
	if len(s.Models) != 3 || s.Models[0].ID != "gpt-5.5-codex-mini" || s.Models[1].ID != "gpt-5.5" || s.Models[1].MaxInputTokens != 272000 ||
		strings.Join(s.Models[1].Efforts, ",") != "low,medium,high,xhigh" || s.Models[0].Efforts != nil ||
		!s.Models[1].Accepts("audio") || s.Models[0].Inputs != nil {
		t.Fatalf("目录不对：%+v", s.Models)
	}
	if n := gjson.GetBytes(s.Models[0].Native, "display_name").String(); n != "GPT-5.5-Codex-Mini" ||
		gjson.GetBytes(s.Models[1].Native, "supported_reasoning_levels.0.description").String() != "x" {
		t.Fatalf("模型应带上目录里的原样对象：%s", s.Models[1].Native)
	}
	if s.ModelsTag != `W/"m1"` {
		t.Fatalf("目录的版本标记应取 ETag：%q", s.ModelsTag)
	}
	if len(s.Quota) != 3 {
		t.Fatalf("额度窗口应有 3 个（未知模型的跳过）：%+v", s.Quota)
	}
	five, week, spark := s.Quota[0], s.Quota[1], s.Quota[2]
	if five.Name != "5 小时" || five.Remaining != 0.75 || !five.Reset.Equal(time.Unix(1900000000, 0)) || five.Period != 5*time.Hour {
		t.Fatalf("5 小时窗口不对：%+v", five)
	}
	if week.Name != "每周" || week.Remaining != 0.4 || !week.Reset.Equal(now.Add(time.Hour)) {
		t.Fatalf("每周窗口不对：%+v", week)
	}
	if spark.Remaining != 0 || len(spark.Models) != 1 || spark.Models[0] != "gpt-5.3-codex-spark" {
		t.Fatalf("单独计额度的模型窗口不对：%+v", spark)
	}
	if got := f.lastHeader.Get("Chatgpt-Account-Id"); got != "acct-1" {
		t.Fatalf("没带账号头：%v", f.lastHeader)
	}
}

func TestImportRejectsExpiredAccessOnly(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	a, hc := newTestAdapter(t, &fakeBackend{}, now)
	_, err := a.Import(context.Background(), hc, accessToken(t, now.Add(-time.Hour), "plus"), "")
	if !errors.Is(err, upstream.ErrInvalidCredential) {
		t.Fatalf("过期又不能续期的 access token 应拒绝：%v", err)
	}
}

// 令牌还早不刷新；force 时刷新并轮换；refresh token 被重复使用是凭据失效；没有 refresh token 时 force 也是凭据失效。
func TestTokenRefresh(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeBackend{rt: "rt-1"}
	f.newAccess = accessToken(t, now.Add(10*24*time.Hour), "plus")
	a, hc := newTestAdapter(t, f, now)
	fresh := &credential{AccessToken: accessToken(t, now.Add(25*time.Hour), "plus"), RefreshToken: "rt-1", AccountID: "acct-1", InstallationID: "inst"}
	acc := upstream.Account{ID: 1, Credential: fresh.encode()}

	tok, err := a.Token(context.Background(), hc, acc, false)
	if err != nil || tok.Access != fresh.AccessToken || tok.Credential != "" || f.refreshes != 0 || !tok.RenewAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("令牌还早，不该刷新：%+v %v refreshes=%d", tok, err, f.refreshes)
	}
	tok, err = a.Token(context.Background(), hc, acc, true)
	if err != nil || tok.Access != f.newAccess || f.refreshes != 1 {
		t.Fatalf("force 应刷新：%+v %v", tok, err)
	}
	c, _ := parseCredential(tok.Credential)
	if c.RefreshToken != "rt-new" || c.InstallationID != "inst" || c.RefreshedAt != now.UnixMilli() {
		t.Fatalf("新凭据应轮换 refresh token、保留安装身份：%+v", c)
	}
	// 用旧的 refresh token 再刷：上游说已用过，凭据失效，错误里不带 refresh token。
	_, err = a.Token(context.Background(), hc, acc, true)
	var uf *upstream.Failure
	if !errors.As(err, &uf) || uf.Kind != upstream.KindUnauthorized || uf.Reason != "refresh_token_reused" || strings.Contains(uf.Raw, "rt-1") {
		t.Fatalf("旧 refresh token 应判凭据失效：%v", err)
	}

	expiring := &credential{AccessToken: accessToken(t, now.Add(time.Minute), "plus"), AccountID: "acct-1"}
	tok, err = a.Token(context.Background(), hc, upstream.Account{Credential: expiring.encode()}, false)
	if err != nil || tok.Access != expiring.AccessToken {
		t.Fatalf("没有 refresh token 时快过期的令牌照用：%+v %v", tok, err)
	}
	_, err = a.Token(context.Background(), hc, upstream.Account{Credential: expiring.encode()}, true)
	if !errors.As(err, &uf) || uf.Kind != upstream.KindUnauthorized {
		t.Fatalf("没有 refresh token 时 force 是凭据失效：%v", err)
	}

	f.refreshErr = "server_error"
	f.rt = "rt-x"
	_, err = a.Token(context.Background(), hc, upstream.Account{Credential: (&credential{RefreshToken: "rt-x", AccountID: "a"}).encode()}, true)
	if !errors.As(err, &uf) || uf.Kind != upstream.KindServerError {
		t.Fatalf("其它刷新失败稍后再试，不停用：%v", err)
	}
}

// 到期前一天续期：成功时轮换，下次续期按新令牌算；失败时原来的令牌照用并说明原因，refresh token 作废的到快过期才再试，
// 临时故障过一小时再试；账号被停用、或令牌马上过期时直接报错。令牌有效期不到一天时，刚刷新过的不再提前刷新。
func TestTokenRenewsEarly(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	token := func(f *fakeBackend, left time.Duration, refreshedAt time.Time) (upstream.Token, string, error) {
		t.Helper()
		f.rt = "rt-1"
		a, hc := newTestAdapter(t, f, now)
		c := &credential{AccessToken: accessToken(t, now.Add(left), "plus"), RefreshToken: "rt-1", AccountID: "acct-1"}
		if !refreshedAt.IsZero() {
			c.RefreshedAt = refreshedAt.UnixMilli()
		}
		tok, err := a.Token(context.Background(), hc, upstream.Account{Credential: c.encode()}, false)
		return tok, c.AccessToken, err
	}

	f := &fakeBackend{newAccess: accessToken(t, now.Add(10*24*time.Hour), "plus")}
	tok, _, err := token(f, 23*time.Hour, now.Add(-9*24*time.Hour))
	if err != nil || f.refreshes != 1 || tok.Access != f.newAccess || tok.Credential == "" || tok.RenewErr != nil || !tok.RenewAt.Equal(now.Add(9*24*time.Hour)) {
		t.Fatalf("到期前一天应续期：%+v %v refreshes=%d", tok, err, f.refreshes)
	}

	for code, retry := range map[string]time.Time{
		"refresh_token_invalidated": now.Add(23*time.Hour - refreshMargin),
		"server_error":              now.Add(refreshRetry),
	} {
		tok, old, err := token(&fakeBackend{refreshErr: code}, 23*time.Hour, time.Time{})
		if err != nil || tok.Access != old || tok.Credential != "" || tok.RenewErr == nil || !tok.RenewAt.Equal(retry) {
			t.Fatalf("%s：原来的令牌应照用、%v 再试：%+v %v", code, retry, tok, err)
		}
	}
	if tok, _, err := token(&fakeBackend{refreshErr: "server_error"}, 30*time.Minute, time.Time{}); err != nil || !tok.RenewAt.Equal(now.Add(30*time.Minute-refreshMargin)) {
		t.Fatalf("再试不应晚于快过期：%+v %v", tok, err)
	}
	if _, _, err := token(&fakeBackend{refreshErr: "refresh_token_invalidated"}, time.Minute, time.Time{}); err == nil {
		t.Fatal("令牌马上过期、又刷新不了时应报错")
	}
	var uf *upstream.Failure
	if _, _, err := token(&fakeBackend{refreshErr: "invalid_grant", refreshMsg: "Your account has been deactivated"}, 23*time.Hour, time.Time{}); !errors.As(err, &uf) || uf.Kind != upstream.KindTOSViolation {
		t.Fatalf("账号被停用应直接报错：%v", err)
	}

	f = &fakeBackend{}
	tok, old, err := token(f, 50*time.Minute, now.Add(-10*time.Minute))
	if err != nil || f.refreshes != 0 || tok.Access != old || !tok.RenewAt.Equal(now.Add(45*time.Minute)) {
		t.Fatalf("有效期很短的令牌刚刷新过，不应再提前刷新：%+v %v refreshes=%d", tok, err, f.refreshes)
	}
}

// 发请求：改写请求体（流式、补字段、展开字符串 input、去掉不收的字段、搜索工具改名、安装身份），zstd 压缩，带身份头；
// 读回的事件流能取到用量，响应头里的目录版本标记交给通用层。
func TestSend(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeBackend{}
	a, hc := newTestAdapter(t, f, now)
	c := &credential{AccessToken: "at-1", AccountID: "acct-1", InstallationID: "inst-1"}
	body := `{"model":"alias","input":"你好 <b>","max_output_tokens":10,"max_tool_calls":3,"temperature":0.2,"top_p":1,"service_tier":"priority",
		"tools":[{"type":"web_search_preview"}],"stream_options":{"include_usage":true},"client_metadata":{"k":"v"}}`
	call, err := a.Send(context.Background(), hc, upstream.Account{Credential: c.encode()}, "at-live", &upstream.Request{Model: "gpt-5.5", Body: []byte(body)})
	if err != nil || call.Status != http.StatusOK || call.Stream == nil {
		t.Fatalf("send: %+v %v", call, err)
	}
	if _, err := io.ReadAll(call.Stream); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	u := call.Stream.Usage()
	if u == nil || u.InputTokens != 10 || u.CachedTokens != 4 || u.OutputTokens != 7 || u.ReasoningTokens != 3 {
		t.Fatalf("用量不对：%+v", u)
	}
	if call.ModelsTag != `W/"m1"` {
		t.Fatalf("响应头里的目录版本标记：%q", call.ModelsTag)
	}
	if call.Conn.SentAt.IsZero() || call.Conn.Wait < 0 {
		t.Errorf("应记下连接和请求发完的时间：%+v", call.Conn)
	}
	h := f.lastHeader
	for k, want := range map[string]string{"Authorization": "Bearer at-live", "Chatgpt-Account-Id": "acct-1", "Originator": clientOriginator,
		"Version": "", "User-Agent": "codex_exec/" + builtinVersion + " (Debian 12.0.0; x86_64) xterm-256color (codex_exec; " + builtinVersion + ")", "Accept": "text/event-stream", "Content-Encoding": "zstd",
		"X-Codex-Installation-Id": "inst-1", "X-Codex-Routing-Hint": "model=gpt-5.5;tier=priority"} {
		if got := h.Get(k); got != want {
			t.Errorf("请求头 %s = %q，应为 %q", k, got, want)
		}
	}
	b := f.lastBody
	if b["model"] != "gpt-5.5" || b["stream"] != true || b["store"] != false {
		t.Fatalf("请求体基本字段不对：%v", b)
	}
	for _, k := range []string{"max_output_tokens", "max_tool_calls", "temperature", "top_p", "stream_options", "instructions"} {
		if _, ok := b[k]; ok {
			t.Errorf("应去掉 %s：%v", k, b)
		}
	}
	items, _ := b["input"].([]any)
	if len(items) != 1 {
		t.Fatalf("字符串 input 应展开成一条消息：%v", b["input"])
	}
	msg, _ := items[0].(map[string]any)
	parts, _ := msg["content"].([]any)
	part, _ := parts[0].(map[string]any)
	if msg["type"] != "message" || msg["role"] != "user" || part["type"] != "input_text" || part["text"] != "你好 <b>" {
		t.Errorf("字符串 input 应展开成 user 消息：%v", msg)
	}
	if tools, _ := json.Marshal(b["tools"]); string(tools) != `[{"type":"web_search"}]` {
		t.Errorf("搜索工具应改名：%s", tools)
	}
	if meta, _ := b["client_metadata"].(map[string]any); meta["x-codex-installation-id"] != "inst-1" || meta["k"] != "v" ||
		meta["originator"] != clientOriginator {
		t.Errorf("client_metadata 应带安装身份和 originator：%v", meta)
	}
	if !strings.Contains(string(call.Sent), `"input_text"`) || !strings.Contains(string(call.Sent), `你好 <b>`) {
		t.Errorf("Sent 应是未压缩、不转义 HTML 的请求体：%s", call.Sent)
	}
}

func TestPrepareBodyMessages(t *testing.T) {
	raw := `{"input":[{"type":"message","role":"system","content":"rules"},
		{"type":"reasoning","status":"completed","encrypted_content":"enc","content":[{"type":"reasoning_text","text":"x"}],"summary":[]},
		{"type":"reasoning","encrypted_content":"","content":[{"type":"reasoning_text","text":"keep"}]}],
		"instructions":"be brief","store":true,"truncation":"disabled","stop_sequences":[],"n":12345678901234567890}`
	out, err := preparedJSON([]byte(raw), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var b map[string]any
	if err := json.Unmarshal(out, &b); err != nil {
		t.Fatal(err)
	}
	items := b["input"].([]any)
	if items[0].(map[string]any)["role"] != "developer" {
		t.Errorf("system 应改成 developer：%v", items[0])
	}
	r1 := items[1].(map[string]any)
	if _, ok := r1["status"]; ok {
		t.Errorf("reasoning 应去掉 status：%v", r1)
	}
	if _, ok := r1["content"]; ok {
		t.Errorf("带加密内容的 reasoning 应去掉明文：%v", r1)
	}
	if _, ok := items[2].(map[string]any)["content"]; !ok {
		t.Errorf("没有加密内容的 reasoning 保留明文：%v", items[2])
	}
	if b["instructions"] != "be brief" || b["store"] != true {
		t.Errorf("客户端给的 instructions、store 保留：%v", b)
	}
	if _, ok := b["truncation"]; ok {
		t.Errorf("truncation=disabled 应去掉")
	}
	if _, ok := b["stop_sequences"]; ok {
		t.Errorf("空 stop_sequences 应去掉")
	}
	if !strings.Contains(string(out), `"n":12345678901234567890`) {
		t.Errorf("大整数应原样保留：%s", out)
	}
}

func TestClassify(t *testing.T) {
	a := &Adapter{}
	now := time.Unix(1_800_000_000, 0)
	cases := []struct {
		name   string
		status int
		header http.Header
		body   string
		kind   upstream.Kind
		reset  time.Time
	}{
		{"额度用完", 429, nil, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":600}}`,
			upstream.KindQuotaExhausted, now.Add(10 * time.Minute)},
		{"额度用完 resets_at", 429, nil, `{"error":{"type":"usage_limit_reached","resets_at":1800000900}}`, upstream.KindQuotaExhausted, time.Unix(1800000900, 0)},
		{"临时限流", 429, http.Header{"Retry-After": {"30"}}, `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`,
			upstream.KindRateLimit, now.Add(30 * time.Second)},
		{"过载", 503, nil, `{"error":{"type":"server_error","code":"server_is_overloaded","message":"overloaded"}}`, upstream.KindModelCapacity, time.Time{}},
		{"401", 401, nil, `{"detail":"Unauthorized"}`, upstream.KindUnauthorized, time.Time{}},
		{"令牌被撤销", 403, nil, `{"error":{"code":"token_revoked"}}`, upstream.KindUnauthorized, time.Time{}},
		{"封禁", 403, nil, `{"error":{"code":"account_deactivated","message":"Your account has been deactivated"}}`, upstream.KindTOSViolation, time.Time{}},
		{"身份验证", 403, nil, `{"error":{"code":"identity_verification_required"}}`, KindVerification, time.Time{}},
		{"Cloudflare", 403, nil, `<html><title>Just a moment...</title></html>`, KindChallenge, time.Time{}},
		{"模型不可用", 404, nil, `{"error":{"code":"model_not_found","message":"The model does not exist"}}`, KindModelUnsupported, time.Time{}},
		{"参数不支持", 400, nil, `{"error":{"type":"invalid_request_error","code":"unsupported_parameter","message":"Unsupported parameter: foo"}}`,
			upstream.KindClientError, time.Time{}},
		{"网络安全拦截", 400, nil, `{"error":{"type":"invalid_request_error","code":"cyber_policy","message":"flagged"}}`,
			upstream.KindClientError, time.Time{}},
		{"内容拦截不是 400", 403, nil, `{"error":{"code":"bio_policy","message":"flagged"}}`, upstream.KindClientError, time.Time{}},
		{"上下文超长", 400, nil, `{"error":{"code":"context_length_exceeded","message":"too long"}}`, upstream.KindClientError, time.Time{}},
		{"其它 403", 403, nil, `{"error":{"message":"forbidden"}}`, upstream.KindForbidden, time.Time{}},
		{"5xx", 502, nil, `bad gateway`, upstream.KindServerError, time.Time{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := a.Classify(c.status, c.header, []byte(c.body), now)
			if f.Kind != c.kind || !f.ResetAt.Equal(c.reset) {
				t.Fatalf("got kind=%s reset=%v，应为 %s %v（%+v）", f.Kind, f.ResetAt, c.kind, c.reset, f)
			}
			// 内容被拦、上下文超长一律按 400（403 会被当成暂时不可用告诉客户端），错误代码留着。
			if requestRejected(f.Reason) && (f.Status != http.StatusBadRequest || f.Advice != nil) {
				t.Fatalf("内容被拦应是 400、不带建议：%+v", f)
			}
			if (f.Kind == KindModelUnsupported || f.Kind == KindVerification || f.Kind == KindChallenge || f.Kind == upstream.KindModelCapacity) != (f.Advice != nil) {
				t.Fatalf("特有分类和过载才带建议：%+v", f)
			}
		})
	}
}

func TestClassifyEvent(t *testing.T) {
	a := &Adapter{}
	for _, c := range []struct {
		data   string
		kind   upstream.Kind
		status int
	}{
		{`{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded","message":"slow down"}}}`, upstream.KindRateLimit, 429},
		{`{"type":"response.failed","response":{"error":{"code":"usage_limit_reached","message":"limit"}}}`, upstream.KindQuotaExhausted, 429},
		{`{"type":"error","error":{"type":"invalid_request_error","code":"invalid_prompt","message":"bad"}}`, upstream.KindClientError, 400},
		{`{"type":"error","code":"server_is_overloaded","message":"busy"}`, upstream.KindModelCapacity, 503},
		{`{"type":"response.failed","response":{"error":{"code":"server_error","message":"oops"}}}`, upstream.KindServerError, 502},
		// 内容被拦、上下文超长：没带错误类型和状态码，或状态码不是 400，都是请求本身的问题、按 400。
		{`{"type":"response.failed","response":{"error":{"code":"cyber_policy","message":"flagged"}}}`, upstream.KindClientError, 400},
		{`{"type":"error","status":403,"error":{"code":"misalignment_policy_violation","message":"flagged"}}`, upstream.KindClientError, 400},
		{`{"type":"response.failed","response":{"error":{"code":"context_length_exceeded","message":"too long"}}}`, upstream.KindClientError, 400},
		{`{"type":"error","error":{"code":"content_policy_violation","message":"flagged"}}`, upstream.KindClientError, 400},
	} {
		f := a.classifyEvent([]byte(c.data))
		if f.Kind != c.kind || f.Status != c.status {
			t.Errorf("%s: got %s %d", c.data, f.Kind, f.Status)
		}
	}
}

func TestPlan(t *testing.T) {
	for plan, want := range map[string][2]string{
		"free": {"Free", upstream.TierFree}, "go": {"Go", "go"}, "plus": {"Plus", "plus"}, "team": {"Business", "business"},
		"self_serve_business_usage_based": {"Business", "business"}, "self_serve_business_prolite": {"Business Premium", "business_premium"},
		"pro": {"Pro 200", "pro200"}, " ProLite ": {"Pro 100", "pro100"}, "promax": {"Pro 500", "pro500"},
		"enterprise": {"Enterprise", "enterprise"}, "business": {"Enterprise", "enterprise"}, "hc_consumption": {"Enterprise", "enterprise"},
		"enterprise_cbp_automation": {"Enterprise (Automation)", "enterprise_automation"}, "education": {"Edu", "edu"},
		"sci_plus": {"Academic Researchers Plus", "academic_plus"}, "": {"", ""}, "mystery": {"mystery", ""},
	} {
		name, id := planOf(plan)
		if got := [2]string{name, id}; got != want {
			t.Errorf("%q: got %v want %v", plan, got, want)
		}
	}
	// 套餐 ID 不重复，每个上游代码只归到一个套餐，免费套餐的 ID 是通用层认的 TierFree。
	ids, codes := map[string]bool{}, map[string]bool{}
	for _, p := range (&Adapter{}).Plans() {
		if ids[p.ID] || p.Name == "" || p.Group == "" || p.Concurrency < 1 || p.Concurrency > 64 {
			t.Errorf("套餐不对：%+v", p)
		}
		ids[p.ID] = true
		for _, c := range p.Codes {
			if codes[c] {
				t.Errorf("代码 %s 归到了两个套餐", c)
			}
			codes[c] = true
		}
	}
	if _, id := planOf("free"); id != upstream.TierFree {
		t.Errorf("免费套餐的 ID 应为 %s：%s", upstream.TierFree, id)
	}
}

// 登录添加：授权链接套在桌面版登录页里，带 PKCE challenge、state、回调地址和由安装身份算出的稳定 ID；换令牌用表单，
// 结果交给 Import 后沿用授权页的安装身份。授权码不对时是请求本身的问题，说明里带上游的原因。
func TestOAuthLogin(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeBackend{authCode: "code-1", authVerifier: "verifier-1"}
	f.newAccess = accessToken(t, now.Add(10*24*time.Hour), "plus")
	a, hc := newTestAdapter(t, f, now)
	ctx := context.Background()

	link, session, err := a.AuthURL("st-1", "verifier-1")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(link)
	if u.Host != "chatgpt.com" || u.Path != "/codex/desktop-auth" || u.Query().Get("no_universal_links") != "1" {
		t.Fatalf("外层登录页不对：%s", link)
	}
	inner, _ := url.Parse(u.Query().Get("authorize_url"))
	q := inner.Query()
	sum := sha256.Sum256([]byte("verifier-1"))
	stable, err := surfaceStableID(session)
	if err != nil || len(stable) != 36 || stable[14] != '4' {
		t.Fatalf("稳定 ID 不对：%q %v", stable, err)
	}
	for k, want := range map[string]string{"response_type": "code", "client_id": oauthClientID, "redirect_uri": redirectURI,
		"state": "st-1", "code_challenge": base64.RawURLEncoding.EncodeToString(sum[:]), "code_challenge_method": "S256",
		"scope": authScope, "originator": loginOriginator, "source_surface_stable_id": stable, "codex_origin_stable_id": stable} {
		if q.Get(k) != want {
			t.Errorf("授权参数 %s = %q，应是 %q", k, q.Get(k), want)
		}
	}
	if inner.Host != "auth.openai.com" || inner.Path != "/oauth/authorize" {
		t.Fatalf("授权地址不对：%s", inner)
	}

	cred, err := a.Exchange(ctx, hc, "code-1", "verifier-1", session, "")
	if err != nil {
		t.Fatal(err)
	}
	if f.lastForm.Get("grant_type") != "authorization_code" || f.lastForm.Get("redirect_uri") != redirectURI || f.lastForm.Get("client_id") != oauthClientID {
		t.Fatalf("换令牌的表单不对：%v", f.lastForm)
	}
	imp, err := a.Import(ctx, hc, cred, "")
	if err != nil {
		t.Fatal(err)
	}
	c, err := parseCredential(imp.Credential)
	if err != nil || c.InstallationID != session || c.RefreshToken != "rt-login" || imp.Identity != "acct-1/user-1" || f.refreshes != 0 {
		t.Fatalf("登录得到的凭据不对：%+v %v refreshes=%d", c, err, f.refreshes)
	}

	_, err = a.Exchange(ctx, hc, "code-x", "verifier-1", session, "")
	var fail *upstream.Failure
	if !errors.As(err, &fail) || fail.Kind != upstream.KindClientError || !strings.Contains(fail.Message, "invalid_grant") {
		t.Fatalf("授权码不对应是请求本身的问题：%v", err)
	}
}

// 重新授权：导入的请求用目标账号自己的画像（和出口的 TLS 指纹一致），不用全局默认。
func TestReauthorizeUsesAccountProfile(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeBackend{authCode: "code-1", authVerifier: "verifier-1"}
	f.newAccess = accessToken(t, now.Add(10*24*time.Hour), "plus")
	a, hc := newTestAdapter(t, f, now)
	ctx := context.Background()
	_, session, err := a.AuthURL("st-1", "verifier-1")
	if err != nil {
		t.Fatal(err)
	}
	settings, err := a.SetAccountProfile("", "windows-cli")
	if err != nil {
		t.Fatal(err)
	}
	cred, err := a.Exchange(ctx, hc, "code-1", "verifier-1", session, settings)
	if err != nil {
		t.Fatal(err)
	}
	// 换令牌请求不带客户端身份头（实抓），画像只决定出口的 TLS 指纹。测试的客户端不经出口，UA 是 net/http 补的。
	if strings.HasPrefix(f.tokenUA, "codex") || f.tokenHeader.Get("Originator") != "" {
		t.Fatalf("换令牌不应带客户端身份头：%v", f.tokenHeader)
	}
	if _, err := a.Import(ctx, hc, cred, settings); err != nil {
		t.Fatal(err)
	}
	if ua := f.lastHeader.Get("User-Agent"); !strings.Contains(ua, "(Windows 10.0.22631; x86_64)") {
		t.Fatalf("导入时的 UA 应是目标账号的 Windows 画像：%q", ua)
	}
}

// PAT：导入时向认证服务查身份（不从令牌里认），凭据不带 refresh token；失效时不能续期，说明要换新的。被拒的 PAT 不导入。
func TestImportPAT(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeBackend{}
	a, hc := newTestAdapter(t, f, now)
	ctx := context.Background()
	imp, err := a.Import(ctx, hc, "at-good", "")
	if err != nil {
		t.Fatal(err)
	}
	c, err := parseCredential(imp.Credential)
	if err != nil || imp.Identity != "acct-2/user-2" || c.Email != "pat@example.com" || c.RefreshToken != "" || c.AccessToken != "at-good" {
		t.Fatalf("PAT 导入不对：%+v %+v %v", imp, c, err)
	}
	if got := f.lastHeader.Get("Chatgpt-Account-Id"); got != "acct-2" {
		t.Fatalf("取快照没带 whoami 给的账号 ID：%q", got)
	}
	// 查身份的请求头照实抓：accept 是 */*、声明接受 zstd 和 gzip，UA 不带末尾的 (originator; 版本)，不带账号头。
	if h := f.whoamiHeader; h.Get("Accept") != "*/*" || h.Get("Accept-Encoding") != "zstd,gzip" ||
		strings.HasSuffix(h.Get("User-Agent"), ")") || h.Get("Chatgpt-Account-Id") != "" {
		t.Fatalf("查 PAT 身份的请求头不对：%v", h)
	}
	tok, err := a.Token(ctx, hc, upstream.Account{Credential: imp.Credential}, false)
	if err != nil || tok.Access != "at-good" || !tok.Expires.IsZero() {
		t.Fatalf("PAT 应直接可用：%+v %v", tok, err)
	}
	_, err = a.Token(ctx, hc, upstream.Account{Credential: imp.Credential}, true)
	var fail *upstream.Failure
	if !errors.As(err, &fail) || fail.Kind != upstream.KindUnauthorized || !strings.Contains(fail.Message, "PAT") {
		t.Fatalf("PAT 失效应是凭据失效：%v", err)
	}
	_, err = a.Import(ctx, hc, "at-bad", "")
	if !errors.As(err, &fail) || fail.Kind != upstream.KindUnauthorized {
		t.Fatalf("被拒的 PAT 应不导入：%v", err)
	}
}

// 过载、503 server_error 同号退避重试（上游不让再试时跳过）；轮次限流冷却这个账号的这个模型、不换号。
func TestClassifyAdvice(t *testing.T) {
	a := &Adapter{}
	now := time.Unix(1_800_000_000, 0)
	noMore := http.Header{"X-Retry-Metadata": {"NO_MORE_RETRY"}}
	cases := []struct {
		name     string
		status   int
		header   http.Header
		body     string
		backoff  *upstream.Backoff
		retry    bool
		cooldown time.Duration
		none     bool
	}{
		{"过载", 503, nil, `{"error":{"code":"server_is_overloaded","message":"busy"}}`, &overloadBackoff, true, 0, false},
		{"模型容量不足", 429, nil, `{"error":{"type":"server_error","message":"Selected model is at capacity. Please try a different model."}}`, &overloadBackoff, true, 0, false},
		{"过载不让再试", 503, noMore, `{"error":{"code":"slow_down"}}`, nil, true, 0, false},
		{"503 server_error", 503, nil, `{"error":{"type":"server_error","code":"server_error","message":"oops"}}`, &serverErrorBackoff, false, 0, false},
		{"503 server_error 不让再试", 503, http.Header{}, `{"error":{"code":"server_error","headers":{"x-retry-metadata":"NO_MORE_RETRY"}}}`, nil, false, 0, false},
		{"500 server_error", 500, nil, `{"error":{"code":"server_error"}}`, nil, false, 0, true},
		{"503 没有错误代码", 503, nil, `{"error":{"type":"server_error","message":"oops"}}`, nil, false, 0, true},
		{"轮次限流", 429, http.Header{"Retry-After": {"34"}}, `{"error":{"type":"rate_limit_error","code":"turn_rate_limit_exceeded","message":"Codex is at capacity, please try again later"}}`, nil, false, 34 * time.Second, false},
		{"轮次限流没给时间", 429, nil, `{"error":{"code":"turn_rate_limit_exceeded"}}`, nil, false, time.Minute, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := a.Classify(c.status, c.header, []byte(c.body), now)
			if c.none {
				if f.Advice != nil {
					t.Fatalf("不应带建议：%+v", f.Advice)
				}
				return
			}
			ad := f.Advice
			if ad == nil || ad.Backoff != c.backoff || ad.Retry != c.retry || ad.Cooldown != c.cooldown || ad.Disable != "" {
				t.Fatalf("建议 = %+v（%+v）", ad, f)
			}
		})
	}
	if f := a.Classify(429, nil, []byte(`{"error":{"code":"turn_rate_limit_exceeded"}}`), now); f.Kind != upstream.KindRateLimit {
		t.Fatalf("轮次限流应归为限流：%s", f.Kind)
	}
	f := a.classifyEvent([]byte(`{"type":"response.failed","response":{"error":{"code":"turn_rate_limit_exceeded","message":"Codex is at capacity","headers":{"retry-after":"5"}}}}`))
	if f.Kind != upstream.KindRateLimit || f.Status != 429 || f.Advice == nil || f.Advice.Retry || f.ResetAt.IsZero() ||
		f.Advice.Cooldown <= 4*time.Second || f.Advice.Cooldown > 5*time.Second {
		t.Fatalf("流里的轮次限流：%+v %+v", f, f.Advice)
	}
}

// 订阅到期时间：RFC 3339 文本（带不带小数、时区）、Unix 秒、毫秒（数字或数字文本）都认；空、null、认不出的为零值。
func TestClaimTime(t *testing.T) {
	want := time.Date(2026, 12, 14, 3, 54, 50, 0, time.UTC)
	for raw, exp := range map[string]time.Time{
		`"2026-12-14T03:54:50+00:00"`:        want,
		`"2026-12-14T11:54:50.000000+08:00"`: want,
		`"2026-12-14T03:54:50Z"`:             want,
		`"2026-12-14T03:54:50"`:              want,
		`1797220490`:                         want,
		`"1797220490"`:                       want,
		`1797220490000`:                      want,
		`1797220490.5`:                       want.Add(500 * time.Millisecond),
		`""`:                                 {},
		`null`:                               {},
		`"soon"`:                             {},
		`0`:                                  {},
		``:                                   {},
	} {
		if got := claimTime(json.RawMessage(raw)); !got.Equal(exp) {
			t.Errorf("%s: got %v want %v", raw, got, exp)
		}
	}
}

// 快照带上 id token 里的订阅到期时间（实测的写法）；没有这个声明时为零值。
func TestPlanExpiresClaim(t *testing.T) {
	until := time.Date(2026, 12, 14, 3, 54, 50, 0, time.UTC)
	id := makeJWT(t, map[string]any{"https://api.openai.com/auth": map[string]any{
		"chatgpt_account_id": "acct-1", "chatgpt_plan_type": "plus", "chatgpt_subscription_active_until": "2026-12-14T03:54:50+00:00"}})
	c := &credential{AccessToken: accessToken(t, until, "plus"), IDToken: id, PlanType: "plus"}
	snap, err := (&Adapter{}).snapshot(context.Background(), nil, c, defaultProfile(), 0)
	if err != nil || !snap.PlanExpires.Equal(until) || snap.Tier != "plus" {
		t.Fatalf("snapshot: %+v %v", snap, err)
	}
	c.IDToken = ""
	if got := c.planExpires(); !got.IsZero() {
		t.Fatalf("no claim: %v", got)
	}
}

// 账号目录声明了 cyber 的 standard 时，正式请求没带 access_programs 的补上（同官方 CLI）；客户端带了的照旧，预热、
// 目录没声明或没有目录对象的不补。
func TestPrepareBodyAccessPrograms(t *testing.T) {
	declared := json.RawMessage(`{"slug":"m","available_access_programs":{"cyber":["standard"],"daybreak_availability":"enrollment_required"}}`)
	for name, tc := range map[string]struct {
		body   string
		native json.RawMessage
		want   string
	}{
		"declared":   {`{"input":"hi"}`, declared, `{"cyber":"standard"}`},
		"explicit":   {`{"input":"hi","access_programs":{"cyber":"daybreak"}}`, declared, `{"cyber":"daybreak"}`},
		"prewarm":    {`{"input":[],"generate":false}`, declared, ``},
		"undeclared": {`{"input":"hi"}`, json.RawMessage(`{"slug":"m","available_access_programs":{"cyber":["daybreak"]}}`), ``},
		"no native":  {`{"input":"hi"}`, nil, ``},
	} {
		out, err := preparedJSON([]byte(tc.body), tc.native, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := gjson.GetBytes(out, "access_programs").Raw; got != tc.want {
			t.Errorf("%s: access_programs = %s，应为 %s", name, got, tc.want)
		}
	}
}

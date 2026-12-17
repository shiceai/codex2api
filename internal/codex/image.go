package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 生图、改图：官方 CLI 的生图工具（image_gen）直连 ChatGPT 后端时发 POST /codex/images/generations、/codex/images/edits，
// 请求体是 OpenAI Images 的 JSON（改图多 images: [{"image_url":"data:…"}]），紧凑、不压缩，响应是 Images 的 JSON
// （实抓 0.177.3，2026-12-14，离线假应答；真实上游的响应和用量未实抓核对）。

const (
	imageGenerationsPath = "/codex/images/generations"
	imageEditsPath       = "/codex/images/edits"
)

// httpImageHeaderOrder 是生图、改图请求的请求头顺序（全小写，实抓 0.177.3）。version 照生成请求的规则：开着 WebSocket
// 时带、排第一（实抓都开着），关了不带（未实抓核对）。Cookie 和生成请求是同一份。
var httpImageHeaderOrder = []string{
	"version", "x-codex-image-turn-id", "x-codex-turn-metadata", "authorization", "chatgpt-account-id", "content-type",
	"originator", "user-agent", "accept", "accept-encoding", "cookie",
}

// CanImage 报告这个套餐能不能生图：Free 不能（官方 CLI 对 Free 账号不提供生图工具），其余（含不知道的）能。
func (a *Adapter) CanImage(plan string) bool {
	free, _ := planOf("free")
	return plan != free
}

// ImageModel 返回没填模型时用的生图模型：官方 CLI 的生图工具发的模型（实抓 0.177.1）。
func (a *Adapter) ImageModel() string { return "gpt-image-2" }

// SendImage 发生图（upstream.OpImageGeneration）或改图请求：请求体换上 req.Model、整理成紧凑 JSON，请求头是客户端身份、
// 令牌和账号，客户端的 Codex 协议头（x-codex-image-turn-id、x-codex-turn-metadata，按账号映射，见 forwardHeaders），
// 账号的 Cookie。拿到响应就返回，Body 是响应体（已解压）。
func (a *Adapter) SendImage(ctx context.Context, hc *http.Client, acc upstream.Account, token string, req *upstream.Request) (*upstream.Call, error) {
	c, err := parseCredential(acc.Credential)
	if err != nil {
		return nil, err
	}
	c.AccessToken = token
	sent, err := imageBody(req.Body, req.Model)
	if err != nil {
		return nil, err
	}
	path := imageGenerationsPath
	if req.Op == upstream.OpImageEdit {
		path = imageEditsPath
	}
	h := http.Header{}
	p := a.profileFor(acc)
	a.modelHeaders(h, c, p)
	h.Set("User-Agent", p.userAgent(a.ClientVersion(), true))
	if !req.WebSocket {
		h.Del("Version")
	}
	a.forwardHeaders(h, req.Header, c.InstallationID, acc.ID, req.StripWorkspaceGit)
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "*/*")
	if ck := a.cookies.header(acc.ID, a.clock()); ck != "" {
		h.Set("Cookie", ck)
	}
	resp, conn, err := a.postOrdered(ctx, hc, req, path, httpImageHeaderOrder, sent, h)
	if err != nil {
		return nil, err
	}
	a.cookies.note(acc.ID, resp.Header, a.clock())
	return &upstream.Call{Status: resp.StatusCode, Proto: resp.Proto, Header: resp.Header, Conn: conn, HeaderAt: time.Now(),
		RequestID: requestID(resp.Header), Body: resp.Body, Sent: sent}, nil
}

// imageBody 整理客户端的 Images 请求体：model 换成要用的模型（没有时补在最后），其余字段的顺序和值不变，去掉空白
// （官方 CLI 发的是紧凑 JSON）。不是 JSON 对象时报错。
func imageBody(body []byte, model string) ([]byte, error) {
	if !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() {
		return nil, errors.New("codex: image request body is not a JSON object")
	}
	m, err := marshalJSON(model)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.WriteByte('{')
	seen := false
	gjson.ParseBytes(body).ForEach(func(k, v gjson.Result) bool {
		if b.Len() > 1 {
			b.WriteByte(',')
		}
		b.WriteString(k.Raw)
		b.WriteByte(':')
		if k.String() == "model" {
			b.Write(m)
			seen = true
		} else if err = json.Compact(&b, []byte(v.Raw)); err != nil {
			return false
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if !seen {
		if b.Len() > 1 {
			b.WriteByte(',')
		}
		b.WriteString(`"model":`)
		b.Write(m)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

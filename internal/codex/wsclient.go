package codex

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 经 WebSocket 连进来的 Codex 客户端发的请求，有几处要按上游的传输方式调整：
//   - 预热（generate 为 false）只能经 WebSocket 发：上游的 HTTP 接口不收 generate（实抓 2026-12-10：400
//     "Unsupported parameter: generate"）。预热只为提前建好连接，走不了 WebSocket 时网关自己回一个空的完成响应。
//   - 客户端在 WebSocket 上把 Responses Lite 写进 client_metadata（ws_request_header_...），改走 HTTP 时还原成请求头，
//     和 CLI 自己走 HTTP 时一样（实抓：HTTP 上是请求头），只在 WebSocket 帧里才有的字段去掉。

// metaLite、metaStartTime 是 client_metadata 里只在 WebSocket 帧上才有的字段。
const (
	metaLite      = "ws_request_header_x_openai_internal_codex_responses_lite"
	metaStartTime = "x-codex-ws-stream-request-start-ms"
)

// prewarmCall 是网关自己回的预热响应：response.created 和用量为 0 的 response.completed，没有输出。
func (a *Adapter) prewarmCall(sent []byte) *upstream.Call {
	var id [12]byte
	_, _ = rand.Read(id[:])
	resp := map[string]any{"id": "resp_" + hex.EncodeToString(id[:]), "object": "response",
		"model":  gjson.GetBytes(sent, "model").String(),
		"status": "in_progress", "output": []any{}}
	var buf bytes.Buffer
	created, _ := marshalJSON(map[string]any{"type": "response.created", "response": resp})
	writeEvent(&buf, "response.created", bytes.TrimSpace(created))
	resp["status"] = "completed"
	resp["usage"] = map[string]any{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}
	completed, _ := marshalJSON(map[string]any{"type": "response.completed", "response": resp})
	writeEvent(&buf, "response.completed", bytes.TrimSpace(completed))
	now := time.Now()
	call := &upstream.Call{Status: http.StatusOK, HeaderAt: now, Sent: sent}
	call.Stream = upstream.NewStream(io.NopCloser(&buf), now, a.classifyEvent)
	call.Body = call.Stream
	return call
}

// httpFrame 把 WebSocket 客户端写在 client_metadata 里的请求头还原到 h（h 里没有时），去掉只在 WebSocket 帧上才有的
// 字段，返回改好的请求体；没有这些字段时原样返回。
func httpFrame(sent []byte, h http.Header) []byte {
	if !bytes.Contains(sent, []byte(metaLite)) && !bytes.Contains(sent, []byte(metaStartTime)) {
		return sent
	}
	var body map[string]any
	if decodeNumbers(sent, &body) != nil {
		return sent
	}
	meta, _ := body["client_metadata"].(map[string]any)
	if meta == nil {
		return sent
	}
	if v, ok := meta[metaLite].(string); ok && v != "" && h.Get(headerLite) == "" {
		h.Set(headerLite, v)
	}
	delete(meta, metaLite)
	delete(meta, metaStartTime)
	out, err := marshalJSON(body)
	if err != nil {
		return sent
	}
	return bytes.TrimSpace(out)
}

// turnStateEvent 是给 WebSocket 客户端的轮次状态：codex.response.metadata 事件（上游在 WebSocket 上这样给，实抓）。
func turnStateEvent(ts string) []byte {
	data, _ := marshalJSON(map[string]any{"type": "codex.response.metadata",
		"headers": map[string]string{strings.ToLower(headerTurnState): ts}})
	var buf bytes.Buffer
	writeEvent(&buf, "codex.response.metadata", bytes.TrimSpace(data))
	return buf.Bytes()
}

// prepend 在事件流前面加上几个事件，Close 关原来的流。
func prepend(head []byte, body io.ReadCloser) io.ReadCloser {
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), body), body}
}

package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// 压缩响应体：只用于大的响应（Codex 模型目录有几百 KB，压缩后约五分之一）。官方 Codex CLI 取目录时带
// Accept-Encoding: zstd,gzip（实抓）。

// zstdResponse 压缩响应体，EncodeAll 可以并发用。
var zstdResponse, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))

// writeCompressedJSON 同 writeJSON，客户端接受时压缩响应体（见 acceptedEncoding），带 Vary: Accept-Encoding。
func writeCompressedJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	body := buf.Bytes()
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Add("Vary", "Accept-Encoding")
	switch enc := acceptedEncoding(r.Header.Values("Accept-Encoding")); {
	case enc == "zstd" && zstdResponse != nil:
		body = zstdResponse.EncodeAll(body, make([]byte, 0, len(body)/4))
		h.Set("Content-Encoding", enc)
	case enc == "gzip":
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		_, _ = zw.Write(body)
		_ = zw.Close()
		body = gz.Bytes()
		h.Set("Content-Encoding", enc)
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// acceptedEncoding 按 Accept-Encoding 选压缩方式：接受 zstd 时用 zstd，否则接受 gzip 时用 gzip，都不接受时为空。
// q=0 表示不接受；* 代表没写出来的编码。
func acceptedEncoding(values []string) string {
	accept := map[string]bool{}
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			name, params, _ := strings.Cut(part, ";")
			name = strings.ToLower(strings.TrimSpace(name))
			if name == "" {
				continue
			}
			q := 1.0
			for _, p := range strings.Split(params, ";") {
				k, val, ok := strings.Cut(p, "=")
				if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
					if f, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err == nil {
						q = f
					}
				}
			}
			accept[name] = q > 0
		}
	}
	for _, enc := range []string{"zstd", "gzip"} {
		if ok, listed := accept[enc]; listed {
			if ok {
				return enc
			}
			continue
		}
		if accept["*"] {
			return enc
		}
	}
	return ""
}

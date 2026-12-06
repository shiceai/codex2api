package server

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// decodeBody 按 Content-Encoding 解压请求体：支持 gzip、deflate（zlib 封装）和 zstd（Codex 等客户端会压缩请求体），
// 没写或 identity 时原样返回。解压后的大小同样受 limit 限制，超过时返回已解压的部分和 errBodyTooLarge。不支持的编码、
// 叠加的编码、多个 Content-Encoding 头、压缩数据损坏时返回错误（不带解压库的细节）。
func decodeBody(encodings []string, body []byte, limit int64) ([]byte, error) {
	if len(encodings) > 1 {
		return nil, errors.New("multiple Content-Encoding headers are not supported")
	}
	enc := ""
	if len(encodings) == 1 {
		enc = strings.ToLower(strings.TrimSpace(encodings[0]))
	}
	var rd io.Reader
	switch enc {
	case "", "identity":
		return body, nil
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, errors.New("invalid gzip body")
		}
		defer gz.Close()
		rd = gz
	case "deflate":
		zr, err := zlib.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, errors.New("invalid deflate body")
		}
		defer zr.Close()
		rd = zr
	case "zstd":
		d, err := zstd.NewReader(bytes.NewReader(body), zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxMemory(uint64(limit)), zstd.WithDecoderMaxWindow(uint64(max(limit, zstd.MinWindowSize))))
		if err != nil {
			return nil, errors.New("invalid zstd body")
		}
		defer d.Close()
		rd = d
	default:
		return nil, fmt.Errorf("unsupported Content-Encoding %q", enc)
	}
	out, err := io.ReadAll(io.LimitReader(rd, limit+1))
	if int64(len(out)) > limit {
		return out[:limit], errBodyTooLarge
	}
	if err != nil {
		return nil, fmt.Errorf("invalid %s body", enc)
	}
	return out, nil
}

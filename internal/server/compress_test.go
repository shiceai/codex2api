package server

import "testing"

// 按 Accept-Encoding 选压缩方式：zstd 优先，其次 gzip；q=0 不接受；* 代表没写出来的编码；都不接受时不压缩。
func TestAcceptedEncoding(t *testing.T) {
	for in, want := range map[string]string{
		"":                     "",
		"zstd,gzip":            "zstd",
		"gzip, deflate, br":    "gzip",
		"GZIP;q=0.5":           "gzip",
		"zstd;q=0, gzip":       "gzip",
		"zstd;q=0,gzip;q=0":    "",
		"identity":             "",
		"*":                    "zstd",
		"zstd;q=0, *":          "gzip",
		"br, *;q=0":            "",
		"gzip ; q = 1 , zstd;": "zstd",
	} {
		var values []string
		if in != "" {
			values = []string{in}
		}
		if got := acceptedEncoding(values); got != want {
			t.Errorf("Accept-Encoding %q：得到 %q，期望 %q", in, got, want)
		}
	}
}

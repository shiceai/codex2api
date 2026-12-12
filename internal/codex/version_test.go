package codex

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// npmDoc 是 npm latest 文档：各平台包都指向 version。
func npmDoc(name, version string) map[string]any {
	opt := map[string]string{}
	for _, p := range npmPlatforms {
		opt["@openai/codex-"+p] = "npm:@openai/codex@" + version + "-" + p
	}
	return map[string]any{"name": name, "version": version, "optionalDependencies": opt}
}

func TestParseNPMRelease(t *testing.T) {
	enc := func(doc map[string]any) []byte {
		b, _ := json.Marshal(doc)
		return b
	}
	if v, err := parseNPMRelease(enc(npmDoc("@openai/codex", "0.176.0"))); err != nil || v != "0.176.0" {
		t.Fatalf("valid: %q %v", v, err)
	}
	mismatch := npmDoc("@openai/codex", "0.176.0")
	mismatch["optionalDependencies"].(map[string]string)["@openai/codex-linux-x64"] = "npm:@openai/codex@0.175.0-linux-x64"
	missing := npmDoc("@openai/codex", "0.176.0")
	delete(missing["optionalDependencies"].(map[string]string), "@openai/codex-win32-arm64")
	for name, raw := range map[string][]byte{
		"other package":    enc(npmDoc("@openai/codex-sdk", "0.176.0")),
		"prerelease":       enc(npmDoc("@openai/codex", "0.177.0-alpha.1")),
		"build metadata":   enc(npmDoc("@openai/codex", "0.177.0+abc")),
		"leading zero":     enc(npmDoc("@openai/codex", "0.0177.0")),
		"part over 999":    enc(npmDoc("@openai/codex", "0.1000.0")),
		"two parts":        enc(npmDoc("@openai/codex", "1.2")),
		"platform differs": enc(mismatch),
		"platform missing": enc(missing),
		"not json":         []byte("<html>"),
	} {
		if v, err := parseNPMRelease(raw); err == nil {
			t.Errorf("%s: accepted %q", name, v)
		}
	}
}

func TestVersionNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"0.176.0", "0.175.0", true},
		{"0.175.1", "0.175.0", true},
		{"1.0.0", "0.999.999", true},
		{"0.175.0", "0.175.0", false},
		{"0.174.9", "0.175.0", false},
		{"0.180.0-beta", "0.175.0", false},
		{"0.180.0", "bad", true},
	} {
		if got := versionNewer(c.a, c.b); got != c.want {
			t.Errorf("versionNewer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// 查到更新的正式版就换用，请求头跟着变；更旧的、查不到的、跳转的、太大的都保留现在的。
func TestCheckVersion(t *testing.T) {
	var body atomic.Value
	var status atomic.Int32
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s := int(status.Load()); s != http.StatusOK {
			if s == http.StatusFound {
				w.Header().Set("Location", "https://example.com/")
			}
			w.WriteHeader(s)
			return
		}
		_, _ = w.Write(body.Load().([]byte))
	}))
	defer srv.Close()
	serve := func(version string) {
		b, _ := json.Marshal(npmDoc("@openai/codex", version))
		body.Store(b)
	}
	a := &Adapter{registry: srv.URL}
	ctx := context.Background()

	// 比内置的旧：不换。
	serve("0.100.0")
	if note, err := a.CheckVersion(ctx); err != nil || note != "官方最新 0.100.0，请求声明 "+baseClientVersion || a.ClientVersion() != baseClientVersion {
		t.Fatalf("older than base: %q %v %s", note, err, a.ClientVersion())
	}

	serve("0.180.0")
	if note, err := a.CheckVersion(ctx); err != nil || note != "官方最新 0.180.0，请求声明 0.180.0" {
		t.Fatalf("newer: %q %v", note, err)
	}
	h := http.Header{}
	a.modelHeaders(h, &credential{AccessToken: "at", AccountID: "acct"}, a.globalDefaultProfile())
	if h.Get("Version") != "0.180.0" || h.Get("User-Agent") != "codex_exec/0.180.0 (Debian 12.0.0; x86_64) xterm-256color" {
		t.Fatalf("headers: %v", h)
	}

	// 官方的 latest 往回退了：只升不降。
	serve("0.176.0")
	if note, err := a.CheckVersion(ctx); err != nil || note != "官方最新 0.176.0，请求声明 0.180.0" || a.ClientVersion() != "0.180.0" {
		t.Fatalf("downgrade: %q %v %s", note, err, a.ClientVersion())
	}

	for name, s := range map[string]int{"server error": http.StatusBadGateway, "redirect": http.StatusFound} {
		status.Store(int32(s))
		if _, err := a.CheckVersion(ctx); err == nil || a.ClientVersion() != "0.180.0" {
			t.Fatalf("%s: %v %s", name, err, a.ClientVersion())
		}
	}
	status.Store(http.StatusOK)
	body.Store([]byte(`{"name":"@openai/codex","pad":"` + strings.Repeat("x", npmBodyLimit) + `"}`))
	if _, err := a.CheckVersion(ctx); err == nil || !strings.Contains(err.Error(), "over") {
		t.Fatalf("oversize: %v", err)
	}
}

// 启动时恢复落库的版本：只认比现在新的正式版本号。
func TestUseVersion(t *testing.T) {
	a := &Adapter{}
	for _, v := range []string{"", "mock-1", "0.100.0", "0.190.0-alpha"} {
		a.UseVersion(v)
		if a.ClientVersion() != baseClientVersion {
			t.Fatalf("UseVersion(%q): %s", v, a.ClientVersion())
		}
	}
	a.UseVersion("0.180.0")
	a.UseVersion("0.176.0")
	if a.ClientVersion() != "0.180.0" {
		t.Fatalf("restored: %s", a.ClientVersion())
	}
}

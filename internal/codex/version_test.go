package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/codex/clientshape"
)

// npmDoc 是 npm latest 文档：各平台包都指向 version。
func npmDoc(name, version string) map[string]any {
	opt := map[string]string{}
	for _, p := range clientshape.ReleasePlatforms {
		opt["@openai/codex-"+p] = "npm:@openai/codex@" + version + "-" + p
	}
	return map[string]any{"name": name, "version": version, "optionalDependencies": opt}
}

// 内置的核对表里有本程序形态的版本；基准和核对表都是 clientshape 写出的规范写法（流水线逐行比对、改表都靠它）。
func TestBuiltinVersionTable(t *testing.T) {
	if builtinVersion == "" || !builtinTable.Has(builtinVersion, shapeID) {
		t.Fatalf("内置核对表没有形态 %s 的版本", shapeID)
	}
	if got := mustShape(clientShapeRaw).Format(); !bytes.Equal(got, clientShapeRaw) {
		t.Fatalf("client-shape.json 不是规范写法，应为：\n%s", got)
	}
	if got := builtinTable.Format(); !bytes.Equal(got, clientVersionsRaw) {
		t.Fatalf("client-versions.json 不是规范写法，应为：\n%s", got)
	}
}

// nextPatch 返回比 v 高一个修订号的版本。
func nextPatch(t *testing.T, v string) string {
	p, ok := clientshape.ParseVersion(v)
	if !ok {
		t.Fatalf("版本 %q", v)
	}
	return fmt.Sprintf("%d.%d.%d", p[0], p[1], p[2]+1)
}

// 核对表里有形态和本程序一致的更新版本才换用，请求头跟着变；别的形态的、更旧的不换（只升不降）。npm 上的正式版只用来
// 显示和记落后的起点。核对表、npm 查不到时报错，保留现在的版本。
func TestCheckVersion(t *testing.T) {
	var table, npm atomic.Value
	var tableStatus, npmStatus, tableHits atomic.Int32
	tableStatus.Store(http.StatusOK)
	npmStatus.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, status := npm, &npmStatus
		if r.URL.Path == "/table" {
			body, status = table, &tableStatus
			tableHits.Add(1)
		}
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
	serveTable := func(entries ...clientshape.Entry) { table.Store(clientshape.Table{Versions: entries}.Format()) }
	serveNPM := func(version string) {
		b, _ := json.Marshal(npmDoc("@openai/codex", version))
		npm.Store(b)
	}
	now := time.Unix(1_800_000_000, 0)
	a := &Adapter{registry: srv.URL + "/npm", VersionTableURL: srv.URL + "/table", now: func() time.Time { return now }}
	ctx := context.Background()
	base := builtinVersion
	v1 := nextPatch(t, base)
	v2 := nextPatch(t, v1)
	other := "000000000000"

	// 官方出了新版，核对表里它的形态和本程序不同：不换，记下开始落后的时间。
	serveTable(clientshape.Entry{Version: v1, Shape: other}, clientshape.Entry{Version: base, Shape: shapeID})
	serveNPM(v1)
	note, err := a.CheckVersion(ctx)
	if err != nil || note != "官方最新 "+v1+"，请求声明 "+base+"（新版本的请求形态还没核对）" || a.ClientVersion() != base {
		t.Fatalf("other shape: %q %v %s", note, err, a.ClientVersion())
	}
	start := now
	if latest, since := a.VersionLag(); latest != v1 || !since.Equal(start) {
		t.Fatalf("lag: %s %v", latest, since)
	}
	// 官方又出了一版，还是没核对：落后的起点沿用第一次的。
	now = now.Add(time.Hour)
	serveNPM(v2)
	if _, err := a.CheckVersion(ctx); err != nil {
		t.Fatal(err)
	}
	if latest, since := a.VersionLag(); latest != v2 || !since.Equal(start) {
		t.Fatalf("lag kept: %s %v", latest, since)
	}

	// 核对过了：换用，请求头跟着变，不再落后。
	serveTable(clientshape.Entry{Version: v2, Shape: shapeID}, clientshape.Entry{Version: v1, Shape: other})
	if note, err := a.CheckVersion(ctx); err != nil || note != "官方最新 "+v2+"，请求声明 "+v2 || a.ClientVersion() != v2 {
		t.Fatalf("verified: %q %v %s", note, err, a.ClientVersion())
	}
	if _, since := a.VersionLag(); !since.IsZero() {
		t.Fatalf("lag after catching up: %v", since)
	}
	h := http.Header{}
	a.modelHeaders(h, &credential{AccessToken: "at", AccountID: "acct"}, a.globalDefaultProfile())
	if h.Get("Version") != v2 || h.Get("User-Agent") != "codex_exec/"+v2+" (Debian 12.0.0; x86_64) xterm-256color" {
		t.Fatalf("headers: %v", h)
	}

	// 核对表往回退了：只升不降。
	serveTable(clientshape.Entry{Version: base, Shape: shapeID})
	if _, err := a.CheckVersion(ctx); err != nil || a.ClientVersion() != v2 {
		t.Fatalf("downgrade: %v %s", err, a.ClientVersion())
	}

	// 核对表、npm 查不到：报错，保留现在的版本。
	for name, s := range map[string]*atomic.Int32{"table": &tableStatus, "npm": &npmStatus} {
		for _, code := range []int{http.StatusBadGateway, http.StatusFound} {
			s.Store(int32(code))
			if _, err := a.CheckVersion(ctx); err == nil || a.ClientVersion() != v2 {
				t.Fatalf("%s %d: %v %s", name, code, err, a.ClientVersion())
			}
			s.Store(http.StatusOK)
		}
	}
	table.Store([]byte(`{"versions":[{"version":"9.9.9","shape":"not-a-shape"}]}`))
	if _, err := a.CheckVersion(ctx); err == nil || a.ClientVersion() != v2 {
		t.Fatalf("bad table: %v %s", err, a.ClientVersion())
	}
	npm.Store([]byte(`{"name":"@openai/codex","pad":"` + strings.Repeat("x", npmBodyLimit) + `"}`))
	if _, err := a.CheckVersion(ctx); err == nil || !strings.Contains(err.Error(), "over") {
		t.Fatalf("oversize: %v", err)
	}

	// 关了核对表：不拉，只查 npm，声明内置的版本。
	off := &Adapter{registry: srv.URL + "/npm", VersionTableURL: srv.URL + "/table", VersionTableOff: true}
	serveNPM(v2)
	hits := tableHits.Load()
	if note, err := off.CheckVersion(ctx); err != nil || tableHits.Load() != hits || off.ClientVersion() != base ||
		note != "官方最新 "+v2+"，请求声明 "+base+"（新版本的请求形态还没核对）" {
		t.Fatalf("table off: %q %v %s", note, err, off.ClientVersion())
	}
}

// 启动时恢复落库的版本：只认内置核对表里本程序形态的版本（落库的可能出自换了形态之前的程序）。
func TestUseVersion(t *testing.T) {
	a := &Adapter{}
	for _, v := range []string{"", "mock-1", "0.100.0", "0.190.0-alpha", nextPatch(t, builtinVersion)} {
		a.UseVersion(v)
		if a.ClientVersion() != builtinVersion {
			t.Fatalf("UseVersion(%q): %s", v, a.ClientVersion())
		}
	}
}

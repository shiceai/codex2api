package codex

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/shiceai/codex2api/internal/codex/clientshape"
)

// 客户端版本：对上游声明的官方 CLI 版本只用请求形态核对过的。流水线（.github/workflows/client-versions.yml）发现 npm
// 上有新的正式版时，在断网的容器里离线实抓一遍（scripts/clientcheck），和基准（client-shape.json）一致才把这个版本记进
// 核对表（client-versions.json，每条记着核对时的形态摘要）。程序内置一份核对表；通用层每小时调一次 CheckVersion（运维页
// "官方版本检查"），从仓库拉最新的核对表，换用形态摘要和本程序一致的最新版本，只升不降，拉不到时保留现在的。官方改了请求
// 形态时新版本进不了表，声明的版本停在核对过的最后一个，等改了基准和代码的新程序发布后在线升级。生成、模型目录
// （client_version）、令牌刷新等请求的版本和 UA 都跟着它。
//
// 同时查 npm 上的正式版，只用来显示和提示落后（见 VersionLag），不直接换用。

const (
	npmLatestURL = "https://registry.npmjs.org/@openai%2Fcodex/latest"
	// npmBodyLimit 是 latest 文档读取的上限，npmTimeout 是一次查询最多多久。
	npmBodyLimit = 256 << 10
	npmTimeout   = 30 * time.Second
	// DefaultVersionTableURL 是核对表的默认地址：仓库 main 分支上的文件，流水线核对过新版本后提交到这里。
	DefaultVersionTableURL = "https://raw.githubusercontent.com/shiceai/codex2api/main/internal/codex/client-versions.json"
)

// npmClient 查 npm 和核对表：不跟随跳转（只认地址的直接回答），走环境变量里的全局代理。
var npmClient = &http.Client{
	Timeout:       npmTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

var (
	//go:embed client-shape.json
	clientShapeRaw []byte
	//go:embed client-versions.json
	clientVersionsRaw []byte

	// shapeID 是本程序请求形态的摘要（基准的 clientshape.Shape.ID），核对表里只认这个摘要的版本。
	shapeID = mustShape(clientShapeRaw).ID()
	// builtinTable 是内置的核对表，builtinVersion 是其中和本程序形态一致的最新版本（声明的版本不低于它）。
	builtinTable   = mustTable(clientVersionsRaw)
	builtinVersion = mustNewest(builtinTable)
)

func mustShape(raw []byte) clientshape.Shape {
	s, err := clientshape.Parse(raw)
	if err != nil {
		panic("codex: 内置的 client-shape.json 无效：" + err.Error())
	}
	return s
}

func mustTable(raw []byte) clientshape.Table {
	t, err := clientshape.ParseTable(raw)
	if err != nil {
		panic("codex: 内置的 client-versions.json 无效：" + err.Error())
	}
	return t
}

func mustNewest(t clientshape.Table) string {
	v := t.Newest(shapeID)
	if v == "" {
		panic("codex: 内置的 client-versions.json 里没有形态 " + shapeID + " 的版本")
	}
	return v
}

// officialVersion 是最近一次查到的 npm 正式版，和它从什么时候起比声明的版本新（跟上了为零）。
type officialVersion struct {
	version string
	since   time.Time
}

// ClientVersion 是现在对上游声明的客户端版本。
func (a *Adapter) ClientVersion() string {
	if v := a.version.Load(); v != nil {
		return *v
	}
	return builtinVersion
}

// CheckVersion 拉一次核对表，有形态一致的更新版本就换用；再查 npm 上的正式版，用来显示和提示落后。
func (a *Adapter) CheckVersion(ctx context.Context) (string, error) {
	var errs []error
	if !a.VersionTableOff {
		if t, err := a.fetchVersionTable(ctx); err != nil {
			errs = append(errs, err)
		} else if v := t.Newest(shapeID); v != "" {
			if cur, changed := a.useVersion(v); changed {
				slog.InfoContext(ctx, "换用核对过的官方 Codex CLI 版本", "version", cur)
			}
		}
	}
	latest, err := a.fetchLatestVersion(ctx)
	if err != nil {
		errs = append(errs, err)
	} else {
		a.noteOfficial(latest)
	}
	cur := a.ClientVersion()
	note := "请求声明 " + cur
	if latest != "" {
		note = "官方最新 " + latest + "，请求声明 " + cur
		if clientshape.Newer(latest, cur) {
			note += "（新版本的请求形态还没核对）"
		}
	}
	return note, errors.Join(errs...)
}

// UseVersion 换用落了库的版本（启动时）：只认内置核对表里和本程序形态一致、又比现在新的。落库的版本可能出自换了
// 请求形态之前的程序，内置表认不出的不换，等第一次 CheckVersion 拉到最新的核对表。
func (a *Adapter) UseVersion(v string) {
	if builtinTable.Has(v, shapeID) {
		a.useVersion(v)
	}
}

// VersionLag 返回最近查到的官方正式版，和它从什么时候起比声明的版本新（跟上了或还没查到时 since 为零）。
func (a *Adapter) VersionLag() (latest string, since time.Time) {
	if o := a.official.Load(); o != nil {
		return o.version, o.since
	}
	return "", time.Time{}
}

// noteOfficial 记下查到的官方正式版：比声明的版本新时记下开始落后的时间（一直落后就沿用第一次的）。
func (a *Adapter) noteOfficial(latest string) {
	o := &officialVersion{version: latest}
	if clientshape.Newer(latest, a.ClientVersion()) {
		o.since = a.clock()
		if old := a.official.Load(); old != nil && !old.since.IsZero() {
			o.since = old.since
		}
	}
	a.official.Store(o)
}

// useVersion 在 v 比现在声明的新时换用，返回换后声明的版本和是否换了。
func (a *Adapter) useVersion(v string) (string, bool) {
	for {
		old := a.version.Load()
		cur := builtinVersion
		if old != nil {
			cur = *old
		}
		if !clientshape.Newer(v, cur) {
			return cur, false
		}
		if a.version.CompareAndSwap(old, &v) {
			return v, true
		}
	}
}

// fetchVersionTable 拉核对表（VersionTableURL，空用 DefaultVersionTableURL）并校验。
func (a *Adapter) fetchVersionTable(ctx context.Context) (clientshape.Table, error) {
	u := a.VersionTableURL
	if u == "" {
		u = DefaultVersionTableURL
	}
	raw, err := getSmall(ctx, u, clientshape.TableBytes)
	if err != nil {
		return clientshape.Table{}, fmt.Errorf("codex: 核对表：%w", err)
	}
	t, err := clientshape.ParseTable(raw)
	if err != nil {
		return clientshape.Table{}, fmt.Errorf("codex: 核对表：%w", err)
	}
	return t, nil
}

// fetchLatestVersion 取 npm 上 @openai/codex 的 latest，校验后返回版本号。
func (a *Adapter) fetchLatestVersion(ctx context.Context) (string, error) {
	u := npmLatestURL
	if a.registry != "" {
		u = a.registry
	}
	raw, err := getSmall(ctx, u, npmBodyLimit)
	if err != nil {
		return "", fmt.Errorf("codex: npm: %w", err)
	}
	v, err := clientshape.ParseRelease(raw)
	if err != nil {
		return "", fmt.Errorf("codex: npm: %w", err)
	}
	return v, nil
}

// getSmall 取一个不超过 limit 字节的 JSON 文档。
func getSmall(ctx context.Context, u string, limit int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := npmClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > limit {
		return nil, fmt.Errorf("response over %d bytes", limit)
	}
	return raw, nil
}

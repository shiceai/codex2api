package pricing

import (
	"regexp"
	"sort"
)

// 价格来源和官方来源的厂商。
const (
	SourceOfficial = "official"
	SourceManual   = "manual"

	VendorOpenAI = "openai"
)

// Entry 是价格表里的一条价格。
type Entry struct {
	// Model 是价格对应的型号：官方价为官方型号 ID，手动价为号池里的模型名。
	Model  string `json:"model"`
	Source string `json:"source"`
	Vendor string `json:"vendor,omitempty"`
	// Name 是官方价格页上的显示名（有的话）。
	Name      string `json:"name,omitempty"`
	Price     Price  `json:"price"`
	UpdatedAt int64  `json:"updated_at"`
}

// Skip 是官方价格页上读不出价格的型号和原因。
type Skip struct {
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

// aliases 是号池里的模型 ID 与官方型号 ID 不一致、又不能按规则换算的对应（依据：同一个模型在官方价格页上的 ID）。
var aliases = map[string]string{
	"gpt-daybreak-blue-latest": "gpt-5.6-sol",
	"gpt-daybreak-red-latest":  "gpt-5.6-cyber",
}

// snapshotSuffix 是快照型号名末尾的日期（gpt-5.5-2026-04-23 是 gpt-5.5 的快照，价格相同）。
var snapshotSuffix = regexp.MustCompile(`-\d{4}-\d{2}-\d{2}$`)

// Book 是某一时刻的价格表快照，只读，可并发使用。
type Book struct {
	manual   map[string]Entry
	official map[string]Entry
	// webSearch 是官方价附带的联网搜索单价（价格页的工具价，各型号相同），没有时为 0。
	webSearch int64
}

// NewBook 用价格列表构造快照。
func NewBook(entries []Entry) *Book {
	b := &Book{manual: map[string]Entry{}, official: map[string]Entry{}}
	for _, e := range entries {
		if e.Source == SourceManual {
			b.manual[e.Model] = e
			continue
		}
		b.official[e.Model] = e
		if e.Price.WebSearch != nil {
			b.webSearch = max(b.webSearch, *e.Price.WebSearch)
		}
	}
	return b
}

// Candidates 返回查价时依次尝试的名字：模型 ID 本身、去掉快照日期的型号，以及它们在别名表里对应的官方型号。
func Candidates(model string) []string {
	var out []string
	add := func(name string) {
		for _, n := range out {
			if n == name {
				return
			}
		}
		out = append(out, name)
	}
	for _, name := range []string{model, snapshotSuffix.ReplaceAllString(model, "")} {
		add(name)
		if a, ok := aliases[name]; ok {
			add(a)
		}
	}
	return out
}

// Quote 是一次请求查到的价格。
type Quote struct {
	// Model、Source 是价格对应的型号和来源（官方价或手动价）。
	Model  string
	Source string
	// Band 是计价档位，Rates 是这一档的价格。
	Band  string
	Rates Band
	// WebSearch 是每次联网搜索的价格（百万分之一美元），没有时为 0。
	WebSearch int64
	// Image 是图片模型的图片单价（见 Price.Image），这时 Rates 是文字输入的单价；不是图片模型时为 nil。
	Image *Rates
}

// Quote 返回模型（号池里的模型 ID）在请求的服务档位（见 BandOf）下的价格：按 Candidates 的顺序，同一个名字手动价
// 优先于官方价，手动价没设这一档时用官方价；手动价是按别的模型计价时（Price.Ref）换成那个模型的价格，返回的型号和
// 来源是那个模型的。档位认不出、或都没有这一档的价格时返回 false。
func (b *Book) Quote(model, tier string) (Quote, bool) {
	band, ok := BandOf(tier)
	if b == nil || model == "" || !ok {
		return Quote{}, false
	}
	return b.quote(model, band, true)
}

// quote 按 Candidates 的顺序查一个计价档位的价格。follow 为 false 时（已经是在查参照的模型）遇到按别的模型计价的
// 手动价不再往下跟，当作没有价格。
func (b *Book) quote(model, band string, follow bool) (Quote, bool) {
	for _, name := range Candidates(model) {
		if e, ok := b.manual[name]; ok && e.Price.Ref != "" {
			if !follow {
				return Quote{}, false
			}
			return b.quote(e.Price.Ref, band, false)
		}
		for _, set := range []map[string]Entry{b.manual, b.official} {
			e, ok := set[name]
			if !ok {
				continue
			}
			if r := e.Price.Band(band); r != nil {
				// 图片单价只有官方价有：手动价只改档位的单价，图片的部分仍按官方价。
				img := e.Price.Image
				if img == nil {
					img = b.official[name].Price.Image
				}
				return Quote{Model: e.Model, Source: e.Source, Band: band, Rates: *r, WebSearch: b.webSearch, Image: img}, true
			}
		}
	}
	return Quote{}, false
}

// Effective 返回模型现在生效的价格（各档位按 Quote 的规则取手动价或官方价，附带联网搜索价），用来当别的模型的参照：
// 模型自己按别的模型计价、或哪一档都没有价格时返回 false。
func (b *Book) Effective(model string) (Price, bool) {
	if b == nil || model == "" {
		return Price{}, false
	}
	var p Price
	has := false
	for _, band := range Bands {
		if q, ok := b.quote(model, band, false); ok {
			r := q.Rates
			p.setBand(band, &r)
			if band == BandStandard {
				p.Image = q.Image
			}
			has = true
		}
	}
	if !has {
		return Price{}, false
	}
	if b.webSearch > 0 {
		ws := b.webSearch
		p.WebSearch = &ws
	}
	return p, true
}

// Referrers 返回按这个模型计价的模型（手动价的 Ref 是它），按名字排序。
func (b *Book) Referrers(model string) []string {
	if b == nil {
		return nil
	}
	var out []string
	for name, e := range b.manual {
		if e.Price.Ref == model {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// Manual 返回模型名上的手动价（只按名字本身查）。
func (b *Book) Manual(model string) (Entry, bool) {
	if b == nil {
		return Entry{}, false
	}
	e, ok := b.manual[model]
	return e, ok
}

// Official 返回模型的官方价（不看手动价），按 Candidates 的顺序查。
func (b *Book) Official(model string) (Entry, bool) {
	if b == nil {
		return Entry{}, false
	}
	for _, name := range Candidates(model) {
		if e, ok := b.official[name]; ok {
			return e, true
		}
	}
	return Entry{}, false
}

// ImageModels 返回有图片单价的官方型号（官方价格页上的图片模型），按名字排序。
func (b *Book) ImageModels() []string {
	if b == nil {
		return nil
	}
	var out []string
	for name, e := range b.official {
		if e.Price.Image != nil {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// IsImageModel 报告模型是不是官方的图片模型（官方价有图片单价，按 Candidates 查，带日期的快照也算）。
func (b *Book) IsImageModel(model string) bool {
	e, ok := b.Official(model)
	return ok && e.Price.Image != nil
}

// Entries 返回全部价格（手动价在前），管理端列表用。
func (b *Book) Entries() []Entry {
	out := make([]Entry, 0, len(b.manual)+len(b.official))
	for _, e := range b.manual {
		out = append(out, e)
	}
	for _, e := range b.official {
		out = append(out, e)
	}
	return out
}

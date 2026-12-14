// Package pricing 按官方 API 价格估算用量的费用（只显示，不扣费）：从厂商官方价格页同步单价，
// 管理端可手动设价覆盖；用量记录落库前按记录时的价格算好费用，没有价格的记录之后有了价格再补算。
package pricing

import "strings"

// Rates 是一组单价：美元每百万 token，按百万分之一美元存整数（$0.075 存 75000）。
type Rates struct {
	Input  int64 `json:"input"`
	Output int64 `json:"output"`
	// CacheRead 是命中缓存的输入 token 的单价；nil 表示没有单独的价格，按输入价算。
	CacheRead *int64 `json:"cache_read,omitempty"`
	// CacheWrite、CacheWriteLong 是写入缓存（短留存、长留存，OpenAI 是 30 分钟、12 小时）的输入 token 的单价；
	// nil 表示没有单独的价格，按输入价算（官方价格页上写入价为"-"的型号不另收写入费）。
	CacheWrite     *int64 `json:"cache_write,omitempty"`
	CacheWriteLong *int64 `json:"cache_write_long,omitempty"`
}

// cacheRates 返回实际用的缓存读取、短留存写入、长留存写入单价（没有单独价格的按输入价）。
func (r Rates) cacheRates() (read, write, writeLong int64) {
	pick := func(v *int64) int64 {
		if v != nil {
			return *v
		}
		return r.Input
	}
	return pick(r.CacheRead), pick(r.CacheWrite), pick(r.CacheWriteLong)
}

// Long 是长上下文价：输入 token 总数（含命中缓存的部分）超过 Threshold 时，整次请求按这组单价计价。
type Long struct {
	Threshold int64 `json:"threshold"`
	Rates
}

// Band 是一个服务档位的价格：短上下文的单价，可选长上下文价。
type Band struct {
	Rates
	Long *Long `json:"long,omitempty"`
}

// 计价档位（请求的服务档位经 BandOf 换算）。
const (
	BandStandard  = "standard"
	BandFlex      = "flex"
	BandFast      = "fast"
	BandUltrafast = "ultrafast"
)

// Bands 是全部计价档位，管理端按这个顺序显示。
var Bands = []string{BandStandard, BandFlex, BandFast, BandUltrafast}

// BandOf 把请求的服务档位（Responses 的 service_tier）换成计价档位：没写、auto、default、standard 按标准价；
// flex；fast、priority（Fast 原名 Priority）按 Fast；ultrafast。认不出的返回 false，不计价。
func BandOf(tier string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "", "auto", "default", "standard":
		return BandStandard, true
	case "flex":
		return BandFlex, true
	case "fast", "priority":
		return BandFast, true
	case "ultrafast":
		return BandUltrafast, true
	}
	return "", false
}

// Price 是一个模型的价格：各服务档位的单价（没有的档位为 nil，这一档的请求不计价），以及联网搜索的单价。
type Price struct {
	Standard  *Band `json:"standard,omitempty"`
	Flex      *Band `json:"flex,omitempty"`
	Fast      *Band `json:"fast,omitempty"`
	Ultrafast *Band `json:"ultrafast,omitempty"`
	// WebSearch 是每次联网搜索的价格，百万分之一美元（$10 / 千次存 10000）；官方价附带，手动价不设。
	WebSearch *int64 `json:"web_search,omitempty"`
	// Image 是图片模型（输出图片的型号，如 gpt-image-2）输入里图片的部分和输出（全是图片）的单价，官方价格页的 Image 行；
	// 这时各档位是文字输入的单价（Text 行，没有输出价）。只有官方价有，手动价不设。
	Image *Rates `json:"image,omitempty"`
	// Ref 是按哪个模型计价，只用于手动价：设了时不设档位，各档位、长上下文、联网搜索都用那个模型现在生效的价格，
	// 跟着它变；那个模型没有价格、或它自己也按别的模型计价时不计价（只跟一层）。
	Ref string `json:"ref,omitempty"`
}

// Band 返回一个计价档位的价格，没有时为 nil。
func (p Price) Band(band string) *Band {
	switch band {
	case BandStandard:
		return p.Standard
	case BandFlex:
		return p.Flex
	case BandFast:
		return p.Fast
	case BandUltrafast:
		return p.Ultrafast
	}
	return nil
}

// setBand 设置一个计价档位的价格。
func (p *Price) setBand(band string, b *Band) {
	switch band {
	case BandStandard:
		p.Standard = b
	case BandFlex:
		p.Flex = b
	case BandFast:
		p.Fast = b
	case BandUltrafast:
		p.Ultrafast = b
	}
}

// Usage 是一次请求计费用的用量，与用量记录一致。
type Usage struct {
	Prompt int64 // 输入总数，含命中缓存和写入缓存的部分
	Cached int64 // 命中缓存的输入
	// CacheWrite 是写入缓存的输入（含在 Prompt 里，和 Cached 不重叠），CacheWriteLong 是其中按长留存写入的部分。
	CacheWrite     int64
	CacheWriteLong int64
	Output         int64 // 回复，不含思考
	Thoughts       int64 // 思考，按输出价计（官方价格页写明输出价包含思考 token）
	WebSearches    int64 // 联网搜索的次数
	Image          int64 // 输入里图片的部分（含在 Prompt 里，生图、改图）
}

// Applied 是一次请求实际用的单价，以及是否用了长上下文价。
type Applied struct {
	Rates
	Long bool
}

// At 返回提示长度为 prompt 的请求适用的单价。
func (b Band) At(prompt int64) Applied {
	if b.Long != nil && prompt > b.Long.Threshold {
		return Applied{Rates: b.Long.Rates, Long: true}
	}
	return Applied{Rates: b.Rates}
}

// Nanos 按单价算 token 的费用，单位十亿分之一美元，四舍五入。
// token 数 × 百万分之一美元每百万 token = 10⁻¹² 美元，除以 1000 得十亿分之一美元。
func (r Rates) Nanos(u Usage) int64 {
	return (r.units(u) + 500) / 1000
}

// units 是 token 数 × 单价之和（10⁻¹² 美元），Nanos 的未取整值。
func (r Rates) units(u Usage) int64 {
	cached := min(max(u.Cached, 0), u.Prompt)
	write := min(max(u.CacheWrite, 0), u.Prompt-cached)
	long := min(max(u.CacheWriteLong, 0), write)
	readRate, writeRate, longRate := r.cacheRates()
	return (u.Prompt-cached-write)*r.Input + cached*readRate + (write-long)*writeRate + long*longRate +
		(u.Output+u.Thoughts)*r.Output
}

// valid 报告单价是否可用：输入、输出价不为负且不全为 0，缓存价不为负。
func (r Rates) valid() bool {
	nonNegative := func(v *int64) bool { return v == nil || *v >= 0 }
	return r.Input >= 0 && r.Output >= 0 && r.Input+r.Output > 0 &&
		nonNegative(r.CacheRead) && nonNegative(r.CacheWrite) && nonNegative(r.CacheWriteLong)
}

// valid 报告档位价格是否可用：单价可用，长上下文价有的话阈值为正、单价可用。
func (b Band) valid() bool {
	return b.Rates.valid() && (b.Long == nil || b.Long.Threshold > 0 && b.Long.valid())
}

// Valid 报告价格是否可用：按别的模型计价时不设档位和联网搜索价；否则至少有一个档位，各档位可用，联网搜索价不为负。
// Ref 指的模型有没有价格要对着价格表查，不在这里。
func (p Price) Valid() bool {
	if p.Ref != "" {
		return p.Standard == nil && p.Flex == nil && p.Fast == nil && p.Ultrafast == nil && p.WebSearch == nil && p.Image == nil
	}
	if p.Image != nil && !p.Image.valid() {
		return false
	}
	has := false
	for _, name := range Bands {
		if b := p.Band(name); b != nil {
			if !b.valid() {
				return false
			}
			has = true
		}
	}
	return has && (p.WebSearch == nil || *p.WebSearch >= 0)
}

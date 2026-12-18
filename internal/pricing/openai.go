package pricing

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// OpenAI 价格页的 Markdown 版本（官方说明：文档页地址后加 .md）。读文本模型的价格表：
//
//   - "### <档位> pricing data" 下的表（Standard、Flex、Fast、Ultrafast，Ultrafast 有促销价时用促销价，不读原价
//     "list"；Batch 不读，Codex 用不到），列是短上下文的输入、输出、缓存读取、30 分钟写入、12 小时写入，再是长上下文的
//     同样五列；老型号的表只有输入、输出、缓存读取三列。一节里分几个档位时（"### Batch pricing data" 下的
//     "#### Batch"、"#### Flex"），按小标题的档位读；
//   - 专用模型（"### Grouped Pricing Table data"，前面一行是档位名）的表，多一列分类，长短上下文分成
//     "(short context)"、"(long context)" 两行；
//   - 工具价格表里的联网搜索（"$10.00 / 1k calls"）；
//   - 长上下文的阈值（"use **Short** for requests with up to 272,000 input tokens"，之前是 "Use **Short** for up to
//     272,000 input tokens"，更早是 "Short context: ≤272K input tokens"）；
//   - 图片模型（标准档的 "### Grouped Pricing Table data"，列是型号、模态、输入、输出、缓存读取，每个型号分 Image、
//     Text 两行）：只读输出图片的型号（Image 行有输出价，没有 Audio 行；实时语音模型的同类表有 Audio 行、Image 行
//     没有输出价），Text 行是标准档、Image 行是图片单价（Price.Image）。
//
// 别的表（音频、转写、微调）列不同，不读。
const openaiPricingURL = "https://developers.openai.com/api/docs/pricing.md"

var (
	openaiHeading    = regexp.MustCompile(`^### (Standard|Batch|Flex|Fast|Ultrafast)( promotion| list)? pricing data$`)
	openaiSubBand    = regexp.MustCompile(`^#### (Standard|Batch|Flex|Fast|Ultrafast)$`)
	openaiTag        = regexp.MustCompile(`<[^>]*>`)
	openaiLink       = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	openaiModel      = regexp.MustCompile(`^([a-z0-9][a-z0-9._-]*)(?: \((.+)\))?$`)
	openaiPrice      = regexp.MustCompile(`^\$([0-9][0-9,]*(?:\.[0-9]+)?)$`)
	openaiThreshold  = regexp.MustCompile(`(?i)use \*\*Short\*\* for (?:requests with )?up to ([0-9][0-9,]*) input tokens`)
	openaiThresholdK = regexp.MustCompile(`Short context: ≤ ?([0-9]+)K input tokens`)
	openaiSearch     = regexp.MustCompile(`^\$([0-9][0-9,]*(?:\.[0-9]+)?) / 1k calls`)
)

// openaiSpeeds 是页面上的档位名对应的计价档位；Batch 不读。
var openaiSpeeds = map[string]string{"Standard": BandStandard, "Flex": BandFlex, "Fast": BandFast, "Ultrafast": BandUltrafast}

// openaiColumns 是价格表的列名对应的价格项（短上下文的两种写法：带 "Short context " 前缀的和不带的）。
var openaiColumns = map[string]string{
	"Input": "in", "Output": "out", "Cached input": "read", "30m write": "w30", "12h write": "w12",
	"Short context input": "in", "Short context output": "out", "Short context cached input": "read",
	"Short context 30m write": "w30", "Short context 12h write": "w12",
	"Long context input": "long_in", "Long context output": "long_out", "Long context cached input": "long_read",
	"Long context 30m write": "long_w30", "Long context 12h write": "long_w12",
}

// openaiBand 是解析中一个型号一个档位的价格。
type openaiBand struct {
	base, long *Rates
	promo      bool // 来自促销价的表（优先于同档位的其他表）
}

// openaiModal 是模态表里一个型号一种模态的单价，nil 表示"-"。
type openaiModal struct {
	in, out, read *int64
}

// openaiPending 是解析中的一个型号。
type openaiPending struct {
	bands map[string]*openaiBand
	issue string
}

// parseOpenAI 解析 OpenAI 价格页。
func parseOpenAI(data []byte) ([]Entry, []Skip, error) {
	text := strings.ReplaceAll(string(data), "\r", "")
	byModel := map[string]*openaiPending{}
	var order []string
	// modal 是模态表（图片、实时语音模型）里各型号各模态的单价，modalOrder 是型号出现的顺序；只读标准档。
	modal := map[string]map[string]openaiModal{}
	var modalOrder []string
	var webSearch *int64
	speed, band, promo, grouped := "", "", false, false
	var header map[string]int
	var hasLong, inTable, sawStandard bool

	note := func(model string) *openaiPending {
		p := byModel[model]
		if p == nil {
			p = &openaiPending{bands: map[string]*openaiBand{}}
			byModel[model] = p
			order = append(order, model)
		}
		return p
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			inTable = false
			switch {
			case strings.HasPrefix(line, "#"):
				band, promo, grouped = "", false, false
				if m := openaiHeading.FindStringSubmatch(line); m != nil && m[2] != " list" {
					band, promo = openaiSpeeds[m[1]], m[2] == " promotion"
				} else if m := openaiSubBand.FindStringSubmatch(line); m != nil {
					band = openaiSpeeds[m[1]]
				} else if line == "### Grouped Pricing Table data" {
					band, grouped = openaiSpeeds[speed], true
				}
			case line == "Standard", line == "Batch", line == "Flex", line == "Fast", line == "Ultrafast":
				speed = line
			}
			continue
		}
		cells := openaiCells(line)
		if !inTable {
			inTable, header = true, nil
			if len(cells) == 3 && cells[0] == "Tool" && cells[2] == "Pricing" {
				header = map[string]int{"tool": -1}
				continue
			}
			if band == "" {
				continue
			}
			cols := map[string]int{}
			ok := true
			for i, c := range cells {
				switch key, known := openaiColumns[c]; {
				case c == "Model":
					cols["model"] = i
				case c == "Category":
				case c == "Modality":
					cols["modality"] = i
				case known:
					cols[key] = i
				default:
					ok = false // 别的表（图片、音频等）
				}
			}
			_, okModel := cols["model"]
			_, okIn := cols["in"]
			_, okOut := cols["out"]
			if ok && okModel && okIn && okOut {
				header = cols
				if _, ok := cols["long_in"]; ok {
					hasLong = true
				}
				if band == BandStandard && !grouped {
					sawStandard = true
				}
			}
			continue
		}
		if header == nil || strings.Trim(strings.Join(cells, ""), ":- ") == "" {
			continue
		}
		if _, ok := header["tool"]; ok {
			if len(cells) == 3 && cells[1] == "Web search (incl. images)" {
				if m := openaiSearch.FindStringSubmatch(cells[2]); m != nil {
					if v := dollars(m[1]); v != nil {
						perCall := (*v + 500) / 1000
						webSearch = &perCall
					}
				}
			}
			continue
		}
		m := openaiModel.FindStringSubmatch(cellOf(cells, header["model"]))
		if m == nil {
			continue
		}
		if mi, ok := header["modality"]; ok {
			if band != BandStandard || m[2] != "" {
				continue
			}
			col := func(key string) (*int64, bool) {
				i, has := header[key]
				if !has {
					return nil, true
				}
				return openaiDollars(cellOf(cells, i))
			}
			in, ok1 := col("in")
			out, ok2 := col("out")
			read, ok3 := col("read")
			if modal[m[1]] == nil {
				modal[m[1]] = map[string]openaiModal{}
				modalOrder = append(modalOrder, m[1])
			}
			if !ok1 || !ok2 || !ok3 {
				modal[m[1]]["?"] = openaiModal{} // 有单元格的格式不认识
				continue
			}
			modal[m[1]][cellOf(cells, mi)] = openaiModal{in: in, out: out, read: read}
			continue
		}
		model, label := m[1], m[2]
		long := false
		switch {
		case label == "", label == "short context", strings.HasSuffix(label, " context length"): // "(<272K context length)"
		case label == "long context":
			long = true
		default:
			note(model).issue = "型号说明不认识：" + label
			continue
		}
		rates, priced, ok := openaiRates(cells, header, "")
		if !ok {
			note(model).issue = "价格格式不认识"
			continue
		}
		if !priced {
			continue // 这一行没有 token 价格（如嵌入、审核模型，或长上下文写着"-"）
		}
		p := note(model)
		b := p.bands[band]
		if b == nil {
			b = &openaiBand{promo: promo}
			p.bands[band] = b
		} else if b.promo != promo {
			if !promo {
				continue // 促销价优先
			}
			*b = openaiBand{promo: true}
		}
		target := &b.base
		if long {
			target = &b.long
		}
		if *target != nil {
			p.issue = "同一型号有多行价格"
			continue
		}
		*target = &rates
		if !long {
			if lr, priced, ok := openaiRates(cells, header, "long_"); !ok {
				p.issue = "价格格式不认识"
			} else if priced {
				b.long = &lr
			}
		}
	}
	if !sawStandard {
		return nil, nil, errors.New("价格页找不到 Standard 价格表，页面可能改版")
	}
	var threshold int64
	if t := openaiThreshold.FindStringSubmatch(text); t != nil {
		threshold, _ = strconv.ParseInt(strings.ReplaceAll(t[1], ",", ""), 10, 64)
	} else if t := openaiThresholdK.FindStringSubmatch(text); t != nil {
		n, _ := strconv.ParseInt(t[1], 10, 64)
		threshold = n * 1000
	}
	if hasLong && threshold <= 0 {
		return nil, nil, errors.New("价格页找不到长上下文的阈值，页面可能改版")
	}

	var entries []Entry
	var skipped []Skip
	for _, model := range order {
		p := byModel[model]
		price := Price{WebSearch: webSearch}
		for name, b := range p.bands {
			if p.issue != "" {
				break
			}
			if b.base == nil {
				p.issue = "只有长上下文的价格"
				break
			}
			band := &Band{Rates: *b.base}
			if b.long != nil {
				band.Long = &Long{Threshold: threshold, Rates: *b.long}
			}
			price.setBand(name, band)
		}
		if p.issue == "" && !price.Valid() {
			p.issue = "价格不合法"
		}
		if p.issue != "" {
			skipped = append(skipped, Skip{Model: model, Reason: p.issue})
			continue
		}
		entries = append(entries, Entry{Model: model, Source: SourceOfficial, Vendor: VendorOpenAI, Price: price})
	}
	for _, model := range modalOrder {
		rows := modal[model]
		img, text := rows["Image"], rows["Text"]
		if _, audio := rows["Audio"]; audio || img.out == nil {
			continue // 不输出图片（实时语音模型等）
		}
		issue := ""
		switch {
		case hasKey(rows, "?"):
			issue = "价格格式不认识"
		case img.in == nil || text.in == nil:
			issue = "图片模型缺少文字或图片的输入价"
		case byModel[model] != nil:
			issue = "同一型号有多行价格"
		}
		textOut := int64(0)
		if text.out != nil {
			textOut = *text.out
		}
		price := Price{}
		if issue == "" {
			price.Standard = &Band{Rates: Rates{Input: *text.in, Output: textOut, CacheRead: text.read}}
			price.Image = &Rates{Input: *img.in, Output: *img.out, CacheRead: img.read}
			if !price.Valid() {
				issue = "价格不合法"
			}
		}
		if issue != "" {
			skipped = append(skipped, Skip{Model: model, Reason: issue})
			continue
		}
		entries = append(entries, Entry{Model: model, Source: SourceOfficial, Vendor: VendorOpenAI, Price: price})
	}
	if len(entries) == 0 {
		return nil, nil, errors.New("价格表读不出任何型号，页面可能改版")
	}
	return entries, skipped, nil
}

// hasKey 报告 m 里有没有 k。
func hasKey[V any](m map[string]V, k string) bool {
	_, ok := m[k]
	return ok
}

// openaiCells 拆开表格的一行，单元格去掉 HTML 标签和链接，只留文字。
func openaiCells(line string) []string {
	parts := strings.Split(strings.Trim(line, "|"), "|")
	cells := make([]string, len(parts))
	for i, part := range parts {
		cell := openaiLink.ReplaceAllString(openaiTag.ReplaceAllString(part, ""), "$1")
		cells[i] = strings.Join(strings.Fields(cell), " ")
	}
	return cells
}

// openaiRates 读一行里的一组单价（prefix 为 "" 读短上下文的列，"long_" 读长上下文的列）。priced 为 false 表示这组
// 没有价格（输入或输出是"-"、空或没有这一列）；ok 为 false 表示有单元格的格式不认识。
func openaiRates(cells []string, header map[string]int, prefix string) (r Rates, priced, ok bool) {
	get := func(key string) (*int64, bool) {
		i, has := header[prefix+key]
		if !has {
			return nil, true
		}
		return openaiDollars(cellOf(cells, i))
	}
	in, ok1 := get("in")
	out, ok2 := get("out")
	read, ok3 := get("read")
	w30, ok4 := get("w30")
	w12, ok5 := get("w12")
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return Rates{}, false, false
	}
	if in == nil || out == nil {
		return Rates{}, false, true
	}
	return Rates{Input: *in, Output: *out, CacheRead: read, CacheWrite: w30, CacheWriteLong: w12}, true, true
}

// openaiDollars 解析 "$0.125"；"-"、空为没有这项（nil, true），"Free" 为 0。
func openaiDollars(cell string) (*int64, bool) {
	switch cell {
	case "", "-":
		return nil, true
	case "Free":
		zero := int64(0)
		return &zero, true
	}
	m := openaiPrice.FindStringSubmatch(cell)
	if m == nil {
		return nil, false
	}
	v := dollars(m[1])
	return v, v != nil
}

func cellOf(row []string, i int) string {
	if i >= 0 && i < len(row) {
		return row[i]
	}
	return ""
}

// dollars 把 "1.25" 这样的美元数换成百万分之一美元的整数（可带千分位逗号），负数、过大或解析失败为 nil。
func dollars(text string) *int64 {
	v, err := strconv.ParseFloat(strings.ReplaceAll(text, ",", ""), 64)
	if err != nil || v < 0 || v > 1e6 {
		return nil
	}
	micro := int64(v*1e6 + 0.5)
	return &micro
}

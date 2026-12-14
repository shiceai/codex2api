package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/shiceai/codex2api/internal/pool"
)

// 对外模型列表里隐藏的模型：下游获取模型列表（/v1/models，见 listModels）时不列出匹配的模型，
// 按名字照样能调用，按名字查单个模型也照样返回。规则每行一条：完整的模型名只隐藏这一个，
// 带 * 的按通配匹配（如 gpt-*，以后上游新加的同类模型也一起隐藏），# 开头是注释，不分大小写。
// 打开"列出自定义别名"时，不带 * 的自定义别名也列进去（见 aliasModels），隐藏规则对别名同样生效。

// modelListView 是模型列表设置的读写形态。Hidden 是隐藏规则的文本，ListAliases 为真时列出自定义别名（默认关，
// 升级后已有的别名不会突然出现在下游列表里）。
type modelListView struct {
	Hidden      string `json:"hidden"`
	ListAliases bool   `json:"list_aliases"`
}

// modelListSetting 存在 settings 的 model_list 键，默认不隐藏。
var modelListSetting = jsonSetting[modelListView]{
	key:      "model_list",
	name:     "模型列表设置",
	limit:    1 << 16,
	defaults: func() modelListView { return modelListView{} },
	validate: func(v modelListView) error {
		_, err := parseHiddenRules(v.Hidden)
		return err
	},
}

// parseHiddenRules 解析隐藏规则文本，返回小写的模式；一行里有空白时报出第几行。
func parseHiddenRules(text string) ([]string, error) {
	var out []string
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.ContainsAny(line, " \t") {
			return nil, fmt.Errorf("第 %d 行不能有空格：每行写一个模型名或通配规则", i+1)
		}
		out = append(out, strings.ToLower(line))
	}
	return out, nil
}

// hiddenModels 是内存里生效的隐藏规则，下游获取模型列表时只读它，不读库。
type hiddenModels struct {
	mu       sync.RWMutex
	patterns []string
}

func (h *hiddenModels) set(patterns []string) {
	h.mu.Lock()
	h.patterns = patterns
	h.mu.Unlock()
}

// hides 报告模型名是否被某条规则隐藏（不分大小写）。
func (h *hiddenModels) hides(model string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	model = strings.ToLower(model)
	for _, p := range h.patterns {
		if globMatch(p, model) {
			return true
		}
	}
	return false
}

// loadModelList 启动时从库加载模型列表设置并生效。
func (s *Service) loadModelList(ctx context.Context) error {
	v, err := modelListSetting.load(ctx, s.store)
	if err != nil {
		return err
	}
	patterns, _ := parseHiddenRules(v.Hidden) // 已校验过
	s.hidden.set(patterns)
	s.listAliases.Store(v.ListAliases)
	return nil
}

// listedAlias 是能列进模型列表的一个自定义别名：ID 是规则里写的别名（保留大小写），Target 是它的目标。
type listedAlias struct {
	ID     string `json:"id"`
	Target string `json:"target"`
}

// aliasModels 返回能列进模型列表的自定义别名，按规则顺序，不管开关和隐藏规则。只看不带 * 的规则（通配和预置规则没有
// 具体名字），按这个名字走一遍和请求相同的解析，列出按名字调用真能用的：
//   - 命中的是这条规则：目标是规则的目标；
//   - 号池本来就认这个名字（如去掉日期后就是号池里的模型），规则用不上，但名字能用，照样列出，目标是它实际对应的模型；
//     名字就是那个模型的 ID 时不列，免得重复；
//   - 被前面的规则抢先的不列（名字换成了别的目标，和这条规则写的不一样）。
//
// 同一个名字（不分大小写）只列一次：号池本来就认的名字写了几条只差大小写的规则时，每条都能通过上面的判断。
//
// 目标要在 scope 的账号目录里（只查内存）或在 images（列出的图片模型，见 imageModels）里，allow 允许解析后的模型名（Key 的"允许的模型"按换过之后的模型判断，和调用一致）。
func (s *Service) aliasModels(scope pool.Scope, allow func(model string) bool, images []string) []listedAlias {
	rules := s.aliases.list()
	out := []listedAlias{}
	seen := map[string]bool{}
	for i := range rules {
		r := &rules[i]
		if strings.Contains(r.Pattern, "*") {
			continue
		}
		name := r.listName()
		res := resolveModelAlias(name, rules, s.relay.KnownModel)
		target := r.Target
		switch {
		case res.Rule == r:
		case res.Rule == nil:
			target = res.Target
			if strings.EqualFold(name, target) {
				continue
			}
		default:
			continue
		}
		key := strings.ToLower(name)
		if seen[key] || !(s.relay.HasModel(scope, res.Target) || slices.Contains(images, res.Target)) || !allow(res.Target) {
			continue
		}
		seen[key] = true
		out = append(out, listedAlias{ID: name, Target: target})
	}
	return out
}

// publicModelView 是号池对外列出的一个模型（不管隐藏规则），管理端按它预览、点选要隐藏的模型。ID 和 /v1/models 里的一致
// （图片模型只在 OpenAI 格式的列表里，见 imageModels）。
type publicModelView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (s *Service) adminGetModelList(w http.ResponseWriter, r *http.Request) {
	v, err := modelListSetting.load(r.Context(), s.store)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	listed := s.relay.Models(nil)
	models := make([]publicModelView, 0, len(listed))
	for _, m := range listed {
		models = append(models, publicModelView{ID: m.ID, Name: displayName(m.Name, m.ID)})
	}
	images := s.imageModels(nil)
	for _, id := range images {
		if !s.relay.HasModel(nil, id) {
			e, _ := s.prices.Book().Official(id)
			models = append(models, publicModelView{ID: id, Name: displayName(e.Name, id)})
		}
	}
	// aliases 是能列出的自定义别名（按已保存的别名规则，不管开关），开关打开时管理端把它们也放进预览。
	aliases := s.aliasModels(nil, func(string) bool { return true }, images)
	writeJSON(w, http.StatusOK, map[string]any{"settings": v, "models": models, "aliases": aliases})
}

func (s *Service) adminUpdateModelList(w http.ResponseWriter, r *http.Request) {
	v, ok := modelListSetting.update(w, r, s.store, modelListSetting.defaults())
	if !ok {
		return
	}
	patterns, _ := parseHiddenRules(v.Hidden)
	s.hidden.set(patterns)
	s.listAliases.Store(v.ListAliases)
	slog.InfoContext(r.Context(), "已修改模型列表设置", "hidden_rules", len(patterns), "list_aliases", v.ListAliases)
	s.adminGetModelList(w, r)
}

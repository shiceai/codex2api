package server

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/shiceai/codex2api/internal/store"
)

// 账号标签：只用来筛选、批量勾选和备注，不影响调度，改了也不用重新加载号池。

// tagMax 是一个标签的最大字数。
const tagMax = 20

// normalizeTags 校验并规范化标签：去首尾空白、去掉空的，不分大小写去重（保留先出现的写法），每个最多 tagMax 个字、
// 不含控制字符；最多 store.AccountTagsMax 个。
func normalizeTags(raw []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, t := range raw {
		t = strings.TrimSpace(t)
		if t == "" || seen[strings.ToLower(t)] {
			continue
		}
		if utf8.RuneCountInString(t) > tagMax {
			return nil, fmt.Errorf("标签最多 %d 个字：%s", tagMax, t)
		}
		if strings.IndexFunc(t, unicode.IsControl) >= 0 {
			return nil, errors.New("标签不能含控制字符")
		}
		seen[strings.ToLower(t)] = true
		out = append(out, t)
	}
	if len(out) > store.AccountTagsMax {
		return nil, errTooManyTags
	}
	return out, nil
}

// errTooManyTags 是标签超过上限时返回给管理端的原因。
var errTooManyTags = fmt.Errorf("一个账号最多 %d 个标签", store.AccountTagsMax)

// adminRenameTag 把所有账号上的一个标签改名（账号页"标签"弹窗）：{"from": 原标签, "to": 新名字}，不分大小写；
// 账号已经有新名字时合并成一个。返回涉及的账号数。
func (s *Service) adminRenameTag(w http.ResponseWriter, r *http.Request) {
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if !decodeAdminJSON(w, r, 1<<10, &req) {
		return
	}
	from := strings.TrimSpace(req.From)
	to, err := normalizeTags([]string{req.To})
	if err == nil && len(to) == 0 {
		err = errors.New("请填写新的标签名")
	}
	if err == nil && from == "" {
		err = errors.New("请填写要改的标签")
	}
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	n, err := s.store.RenameAccountTag(r.Context(), from, to[0])
	if errors.Is(err, store.ErrNotFound) {
		adminError(w, http.StatusNotFound, "没有账号带这个标签")
		return
	}
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "已修改标签", "from", from, "to", to[0], "accounts", n)
	writeJSON(w, http.StatusOK, map[string]any{"affected": n})
}

// adminDeleteTag 从所有账号去掉一个标签：{"tag": 标签}，不分大小写。返回涉及的账号数。
func (s *Service) adminDeleteTag(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Tag string `json:"tag"`
	}
	if !decodeAdminJSON(w, r, 1<<10, &req) {
		return
	}
	tag := strings.TrimSpace(req.Tag)
	if tag == "" {
		adminError(w, http.StatusBadRequest, "请填写标签")
		return
	}
	n, err := s.store.DeleteAccountTag(r.Context(), tag)
	if errors.Is(err, store.ErrNotFound) {
		adminError(w, http.StatusNotFound, "没有账号带这个标签")
		return
	}
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "已删除标签", "tag", tag, "accounts", n)
	writeJSON(w, http.StatusOK, map[string]any{"affected": n})
}

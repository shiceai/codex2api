package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/shiceai/codex2api/internal/store"
)

// 账号分组：API Key 可以限定只用某些分组的账号（见 pool.Scope），一个账号最多属于一个分组。
// 分组只按 ID 参与选号，改名不用重新加载号池；账号换分组、删分组（账号变成未分组）要重新加载。

// groupNameMax 是分组名称的最大字数。
const groupNameMax = 32

// groupName 校验并规范化分组名称（去首尾空白）。
func groupName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	switch {
	case name == "":
		return "", errors.New("请填写分组名称")
	case utf8.RuneCountInString(name) > groupNameMax:
		return "", fmt.Errorf("分组名称最多 %d 个字", groupNameMax)
	case strings.IndexFunc(name, unicode.IsControl) >= 0:
		return "", errors.New("分组名称不能含控制字符")
	}
	return name, nil
}

// checkGroups 确认这些分组都存在（Key 限定分组、账号换分组前用），不存在时返回 errGroupNotFound。
// 0 表示未分组，跳过。
func (s *Service) checkGroups(ctx context.Context, ids []int64) error {
	if !slices.ContainsFunc(ids, func(id int64) bool { return id != 0 }) {
		return nil
	}
	groups, err := s.store.ListAccountGroups(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if id != 0 && !slices.ContainsFunc(groups, func(g *store.AccountGroup) bool { return g.ID == id }) {
			return errGroupNotFound
		}
	}
	return nil
}

// errGroupNotFound 是分组不存在（可能刚被删掉）时返回给管理端的原因。
var errGroupNotFound = errors.New("分组不存在，可能已被删除，刷新后再试")

// writeGroupError 写出分组相关操作的错误：分组不存在 404，其余 500。
func writeGroupError(w http.ResponseWriter, err error) {
	if errors.Is(err, errGroupNotFound) || errors.Is(err, store.ErrNotFound) {
		adminError(w, http.StatusNotFound, errGroupNotFound.Error())
		return
	}
	adminError(w, http.StatusInternalServerError, err.Error())
}

func (s *Service) adminListGroups(w http.ResponseWriter, r *http.Request) {
	groups, err := s.store.ListAccountGroups(r.Context())
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"groups": groups})
}

func (s *Service) adminCreateGroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if !decodeAdminJSON(w, r, 1<<10, &req) {
		return
	}
	name, err := groupName(req.Name)
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	g, err := s.store.CreateAccountGroup(r.Context(), name)
	if errors.Is(err, store.ErrConflict) {
		adminError(w, http.StatusConflict, "已有同名分组")
		return
	}
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "已新建账号分组", "group_id", g.ID, "name", g.Name)
	writeJSON(w, http.StatusOK, map[string]any{"group": g})
}

func (s *Service) adminRenameGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if !decodeAdminJSON(w, r, 1<<10, &req) {
		return
	}
	name, err := groupName(req.Name)
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	err = s.store.RenameAccountGroup(r.Context(), id, name)
	if errors.Is(err, store.ErrConflict) {
		adminError(w, http.StatusConflict, "已有同名分组")
		return
	}
	if err != nil {
		writeGroupError(w, err)
		return
	}
	g, err := s.store.GetAccountGroup(r.Context(), id)
	if err != nil {
		writeGroupError(w, err)
		return
	}
	slog.InfoContext(r.Context(), "已修改账号分组名称", "group_id", id, "name", name)
	writeJSON(w, http.StatusOK, map[string]any{"group": g})
}

// adminDeleteGroup 删除分组，它的账号变成未分组。还有 Key 限定着它时拒绝（409），说明是哪些 Key：
// 只限定了这个分组的 Key 会悄悄变成能用全部账号。
func (s *Service) adminDeleteGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	err := s.store.DeleteAccountGroup(r.Context(), id)
	if errors.Is(err, store.ErrInUse) {
		adminError(w, http.StatusConflict, s.groupKeysMessage(r.Context(), id))
		return
	}
	if err != nil {
		writeGroupError(w, err)
		return
	}
	slog.InfoContext(r.Context(), "已删除账号分组", "group_id", id)
	s.reloadAccounts(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// groupKeysMessage 说明哪些 Key 还限定着这个分组（删分组被拒时显示）。
func (s *Service) groupKeysMessage(ctx context.Context, id int64) string {
	const fallback = "还有 API Key 限定了这个分组，先在 Key 里去掉它"
	keys, err := s.store.ListAPIKeys(ctx)
	if err != nil {
		return fallback
	}
	var names []string
	for _, k := range keys {
		if slices.Contains(k.GroupIDs, id) {
			name := k.Name
			if name == "" {
				name = k.Prefix
			}
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return fallback
	}
	return "这些 API Key 限定了这个分组：" + strings.Join(names, "、") + "，先在 Key 里去掉它"
}

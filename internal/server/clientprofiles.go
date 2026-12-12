package server

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 客户端画像：上游适配对外呈现的客户端身份（见 upstream.ClientProfiler）。通用层只认画像的 ID 和显示名，不解读内容。全局默认存设置表，启动时恢复到适配的内存态；按账号的覆盖走账号设置（见 adminUpdateAccountSettings）。
const settingClientProfileDefault = "client_profile_default"

// clientProfileView 是管理端看到的一个画像。UserAgent 只供显示。
type clientProfileView struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	UserAgent string `json:"user_agent"`
}

func clientProfileViews(ps []upstream.ClientProfile) []clientProfileView {
	out := make([]clientProfileView, len(ps))
	for i, p := range ps {
		out[i] = clientProfileView{ID: p.ID, Label: p.Label, UserAgent: p.UserAgent}
	}
	return out
}

// loadClientProfileDefault 启动时把设置表里的全局默认画像恢复到适配。设了认不出的画像（比如降级后画像没了）只记一条
// 警告、沿用适配内置的默认，不挡启动。
func (s *Service) loadClientProfileDefault(ctx context.Context) {
	if s.profiles == nil {
		return
	}
	id, ok, err := s.store.GetSetting(ctx, settingClientProfileDefault)
	if err != nil {
		slog.WarnContext(ctx, "读取默认客户端画像失败", "err", err)
		return
	}
	if !ok || id == "" {
		return
	}
	if err := s.profiles.SetDefaultProfile(id); err != nil {
		slog.WarnContext(ctx, "恢复默认客户端画像失败，沿用内置默认", "profile", id, "err", err)
	}
}

// adminGetClientProfiles 返回可选画像和当前全局默认。适配没实现画像时给空列表（管理端据此隐藏该设置）。
func (s *Service) adminGetClientProfiles(w http.ResponseWriter, r *http.Request) {
	if s.profiles == nil {
		writeJSON(w, http.StatusOK, map[string]any{"profiles": []clientProfileView{}, "default": ""})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"profiles": clientProfileViews(s.profiles.ClientProfiles()),
		"default":  s.profiles.DefaultProfile(),
	})
}

// clientProfileDefaultRequest 是修改全局默认画像的请求。
type clientProfileDefaultRequest struct {
	Default string `json:"default"`
}

// adminUpdateClientProfiles 改全局默认画像：改适配的内存态并落库。
func (s *Service) adminUpdateClientProfiles(w http.ResponseWriter, r *http.Request) {
	if s.profiles == nil {
		adminError(w, http.StatusBadRequest, "this upstream has no client profiles")
		return
	}
	var req clientProfileDefaultRequest
	if !decodeAdminJSON(w, r, 1<<12, &req) {
		return
	}
	if err := s.profiles.SetDefaultProfile(req.Default); err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.store.SetSetting(r.Context(), settingClientProfileDefault, req.Default); err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "已修改默认客户端画像", "profile", req.Default)
	// 换号时才按新画像出网，已缓存的令牌不受影响；下次请求自然用新默认，不必重载号池。
	writeJSON(w, http.StatusOK, map[string]any{
		"profiles": clientProfileViews(s.profiles.ClientProfiles()),
		"default":  s.profiles.DefaultProfile(),
	})
}

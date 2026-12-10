package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"
)

// 官方客户端版本检查：上游适配实现了 upstream.VersionChecker 时，后台定时查一次官方客户端的最新版本，请求里声明的
// 版本跟着换（查哪里、怎么换由适配决定），结果记进运维页的后台任务，管理端也能立即运行。查成功后把声明的版本和这次的
// 结果落库（settingHubVersion），启动时交还给适配、填进后台任务，重启后不用等查到才换回来。

const (
	// hubVersionCheckDelay 是启动后第一次查的延迟：避开启动高峰，又早于后台额度刷新的第一轮。
	// hubVersionCheckInterval 是之后的间隔，hubVersionCheckTimeout 是一次最多查多久。
	hubVersionCheckDelay    = 30 * time.Second
	hubVersionCheckInterval = time.Hour
	hubVersionCheckTimeout  = time.Minute

	// settingHubVersion：最近一次查成功的结果（hubVersionState），JSON。
	settingHubVersion = "hub_version"
)

// hubVersionState 是最近一次查成功的结果：声明的版本（适配给的，原样存取）、开始时间（Unix 毫秒）、用时、结果说明。
type hubVersionState struct {
	Version    string `json:"version"`
	At         int64  `json:"at"`
	DurationMs int64  `json:"duration_ms"`
	Note       string `json:"note"`
}

// restoreHubVersion 启动时把落库的版本交还给适配，并填运维页后台任务的最近一次运行。
func (s *Service) restoreHubVersion(ctx context.Context) {
	raw, ok, err := s.store.GetSetting(ctx, settingHubVersion)
	if err != nil {
		slog.WarnContext(ctx, "读取官方客户端版本失败", "err", err)
		return
	}
	var st hubVersionState
	if !ok || json.Unmarshal([]byte(raw), &st) != nil || st.Version == "" {
		return
	}
	s.versions.UseVersion(st.Version)
	s.tasks.Get(taskHubVersion).Restore(time.UnixMilli(st.At), time.Duration(st.DurationMs)*time.Millisecond, st.Note, "")
}

func (s *Service) startHubVersionCheck() {
	if s.versions == nil {
		return
	}
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		task := s.tasks.Get(taskHubVersion)
		task.SetNext(time.Now().Add(hubVersionCheckDelay))
		t := time.NewTimer(hubVersionCheckDelay)
		defer t.Stop()
		for {
			select {
			case <-s.bgStop:
				return
			case <-t.C:
				_ = s.runHubCheck(context.Background())
				task.SetNext(time.Now().Add(hubVersionCheckInterval))
				t.Reset(hubVersionCheckInterval)
			}
		}
	}()
}

// runHubCheck 查一次官方客户端版本，结果记进运维页的后台任务；成功时落库。
func (s *Service) runHubCheck(ctx context.Context) error {
	done := s.tasks.Get(taskHubVersion).Begin()
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, hubVersionCheckTimeout)
	defer cancel()
	note, err := s.versions.CheckVersion(ctx)
	if err != nil {
		slog.WarnContext(ctx, "查官方客户端版本失败", "err", err)
		err = fmt.Errorf("查官方版本失败：%w", err)
		done("", err)
		return err
	}
	done(note, nil)
	st := hubVersionState{Version: s.versions.ClientVersion(), At: start.UnixMilli(), DurationMs: time.Since(start).Milliseconds(), Note: note}
	raw, _ := json.Marshal(st)
	if err := s.store.SetSetting(context.WithoutCancel(ctx), settingHubVersion, string(raw)); err != nil {
		slog.WarnContext(ctx, "保存官方客户端版本失败", "err", err)
	}
	return nil
}

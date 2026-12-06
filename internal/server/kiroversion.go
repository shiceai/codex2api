package server

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Kiro 版本号：控制面请求头里声明的 Kiro IDE 版本（数据面声明的 CLI 版本固定，见 kiro.DefaultVersion）。启动后和之后每隔一段时间取一次官方最新版本号（官方发布元数据，
// 见 kiro.FetchLatestVersion），上游说版本太旧时执行层也会立即刷新（限频）。取不到时沿用当前的（初值是内置版本号）。

const (
	// kiroVersionCheckDelay 是启动后第一次取的延迟（启动时已同步取过一次，这里是后台的第一轮）；之后按间隔。
	kiroVersionCheckDelay    = 30 * time.Second
	kiroVersionCheckInterval = 6 * time.Hour
	kiroVersionFetchTimeout  = 15 * time.Second
)

// kiroVersionView 是控制面声明的 Kiro IDE 版本，挂在 systemView 里给管理端。
type kiroVersionView struct {
	// Version 是当前声明的版本号，始终有值。
	Version string `json:"version"`
	// CheckedAt 是最近一次取到官方版本号的时间（Unix 毫秒），没取到过为 0。
	CheckedAt int64 `json:"checked_at,omitempty"`
}

// kiroVersionState 记最近一次取到官方版本号的时间。
type kiroVersionState struct {
	mu        sync.Mutex
	checkedAt time.Time
}

// startKiroVersionCheck 启动后台定时取官方最新版本号；配置关闭时不启动，运维页的任务标成已关闭。
func (s *Service) startKiroVersionCheck() {
	task := s.tasks.Get(taskKiroVersion)
	if !s.cfg.VersionCheck {
		task.SetDisabled("已关闭（CODEX2API_VERSION_CHECK=off），用内置版本号")
		return
	}
	task.SetInterval(kiroVersionCheckInterval)
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		task.SetNext(time.Now().Add(kiroVersionCheckDelay))
		t := time.NewTimer(kiroVersionCheckDelay)
		defer t.Stop()
		for {
			select {
			case <-s.bgStop:
				return
			case <-t.C:
				_ = s.runKiroVersionCheck()
				task.SetNext(time.Now().Add(kiroVersionCheckInterval))
				t.Reset(kiroVersionCheckInterval)
			}
		}
	}()
}

// runKiroVersionCheck 取一次官方最新版本号，结果记进运维页的后台任务。
func (s *Service) runKiroVersionCheck() error {
	done := s.tasks.Get(taskKiroVersion).Begin()
	ctx, cancel := context.WithTimeout(context.Background(), kiroVersionFetchTimeout)
	defer cancel()
	v, err := s.relay.RefreshVersion(ctx)
	if err != nil {
		slog.WarnContext(ctx, "取 Kiro 最新版本号失败", "err", err)
		err = fmt.Errorf("取官方版本号失败：%w", err)
		done("", err)
		return err
	}
	s.kiroVersion.mu.Lock()
	s.kiroVersion.checkedAt = time.Now()
	s.kiroVersion.mu.Unlock()
	done("当前 "+v, nil)
	return nil
}

// kiroVersionView 返回声明的 Kiro 版本，供 systemView 使用。
func (s *Service) kiroVersionView() kiroVersionView {
	v := kiroVersionView{Version: s.relay.Client().Version()}
	s.kiroVersion.mu.Lock()
	if !s.kiroVersion.checkedAt.IsZero() {
		v.CheckedAt = s.kiroVersion.checkedAt.UnixMilli()
	}
	s.kiroVersion.mu.Unlock()
	return v
}

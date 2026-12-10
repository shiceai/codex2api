package server

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// 官方客户端版本检查：上游适配实现了 upstream.VersionChecker 时，后台定时查一次官方客户端的最新版本，请求里声明的
// 版本跟着换（查哪里、怎么换由适配决定），结果记进运维页的后台任务，管理端也能立即运行。

const (
	// hubVersionCheckDelay 是启动后第一次查的延迟：避开启动高峰，又早于后台额度刷新的第一轮（模型目录按新版本取）。
	// hubVersionCheckInterval 是之后的间隔，hubVersionCheckTimeout 是一次最多查多久。
	hubVersionCheckDelay    = 30 * time.Second
	hubVersionCheckInterval = time.Hour
	hubVersionCheckTimeout  = time.Minute
)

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

// runHubCheck 查一次官方客户端版本，结果记进运维页的后台任务。
func (s *Service) runHubCheck(ctx context.Context) error {
	done := s.tasks.Get(taskHubVersion).Begin()
	ctx, cancel := context.WithTimeout(ctx, hubVersionCheckTimeout)
	defer cancel()
	note, err := s.versions.CheckVersion(ctx)
	if err != nil {
		slog.WarnContext(ctx, "查官方客户端版本失败", "err", err)
		err = fmt.Errorf("查官方版本失败：%w", err)
	}
	done(note, err)
	return err
}

package server

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/shiceai/codex2api/internal/relay"
)

// 定时开窗的设置校验和运行时间预览（开窗本身见 relay/windowopen.go）。

const (
	// windowOpenCronMax 是定时开窗最多几条 cron 表达式，windowOpenPreview 是预览给出的运行次数。
	windowOpenCronMax = 10
	windowOpenPreview = 3
	timezoneMax       = 64
)

// validateWindowOpen 检查定时开窗：表达式最多 windowOpenCronMax 条、都能解析；模型名、时区有就要合法；开着时表达式、
// 模型、时区都要有。
func (v schedulingView) validateWindowOpen() error {
	if len(v.WindowOpenCron) > windowOpenCronMax {
		return fmt.Errorf("定时开窗最多 %d 条 cron 表达式", windowOpenCronMax)
	}
	if _, err := relay.ParseCrons(v.WindowOpenCron); err != nil {
		return fmt.Errorf("定时开窗的 cron 表达式无效：%w", err)
	}
	if !validModelName(v.WindowOpenModel) {
		return errors.New("定时开窗的模型名无效")
	}
	if _, err := loadTimezone(v.WindowOpenTimezone); err != nil {
		return err
	}
	if v.WindowOpenEnabled {
		switch {
		case len(v.WindowOpenCron) == 0:
			return errors.New("开启定时开窗时至少要有一条 cron 表达式")
		case v.WindowOpenModel == "":
			return errors.New("开启定时开窗时要选模型")
		case v.WindowOpenTimezone == "":
			return errors.New("开启定时开窗时要有时区")
		}
	}
	return nil
}

// loadTimezone 加载 IANA 时区名，空串时返回 nil 位置。
func loadTimezone(name string) (*time.Location, error) {
	if name == "" {
		return nil, nil
	}
	if len(name) > timezoneMax {
		return nil, errors.New("时区名太长")
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("不认识的时区 %q", name)
	}
	return loc, nil
}

// zoneName 校验要写进请求的时区名（代理的时区、默认时区）：空串表示不设，否则必须是 IANA 时区名；Local 是服务器
// 本地时区的别名，不是能发给上游的名字，不收。
func zoneName(name string) error {
	if name == "Local" {
		return fmt.Errorf("不认识的时区 %q", name)
	}
	_, err := loadTimezone(name)
	return err
}

// adminPreviewWindowOpen 预览定时开窗接下来的运行时间（Unix 毫秒），表达式无效时返回 400 和原因，不保存。
func (s *Service) adminPreviewWindowOpen(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Cron     []string `json:"cron"`
		Timezone string   `json:"timezone"`
	}
	if !decodeAdminJSON(w, r, 1<<14, &req) {
		return
	}
	if len(req.Cron) > windowOpenCronMax {
		adminError(w, http.StatusBadRequest, fmt.Sprintf("最多 %d 条 cron 表达式", windowOpenCronMax))
		return
	}
	crons, err := relay.ParseCrons(req.Cron)
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	loc, err := loadTimezone(req.Timezone)
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if loc == nil {
		loc = time.Local
	}
	next := []int64{}
	for _, t := range relay.CronNext(crons, time.Now(), loc, windowOpenPreview) {
		next = append(next, t.UnixMilli())
	}
	writeJSON(w, http.StatusOK, map[string]any{"next": next})
}

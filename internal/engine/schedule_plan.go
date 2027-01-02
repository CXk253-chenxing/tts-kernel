package engine

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ScheduleWindow 是全局分时计划的一个时间窗（本地时区）。
// 在窗口内：Pause=true 时暂停下载（排队任务不启动）；否则 Rate>0 时把全局限速设为 Rate。
// 窗口外：恢复基础全局限速（globalRate 设置/构造配置/手动 SetGlobalRate）。
type ScheduleWindow struct {
	Start string `json:"start"`           // HH:MM（本地时间）
	End   string `json:"end"`             // HH:MM；End <= Start 表示跨午夜（如 22:00–06:00）
	Days  []int  `json:"days,omitempty"`  // 1=周一 … 7=周日；空=每天；跨午夜时按开始日判断
	Rate  int64  `json:"rate,omitempty"`  // 窗口内全局限速（字节/秒；0=不限）
	Pause bool   `json:"pause,omitempty"` // 窗口内暂停下载
}

// parseScheduleHHMM 解析 HH:MM；allow24 时允许 24:00 作为结束时间（=1440 分钟）。
func parseScheduleHHMM(s string, allow24 bool) (int, error) {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, fmt.Errorf("时间格式应为 HH:MM: %q", s)
	}
	h, m := 0, 0
	if _, err := fmt.Sscanf(parts[0], "%d", &h); err != nil {
		return 0, fmt.Errorf("时间格式应为 HH:MM: %q", s)
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &m); err != nil {
		return 0, fmt.Errorf("时间格式应为 HH:MM: %q", s)
	}
	if len(parts[0]) > 2 || len(parts[1]) > 2 || m < 0 || m > 59 {
		return 0, fmt.Errorf("时间格式应为 HH:MM: %q", s)
	}
	if h == 24 && m == 0 && allow24 {
		return 1440, nil
	}
	if h < 0 || h > 23 {
		return 0, fmt.Errorf("时间格式应为 HH:MM: %q", s)
	}
	return h*60 + m, nil
}

// validateScheduleWindows 校验并规范化窗口列表。
func validateScheduleWindows(ws []ScheduleWindow) error {
	if len(ws) > 64 {
		return fmt.Errorf("scheduleWindows 最多 64 条")
	}
	for i := range ws {
		w := &ws[i]
		st, err := parseScheduleHHMM(w.Start, false)
		if err != nil {
			return fmt.Errorf("scheduleWindows[%d].start: %w", i, err)
		}
		en, err := parseScheduleHHMM(w.End, true)
		if err != nil {
			return fmt.Errorf("scheduleWindows[%d].end: %w", i, err)
		}
		if st == en {
			return fmt.Errorf("scheduleWindows[%d]: start 与 end 不能相同", i)
		}
		if w.Rate < 0 {
			return fmt.Errorf("scheduleWindows[%d].rate 必须 >= 0", i)
		}
		for _, d := range w.Days {
			if d < 1 || d > 7 {
				return fmt.Errorf("scheduleWindows[%d].days 只能是 1~7（1=周一，7=周日）", i)
			}
		}
	}
	return nil
}

// normalizeScheduleWindows 接受 JSON 字符串或已解码的数组/结构，返回规范化后的窗口列表。
func normalizeScheduleWindows(value any) ([]ScheduleWindow, error) {
	var raw []byte
	switch v := value.(type) {
	case string:
		raw = []byte(v)
	case []ScheduleWindow:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		raw = b
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("scheduleWindows 需要数组: %v", err)
		}
		raw = b
	}
	var ws []ScheduleWindow
	if err := json.Unmarshal(raw, &ws); err != nil {
		return nil, fmt.Errorf("scheduleWindows 需要窗口数组（如 [{\"start\":\"22:00\",\"end\":\"06:00\",\"rate\":1048576}]）: %v", err)
	}
	if err := validateScheduleWindows(ws); err != nil {
		return nil, err
	}
	return ws, nil
}

// activeScheduleWindow 返回 now 时刻命中的第一个窗口（按配置顺序）。
func activeScheduleWindow(windows []ScheduleWindow, now time.Time) *ScheduleWindow {
	if len(windows) == 0 {
		return nil
	}
	mins := now.Hour()*60 + now.Minute()
	iso := int(now.Weekday())
	if iso == 0 {
		iso = 7 // 周日 = 7
	}
	dayOK := func(w *ScheduleWindow, d int) bool {
		if len(w.Days) == 0 {
			return true
		}
		for _, x := range w.Days {
			if x == d {
				return true
			}
		}
		return false
	}
	for i := range windows {
		w := &windows[i]
		st, err1 := parseScheduleHHMM(w.Start, false)
		en, err2 := parseScheduleHHMM(w.End, true)
		if err1 != nil || err2 != nil || st == en {
			continue
		}
		if st < en {
			if mins >= st && mins < en && dayOK(w, iso) {
				return w
			}
		} else {
			// 跨午夜：当天 [st, 24:00) 属于开始日；次日 [00:00, en) 属于前一天的窗口。
			if mins >= st && dayOK(w, iso) {
				return w
			}
			if mins < en {
				prev := iso - 1
				if prev == 0 {
					prev = 7
				}
				if dayOK(w, prev) {
					return w
				}
			}
		}
	}
	return nil
}

// activeScheduleWindowAt 读取当前设置并匹配 now。
func (e *Engine) activeScheduleWindowAt(now time.Time) *ScheduleWindow {
	e.settingsMu.RLock()
	ws := e.settings.ScheduleWindows
	e.settingsMu.RUnlock()
	return activeScheduleWindow(ws, now)
}

// schedulePauseActive 报告当前是否处于暂停窗口（schedule/Add/Retry 用）。
// 状态由 applyScheduleAt 维护（节拍/设置变更/启动时），不在这里重新读时钟，
// 保证与暂停/恢复动作使用的是同一个时刻。
func (e *Engine) schedulePauseActive() bool {
	e.schedMu.Lock()
	defer e.schedMu.Unlock()
	return e.schedPauseOn
}

func (e *Engine) setSchedulePauseState(on bool) {
	e.schedMu.Lock()
	e.schedPauseOn = on
	e.schedMu.Unlock()
}

// scheduleBaseGlobalRate 返回基础全局限速（手动 SetGlobalRate > 构造配置 > settings.globalRate）。
func (e *Engine) scheduleBaseGlobalRate() int64 {
	e.settingsMu.RLock()
	base := e.baseGlobalRate
	s := e.settings
	e.settingsMu.RUnlock()
	if base == 0 && s.GlobalRate != nil {
		base = *s.GlobalRate
	}
	return base
}

// applyScheduleAt 在 now 时刻应用分时计划：更新全局限速，并在暂停窗口开始/结束时
// 暂停/恢复由调度器暂停的任务（不碰用户手动暂停/取消的任务）。
func (e *Engine) applyScheduleAt(now time.Time) {
	e.schedRunMu.Lock()
	defer e.schedRunMu.Unlock()
	win := e.activeScheduleWindowAt(now)
	pause := win != nil && win.Pause
	e.setSchedulePauseState(pause)
	rate := e.scheduleBaseGlobalRate()
	if win != nil && win.Rate > 0 {
		rate = win.Rate
	}
	e.setGlobalRateRaw(rate)
	if pause {
		e.pauseForScheduleWindow()
		return
	}
	e.resumeFromScheduleWindow()
	// 暂停窗口结束：把排队中的任务放出来（startAt 到点由 schedule 内部处理）
	e.schedule()
}

func (e *Engine) pauseForScheduleWindow() {
	ids := make([]string, 0)
	for _, v := range e.ListViews() {
		if v.Status == StatusDownloading || v.Status == StatusQueued {
			ids = append(ids, v.ID)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		ts := e.get(id)
		if ts == nil {
			continue
		}
		ts.mu.Lock()
		st := ts.task.Status
		ts.mu.Unlock()
		if st != StatusDownloading && st != StatusQueued {
			continue
		}
		if err := e.pauseTask(id); err == nil {
			e.schedMu.Lock()
			if e.schedPaused == nil {
				e.schedPaused = map[string]bool{}
			}
			e.schedPaused[id] = true
			e.schedMu.Unlock()
		}
	}
}

func (e *Engine) resumeFromScheduleWindow() {
	e.schedMu.Lock()
	ids := make([]string, 0, len(e.schedPaused))
	for id := range e.schedPaused {
		ids = append(ids, id)
	}
	e.schedPaused = nil
	e.schedMu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		ts := e.get(id)
		if ts == nil {
			continue
		}
		ts.mu.Lock()
		st := ts.task.Status
		ts.mu.Unlock()
		// 只有仍处于暂停态（且不是用户手动改成的其它状态）才恢复；
		// 用户在窗口内手动暂停会从 schedPaused 移除（见 Pause），不会到这里。
		if st == StatusPaused {
			_ = e.resumeTask(id)
		}
	}
}

func (e *Engine) markSchedPaused(id string) {
	e.schedMu.Lock()
	if e.schedPaused == nil {
		e.schedPaused = map[string]bool{}
	}
	e.schedPaused[id] = true
	e.schedMu.Unlock()
}

func (e *Engine) clearSchedPaused(id string) {
	e.schedMu.Lock()
	if e.schedPaused != nil {
		delete(e.schedPaused, id)
	}
	e.schedMu.Unlock()
}

// startScheduleLoop 启动（或重置）分时计划的后台节拍；没有窗口时停止旧节拍。
func (e *Engine) startScheduleLoop() {
	e.schedMu.Lock()
	if e.schedStop != nil {
		close(e.schedStop)
		e.schedStop = nil
	}
	e.settingsMu.RLock()
	hasWindows := len(e.settings.ScheduleWindows) > 0
	e.settingsMu.RUnlock()
	if !hasWindows {
		e.schedMu.Unlock()
		return
	}
	stop := make(chan struct{})
	e.schedStop = stop
	e.schedMu.Unlock()
	go func() {
		// 15 秒足够覆盖分钟级窗口边界；窗口切换的精度为 15 秒。
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				e.applyScheduleAt(time.Now())
			}
		}
	}()
}

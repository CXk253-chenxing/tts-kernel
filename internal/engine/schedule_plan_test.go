package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestActiveScheduleWindow(t *testing.T) {
	wAll := ScheduleWindow{Start: "00:00", End: "24:00", Rate: 100}
	wNight := ScheduleWindow{Start: "22:00", End: "06:00", Days: []int{1}} // 周一 22:00–周二 06:00
	wDay := ScheduleWindow{Start: "09:00", End: "18:00", Days: []int{1, 2, 3, 4, 5}}
	at := func(y int, mo time.Month, d, h, mi int) time.Time {
		return time.Date(y, mo, d, h, mi, 0, 0, time.Local)
	}
	// 2027-01-04 是周一，2027-01-05 是周二
	if w := activeScheduleWindow([]ScheduleWindow{wAll}, at(2027, 1, 4, 12, 0)); w == nil || w.Rate != 100 {
		t.Fatalf("全天窗口未命中: %#v", w)
	}
	if w := activeScheduleWindow([]ScheduleWindow{wAll}, at(2027, 1, 4, 23, 59)); w == nil {
		t.Fatal("23:59 应命中全天窗口")
	}
	// 跨午夜：周一 23:00 命中，周二 05:00 仍命中（属于周一窗口），周二 07:00 不命中
	if w := activeScheduleWindow([]ScheduleWindow{wNight}, at(2027, 1, 4, 23, 0)); w == nil {
		t.Fatal("周一 23:00 应命中跨午夜窗口")
	}
	if w := activeScheduleWindow([]ScheduleWindow{wNight}, at(2027, 1, 5, 5, 0)); w == nil {
		t.Fatal("周二 05:00 应命中周一开始的跨午夜窗口")
	}
	if w := activeScheduleWindow([]ScheduleWindow{wNight}, at(2027, 1, 5, 7, 0)); w != nil {
		t.Fatal("周二 07:00 不应命中")
	}
	if w := activeScheduleWindow([]ScheduleWindow{wNight}, at(2027, 1, 5, 23, 0)); w != nil {
		t.Fatal("周二 23:00 不应命中（days 只有周一）")
	}
	// 普通窗口：周一 10:00 命中，周末不命中
	if w := activeScheduleWindow([]ScheduleWindow{wDay}, at(2027, 1, 4, 10, 0)); w == nil {
		t.Fatal("周一 10:00 应命中")
	}
	if w := activeScheduleWindow([]ScheduleWindow{wDay}, at(2027, 1, 9, 10, 0)); w != nil {
		t.Fatal("周六 10:00 不应命中")
	}
	// 边界：end 为开区间
	if w := activeScheduleWindow([]ScheduleWindow{wDay}, at(2027, 1, 4, 18, 0)); w != nil {
		t.Fatal("18:00 不应命中 [09:00,18:00)")
	}
	// 多个窗口：按配置顺序第一个命中
	w2 := []ScheduleWindow{{Start: "10:00", End: "11:00", Rate: 1}, {Start: "10:00", End: "12:00", Rate: 2}}
	if w := activeScheduleWindow(w2, at(2027, 1, 4, 10, 30)); w == nil || w.Rate != 1 {
		t.Fatalf("应按顺序命中第一个窗口: %#v", w)
	}
}

func TestNormalizeScheduleWindows(t *testing.T) {
	ws, err := normalizeScheduleWindows(`[{"start":"22:00","end":"06:00","days":[1,2,3],"rate":1048576},{"start":"12:00","end":"13:00","pause":true}]`)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 2 || ws[0].Rate != 1048576 || !ws[1].Pause {
		t.Fatalf("unexpected windows: %#v", ws)
	}
	for _, bad := range []string{
		`[{"start":"25:00","end":"06:00"}]`,
		`[{"start":"10:00","end":"10:00"}]`,
		`[{"start":"10:00","end":"11:00","days":[0]}]`,
		`[{"start":"10:00","end":"11:00","rate":-1}]`,
		`not-json`,
	} {
		if _, err := normalizeScheduleWindows(bad); err == nil {
			t.Fatalf("应拒绝非法窗口: %s", bad)
		}
	}
}

func TestScheduleWindowRateAppliedAndRestored(t *testing.T) {
	e := NewWithConfig(t.TempDir(), Config{GlobalRate: 5000}, nil)
	if err := e.SetSetting("scheduleWindows", `[{"start":"10:00","end":"11:00","rate":1000}]`); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2027, 1, 4, 0, 0, 0, 0, time.Local)
	e.applyScheduleAt(time.Date(2027, 1, 4, 10, 30, 0, 0, time.Local))
	if got := e.GlobalRate(); got != 1000 {
		t.Fatalf("窗口内全局限速应为 1000，got %d", got)
	}
	e.applyScheduleAt(time.Date(2027, 1, 4, 12, 0, 0, 0, time.Local))
	if got := e.GlobalRate(); got != 5000 {
		t.Fatalf("窗口外应恢复基础限速 5000，got %d", got)
	}
	// 手动 SetGlobalRate 成为新的基础限速，窗口结束后恢复到它
	e.SetGlobalRate(8000)
	e.applyScheduleAt(time.Date(2027, 1, 4, 10, 30, 0, 0, time.Local))
	if got := e.GlobalRate(); got != 1000 {
		t.Fatalf("窗口内应为 1000，got %d", got)
	}
	e.applyScheduleAt(time.Date(2027, 1, 4, 12, 0, 0, 0, time.Local))
	if got := e.GlobalRate(); got != 8000 {
		t.Fatalf("窗口外应恢复到手动基础限速 8000，got %d", got)
	}
	_ = day
}

func TestSchedulePauseWindowPausesAndResumes(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		select {
		case <-release:
			fmt.Fprint(w, "scheduled-payload")
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer releaseFn()
	dir := t.TempDir()
	e := NewWithConfig(dir, Config{}, nil)
	if err := e.SetSetting("scheduleWindows", `[{"start":"10:00","end":"11:00","pause":true}]`); err != nil {
		t.Fatal(err)
	}
	// 立即到暂停窗口（用固定时间直接应用，避免依赖当前钟点）
	e.applyScheduleAt(time.Date(2027, 1, 4, 10, 30, 0, 0, time.Local))
	task, err := e.Add(srv.URL+"/f.bin", Options{Dir: dir, Connections: 1})
	if err != nil {
		t.Fatal(err)
	}
	// 暂停窗口内 Add：任务应保持 queued，不发起请求
	deadline := time.Now().Add(2 * time.Second)
	for {
		if atomic.LoadInt32(&hits) != 0 {
			t.Fatal("暂停窗口内不应发起下载请求")
		}
		v := e.get(task.ID)
		v.mu.Lock()
		st := v.task.Status
		v.mu.Unlock()
		if st == StatusQueued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("暂停窗口内任务状态应为 queued，got %s", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 窗口结束：排队任务应被启动并完成
	e.applyScheduleAt(time.Date(2027, 1, 4, 12, 0, 0, 0, time.Local))
	releaseFn()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done, err := e.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
}

func TestSchedulePauseWindowDoesNotOverrideManualPause(t *testing.T) {
	dir := t.TempDir()
	e := NewWithConfig(dir, Config{}, nil)
	if err := e.SetSetting("scheduleWindows", `[{"start":"10:00","end":"11:00","pause":true}]`); err != nil {
		t.Fatal(err)
	}
	// 一个阻塞的服务器：任务下载中，随后由暂停窗口暂停
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
			fmt.Fprint(w, "x")
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer releaseFn()
	task, err := e.Add(srv.URL+"/f.bin", Options{Dir: dir, Connections: 1})
	if err != nil {
		t.Fatal(err)
	}
	// 等到任务处于 downloading
	deadline := time.Now().Add(2 * time.Second)
	for {
		ts := e.get(task.ID)
		ts.mu.Lock()
		st := ts.task.Status
		ts.mu.Unlock()
		if st == StatusDownloading {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("任务未进入 downloading: %s", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 进入暂停窗口：调度器暂停任务
	e.applyScheduleAt(time.Date(2027, 1, 4, 10, 30, 0, 0, time.Local))
	deadline = time.Now().Add(3 * time.Second)
	for {
		ts := e.get(task.ID)
		ts.mu.Lock()
		st := ts.task.Status
		ts.mu.Unlock()
		if st == StatusPaused {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("暂停窗口未暂停任务: %s", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 用户在窗口内手动暂停（清除调度器标记），窗口结束后不应自动恢复
	if err := e.Pause(task.ID); err != nil {
		t.Fatal(err)
	}
	e.applyScheduleAt(time.Date(2027, 1, 4, 12, 0, 0, 0, time.Local))
	time.Sleep(100 * time.Millisecond)
	ts := e.get(task.ID)
	ts.mu.Lock()
	st := ts.task.Status
	ts.mu.Unlock()
	if st != StatusPaused {
		t.Fatalf("用户手动暂停的任务不应被窗口结束自动恢复，got %s", st)
	}
	// 用户手动 Resume 后可完成
	releaseFn()
	if err := e.Resume(task.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done, err := e.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
}

func TestScheduleWindowSettingsPersistAndClear(t *testing.T) {
	dir := t.TempDir()
	e := NewWithConfig(dir, Config{}, nil)
	if err := e.SetSetting("scheduleWindows", `[{"start":"22:00","end":"06:00","rate":123456}]`); err != nil {
		t.Fatal(err)
	}
	raw := e.SettingsView()["settings"].(map[string]any)
	ws, ok := raw["scheduleWindows"].([]ScheduleWindow)
	if !ok || len(ws) != 1 || ws[0].Rate != 123456 {
		t.Fatalf("SettingsView 未包含 scheduleWindows: %#v", raw["scheduleWindows"])
	}
	// 重新加载：持久化生效
	e2 := NewWithConfig(dir, Config{}, nil)
	raw2 := e2.SettingsView()["settings"].(map[string]any)
	ws2, ok := raw2["scheduleWindows"].([]ScheduleWindow)
	if !ok || len(ws2) != 1 || ws2[0].Start != "22:00" {
		t.Fatalf("重启后未恢复 scheduleWindows: %#v", raw2["scheduleWindows"])
	}
	if err := e2.UnsetSetting("scheduleWindows"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e2.SettingsView()["settings"].(map[string]any)["scheduleWindows"]; ok {
		t.Fatal("unset 后不应再显示 scheduleWindows")
	}
	if !strings.Contains(fmt.Sprint(SupportedSettings()["scheduleWindows"].Type), "windows") {
		t.Fatal("SupportedSettings 缺少 scheduleWindows 类型")
	}
}

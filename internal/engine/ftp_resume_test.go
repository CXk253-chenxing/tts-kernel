package engine

import (
	"os"
	"path/filepath"
	"testing"
)

// 多连接 FTP 的 .part 会预分配到全长：大小 == Total 不代表已完成；
// 但 .part 缺失或被截断时，旧 Segments 进度不可信，必须整体重下。
func TestFTPPartResumeInvalid(t *testing.T) {
	dir := t.TempDir()
	part := filepath.Join(dir, "file.part")

	// 1) 缺失 → 失效
	if !ftpPartResumeInvalid(part, 1024) {
		t.Fatal("缺失的 .part 应判为失效")
	}
	// 2) 非普通文件（目录）→ 失效
	dirAsPart := filepath.Join(dir, "dir.part")
	if err := os.Mkdir(dirAsPart, 0o755); err != nil {
		t.Fatal(err)
	}
	if !ftpPartResumeInvalid(dirAsPart, 1024) {
		t.Fatal("目录 .part 应判为失效")
	}
	// 3) 预分配到全长（即使内容是稀疏的）→ 不失效（完成与否看 Segments）
	if err := os.WriteFile(part, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(part, os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1024); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if ftpPartResumeInvalid(part, 1024) {
		t.Fatal("预分配到全长的 .part 不应被判为失效（不能按大小判断完成）")
	}
	// 4) 被截断（小于 Total）→ 失效
	if err := os.Truncate(part, 100); err != nil {
		t.Fatal(err)
	}
	if !ftpPartResumeInvalid(part, 1024) {
		t.Fatal("被截断的 .part 应判为失效")
	}
	// 5) Total 未知（<=0）时只校验存在性
	if err := os.Truncate(part, 100); err != nil {
		t.Fatal(err)
	}
	if ftpPartResumeInvalid(part, 0) {
		t.Fatal("Total 未知时存在的普通文件不应判为失效")
	}
}

// 端到端回归：多连接 FTP 任务中断后删除 .part（模拟取消/清理后重试），
// 再恢复必须重下全部分片，不能因为 Segments 都标记完成而写出损坏文件。
func TestFTPMultiResumeAfterPartDeleted(t *testing.T) {
	payload := makePayload(2 << 20)
	addr, stop := startFTPServer(t, map[string][]byte{"/resume.bin": payload})
	defer stop()
	stateDir := t.TempDir()
	dir := t.TempDir()
	eng := New(stateDir, nil)
	task, err := eng.Add("ftp://user:pass@"+addr+"/resume.bin", Options{
		Dir: dir, Connections: 4, MinSegmentSize: 256 << 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if len(done.Segments) < 2 {
		t.Fatalf("应为多连接分片任务，segments=%d", len(done.Segments))
	}
	// 模拟状态：任务停在暂停/失败态且带旧 Segments，但 .part 被删（预分配文件不在）。
	ts := eng.get(task.ID)
	if ts == nil {
		t.Fatal("task missing")
	}
	finalPath := filepath.Join(dir, done.Name)
	partPath := finalPath + ".part"
	_ = os.Remove(finalPath)
	_ = os.Remove(partPath)
	ts.mu.Lock()
	ts.task.Status = StatusPaused
	ts.task.Downloaded = int64(len(payload))
	ts.task.Segments = PlanSegments(int64(len(payload)), 8, 256<<10)
	for i := range ts.task.Segments {
		ts.task.Segments[i].Done = ts.task.Segments[i].SegmentTotal()
		ts.task.Segments[i].Complete = true
	}
	ts.done = int64(len(payload))
	ts.mu.Unlock()

	if err := eng.Resume(task.ID); err != nil {
		t.Fatal(err)
	}
	done2, err := eng.Wait(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done2.Status != StatusCompleted {
		t.Fatalf("resume status=%s err=%s", done2.Status, done2.Error)
	}
	got, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatal(err)
	}
	if shaOf(got) != shaOf(payload) {
		t.Fatalf("恢复后内容损坏（len=%d want %d）", len(got), len(payload))
	}
}

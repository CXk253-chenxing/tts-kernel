package engine

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// TestResolveOnlyRecursiveFTP：只解析（不下载）也要支持 FTP 目录树，并给出 relDir，
// 与 ExpandAdd 的展开规则保持一致（否则插件的 chunk_download_resolve 对目录树永远返回 0 条）。
func TestResolveOnlyRecursiveFTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	files := map[string][]byte{
		"/t/a.txt":     []byte("alpha"),
		"/t/sub/b.txt": []byte("beta"),
		"/t/skip.log":  []byte("log"),
	}
	srv := startFakeFTPServer(t, files)
	eng := New(t.TempDir(), nil)

	items, err := eng.ResolveOnly(ctx, "ftp://user:pass@"+srv.addr()+"/t/", Options{Recursive: true, MaxDepth: 2})
	if err != nil {
		t.Fatalf("ResolveOnly FTP 目录树: %v", err)
	}
	if len(items) == 0 {
		t.Fatal("FTP 目录树解析结果为空")
	}
	var gotA, gotB bool
	for _, it := range items {
		switch {
		case strings.HasSuffix(it.URL, "/t/a.txt"):
			gotA = true
			if it.RelDir != "" {
				t.Errorf("根目录文件不应有 relDir，got %q", it.RelDir)
			}
		case strings.HasSuffix(it.URL, "/t/sub/b.txt"):
			gotB = true
			if it.RelDir != "sub" {
				t.Errorf("子目录文件 relDir 应为 sub，got %q", it.RelDir)
			}
		}
	}
	if !gotA || !gotB {
		t.Fatalf("缺少文件：a=%v b=%v items=%+v", gotA, gotB, items)
	}

	// 不带 recursive、也不是目录 URL（无结尾 /）→ 不展开，交给解析器/直链逻辑
	plain, err := eng.ResolveOnly(ctx, "ftp://user:pass@"+srv.addr()+"/t/a.txt", Options{})
	if err != nil || len(plain) != 0 {
		t.Fatalf("单文件 URL 不应展开：items=%+v err=%v", plain, err)
	}
}

// TestResolveOnlyRecursiveHTTP：HTTP 同 host 递归（只解析），子目录映射到 relDir。
func TestResolveOnlyRecursiveHTTP(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/d/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/d/":
			w.Header().Set("content-type", "text/html")
			fmt.Fprint(w, `<html><body><a href="root.bin">root</a><a href="sub/">sub</a><a href="https://other.example/x.bin">外域</a></body></html>`)
		case "/d/sub/":
			w.Header().Set("content-type", "text/html")
			fmt.Fprint(w, `<html><body><a href="inner.bin">inner</a></body></html>`)
		case "/d/root.bin", "/d/sub/inner.bin":
			w.Header().Set("content-type", "application/octet-stream")
			fmt.Fprint(w, "payload")
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	items, err := eng.ResolveOnly(ctx, srv.URL+"/d/", Options{Recursive: true, MaxDepth: 2})
	if err != nil {
		t.Fatalf("ResolveOnly HTTP 递归: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("应解析出 2 个同 host 文件（外域排除），got %d: %+v", len(items), items)
	}
	var rootRel, innerRel string
	for _, it := range items {
		if strings.Contains(it.URL, "other.example") {
			t.Fatalf("外域链接不应出现在结果里：%s", it.URL)
		}
		if strings.HasSuffix(it.URL, "/d/root.bin") {
			rootRel = it.RelDir
		}
		if strings.HasSuffix(it.URL, "/d/sub/inner.bin") {
			innerRel = it.RelDir
		}
	}
	if rootRel != "" {
		t.Errorf("根目录文件 relDir 应为空，got %q", rootRel)
	}
	if innerRel != "sub" {
		t.Errorf("子目录文件 relDir 应为 sub，got %q", innerRel)
	}

	// recursive=false → 不展开
	none, err := eng.ResolveOnly(ctx, srv.URL+"/d/", Options{})
	if err != nil || len(none) != 0 {
		t.Fatalf("未开启 recursive 不应展开：items=%+v err=%v", none, err)
	}
}

// TestApplyCategoryToDirNested：分类目录支持多级相对路径，且绝不逃逸出下载目录。
func TestApplyCategoryToDirNested(t *testing.T) {
	base := filepath.Join(string(filepath.Separator), "tmp", "dl")
	cases := []struct {
		category string
		want     string
	}{
		{"Videos", filepath.Join(base, "Videos")},
		{"Videos/4K", filepath.Join(base, "Videos", "4K")},
		{"Videos\\4K", filepath.Join(base, "Videos", "4K")},
		{" Videos / 4K ", filepath.Join(base, "Videos", "4K")},
	}
	for _, c := range cases {
		got := applyCategoryToDir(base, Options{Category: c.category}, "x.mp4")
		if got != c.want {
			t.Errorf("category=%q → %q，期望 %q", c.category, got, c.want)
		}
	}
	// 逃逸尝试：结果必须仍在 base 之内
	for _, bad := range []string{"../escape", "a/../../escape", "/abs", "..", `..\win`} {
		got := applyCategoryToDir(base, Options{Category: bad}, "x.mp4")
		rel, err := filepath.Rel(base, got)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			t.Errorf("category=%q 逃逸出目录：%q（rel=%q err=%v）", bad, got, rel, err)
		}
	}
	// autoClassify
	got := applyCategoryToDir(base, Options{AutoClassify: true}, "movie.mkv")
	if got != filepath.Join(base, "Videos") {
		t.Errorf("autoClassify 应落到 Videos，got %q", got)
	}
}

// TestSanitizeNameLengthCap：超长文件名（URL/解析器给出）必须截到 255 字节内并保留扩展名、保持合法 UTF-8。
func TestSanitizeNameLengthCap(t *testing.T) {
	long := strings.Repeat("字", 200) + ".mp4" // 600+ 字节
	got := sanitizeName(long)
	if got == "" {
		t.Fatal("超长名不应被清空")
	}
	if len(got) > 255 {
		t.Fatalf("长度未截断：%d 字节", len(got))
	}
	if !strings.HasSuffix(got, ".mp4") {
		t.Errorf("扩展名应保留：%q", got)
	}
	if !utf8.ValidString(got) {
		t.Errorf("截断后不是合法 UTF-8：%q", got)
	}
	// ASCII 超长
	longASCII := strings.Repeat("a", 400) + ".tar.gz"
	got2 := sanitizeName(longASCII)
	if len(got2) > 255 || !strings.HasSuffix(got2, ".gz") {
		t.Errorf("ASCII 超长名截断异常：len=%d %q", len(got2), got2)
	}
	// 正常长度不受影响
	if sanitizeName("normal-name.zip") != "normal-name.zip" {
		t.Error("正常文件名不应被改动")
	}
}

// TestReserveNameKeepsLengthCap：重名追加 " (n)" 后仍不得超过 255 字节。
func TestReserveNameKeepsLengthCap(t *testing.T) {
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	name := strings.Repeat("b", 250) + ".zip" // 254 字节
	if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := &taskState{task: Task{ID: "t1", Dir: dir, Name: name}, doneCh: make(chan struct{})}
	got := eng.reserveName(ts)
	if len(got) > 255 {
		t.Fatalf("reserveName 结果超长：%d 字节 %q", len(got), got)
	}
	if got == name {
		t.Fatalf("同名文件已存在时应改名，got %q", got)
	}
}

// TestLoadStatesResetsSeeding：内核重启后后台自动做种已不存在，seeding 必须复位，
// 否则插件会一直显示「后台自动做种中」。
func TestLoadStatesResetsSeeding(t *testing.T) {
	stateDir := t.TempDir()
	task := Task{
		ID: "dl_seed1", URL: "magnet:?xt=urn:btih:deadbeef", Dir: t.TempDir(), Name: "x.bin",
		Status: StatusCompleted, Total: 10, Downloaded: 10,
		Seeding: true, PostStatus: "已下载",
	}
	raw, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, task.ID+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	eng := New(stateDir, nil)
	ts := eng.get(task.ID)
	if ts == nil {
		t.Fatal("任务应从状态目录恢复")
	}
	if ts.task.Seeding {
		t.Error("重启后 Seeding 应复位为 false")
	}
	if ts.task.SeedingDone != nil {
		t.Error("重启后 SeedingDone 应为 nil（既没在做种也没正常结束）")
	}
	if !strings.Contains(ts.task.PostStatus, "后台自动做种已停止") {
		t.Errorf("PostStatus 应记录做种已停止，got %q", ts.task.PostStatus)
	}
}

// TestPostProcessFailureKeepsCompleted：后处理（脚本/webhook）失败不能把已下载完成的任务标成 failed，
// 否则 wait/status 报失败，retry 还会把已下好的文件重下一次（改名成 "name (1)"）。
func TestPostProcessFailureKeepsCompleted(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 64*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	script := filepath.Join(dir, "fail.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	eng := New(t.TempDir(), nil)
	task, err := eng.Add(srv.URL+"/f.bin", Options{Dir: dir, Name: "f.bin", PostScript: script})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	final, werr := eng.Wait(ctx, task.ID)
	if werr != nil {
		t.Fatal(werr)
	}
	if final.Status != StatusCompleted {
		t.Fatalf("后处理失败不应改变下载状态，got %s (error=%q)", final.Status, final.Error)
	}
	if !strings.Contains(final.PostStatus, "后处理失败") {
		t.Fatalf("PostStatus 应记录后处理失败，got %q", final.PostStatus)
	}
	if _, err := os.Stat(filepath.Join(dir, "f.bin")); err != nil {
		t.Fatalf("已下载文件应保留: %v", err)
	}
}

// TestCategoryReReservesName：分类目录在下载开始时未知，换目录后必须重新预留名字，
// 否则新任务会与已在分类目录里的同名文件撞名并覆盖。
func TestCategoryReReservesName(t *testing.T) {
	payload := []byte("classified-payload")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	opts := Options{Dir: dir, Name: "same.mkv", AutoClassify: true}
	// 第一个任务先下完并落到 Videos/same.bin
	first, err := eng.Add(srv.URL+"/same.mkv", opts)
	if err != nil {
		t.Fatal(err)
	}
	if f, werr := eng.Wait(ctx, first.ID); werr != nil || f.Status != StatusCompleted {
		t.Fatalf("first task failed: %+v err=%v", f, werr)
	}
	// 第二个同名任务：开始时目录里还没有 same.bin（它在 Videos/ 里），必须被改成 same (1).bin
	second, err := eng.Add(srv.URL+"/same.mkv", opts)
	if err != nil {
		t.Fatal(err)
	}
	final2, werr := eng.Wait(ctx, second.ID)
	if werr != nil || final2.Status != StatusCompleted {
		t.Fatalf("second task failed: %+v err=%v", final2, werr)
	}
	if final2.Name == "same.mkv" {
		t.Fatalf("第二个同名任务应改名，got %q", final2.Name)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "Videos"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("Videos 下应有 2 个文件（不能覆盖），got %d", len(entries))
	}
	for _, e := range entries {
		b, rerr := os.ReadFile(filepath.Join(dir, "Videos", e.Name()))
		if rerr != nil || string(b) != string(payload) {
			t.Fatalf("文件 %s 内容异常: %q err=%v", e.Name(), b, rerr)
		}
	}
}

// TestRemoveDuringDownloadDoesNotResurrect：下载中被 remove 后，任务收尾的 saveState 不能把状态文件写回去
// （否则内核重启后任务复活、插件也可能收到已移除任务的终态事件）。
func TestRemoveDuringDownloadDoesNotResurrect(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-length", "1048576")
		w.WriteHeader(200)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-release // 卡住下载，制造「下载中 remove」
	}))
	defer srv.Close()
	defer close(release)

	stateDir := t.TempDir()
	dir := t.TempDir()
	eng := New(stateDir, nil)
	task, err := eng.Add(srv.URL+"/slow.bin", Options{Dir: dir, Name: "slow.bin", Connections: 1})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("下载未开始")
	}
	if err := eng.RemoveResult(task.ID); err != nil {
		t.Fatalf("RemoveResult: %v", err)
	}
	// 释放服务端，让下载 goroutine 走完收尾（会尝试 saveState / emitEvent）
	release <- struct{}{}
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(stateDir, task.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("已移除任务的状态文件不应被重新写回: err=%v", err)
	}
	if eng.get(task.ID) != nil {
		t.Fatal("已移除任务不应回到任务表")
	}
}

// TestExtractOwnedFlag：只有本次解压新建的目录才标记 ExtractedOwned（插件据此决定能否整目录删除）。
func TestExtractOwnedFlag(t *testing.T) {
	base := t.TempDir()
	// 默认解压目录（不存在）→ owned
	zipPath := filepath.Join(base, "pkg.zip")
	writeStoredZip(t, zipPath, map[string]string{"a.txt": "aaa"})
	task := Task{ID: "t1", Dir: base, Name: "pkg.zip", Options: Options{AutoExtract: true}}
	ex, status, err := RunPostProcess(context.Background(), &task)
	if err != nil {
		t.Fatalf("RunPostProcess: %v (%s)", err, status)
	}
	if !task.ExtractedOwned || ex != filepath.Join(base, "pkg") {
		t.Fatalf("默认解压目录应 owned=true，got owned=%v dir=%q", task.ExtractedOwned, ex)
	}
	// 预存在目录（extractDir 指向已有文件夹）→ not owned
	shared := filepath.Join(base, "shared")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	zipPath2 := filepath.Join(base, "pkg2.zip")
	writeStoredZip(t, zipPath2, map[string]string{"b.txt": "bbb"})
	task2 := Task{ID: "t2", Dir: base, Name: "pkg2.zip", Options: Options{AutoExtract: true, ExtractDir: "shared"}}
	if _, status, err := RunPostProcess(context.Background(), &task2); err != nil {
		t.Fatalf("RunPostProcess2: %v (%s)", err, status)
	}
	if task2.ExtractedOwned {
		t.Fatal("复用预存在目录时 ExtractedOwned 必须为 false")
	}
	if _, err := os.Stat(filepath.Join(shared, "keep.txt")); err != nil {
		t.Fatalf("预存在目录里的原有文件应保留: %v", err)
	}
}

// TestPostScriptRunsBeforeExtractDelete：extractDelete 时脚本仍应拿到原压缩包（TTS_FILE 存在）。
func TestPostScriptRunsBeforeExtractDelete(t *testing.T) {
	base := t.TempDir()
	zipPath := filepath.Join(base, "bundle.zip")
	writeStoredZip(t, zipPath, map[string]string{"hello.txt": "hi"})
	marker := filepath.Join(base, "marker.txt")
	script := filepath.Join(base, "check.sh")
	body := fmt.Sprintf("#!/bin/sh\nif [ -f \"$TTS_FILE\" ]; then echo exists > %q; else echo missing > %q; fi\necho \"$TTS_EXTRACTED_DIR\" >> %q\n", marker, marker, marker)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	task := Task{ID: "t-script", Dir: base, Name: "bundle.zip", Options: Options{
		AutoExtract: true, ExtractDelete: true, PostScript: script,
	}}
	_, status, err := RunPostProcess(context.Background(), &task)
	if err != nil {
		t.Fatalf("RunPostProcess: %v (%s)", err, status)
	}
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) < 1 || lines[0] != "exists" {
		t.Fatalf("脚本执行时原压缩包应仍存在（extractDelete 应在脚本之后），got %q", b)
	}
	if len(lines) < 2 || lines[1] != filepath.Join(base, "bundle") {
		t.Fatalf("TTS_EXTRACTED_DIR 应指向解压目录，got %q", b)
	}
	if _, err := os.Stat(zipPath); !os.IsNotExist(err) {
		t.Fatalf("extractDelete 之后原压缩包应被删除: err=%v", err)
	}
}

// TestRunPostProcessSkipsDirArchive：BT 任务名可能以 .zip 结尾但实际是目录，不能当压缩包去解。
func TestRunPostProcessSkipsDirArchive(t *testing.T) {
	base := t.TempDir()
	dirTask := filepath.Join(base, "folder.zip")
	if err := os.MkdirAll(dirTask, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirTask, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := Task{ID: "t-dir", Dir: base, Name: "folder.zip", Options: Options{AutoExtract: true}}
	ex, status, err := RunPostProcess(context.Background(), &task)
	if err != nil {
		t.Fatalf("目录任务不应报错: %v (%s)", err, status)
	}
	if ex != "" {
		t.Fatalf("目录任务不应解压，got extractedDir=%q", ex)
	}
}

// writeStoredZip 写一个 store（不压缩）的 zip 测试包。
func writeStoredZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, content := range files {
		w, werr := zw.Create(name)
		if werr != nil {
			t.Fatal(werr)
		}
		if _, werr = w.Write([]byte(content)); werr != nil {
			t.Fatal(werr)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestAutoSeedActuallyUploads：AutoSeed 只设 NoUpload=false 而 cfg.Seed=false 时 anacrolix 不会上传（seeding() 为 false），
// 后台「做种」其实一个字节都传不出去。这里让另一个内核实例直接从做种中的 AutoSeed 任务下载，验证真的能上传。
func TestAutoSeedActuallyUploads(t *testing.T) {
	torrentURL, peerAddr := startManageTestSeeder(t)

	// 给做种方挑一个固定监听端口，方便下载方用 BTPeers 直连
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	dirA := t.TempDir()
	engA := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	taskA, err := engA.Add(torrentURL, Options{
		Dir:          dirA,
		BTPeers:      []string{peerAddr},
		AutoSeed:     true,
		BTSeedTimeMs: 30000,
		BTSeedRatio:  100,
		BTListenPort: port,
	})
	if err != nil {
		t.Fatal(err)
	}
	doneA, werr := engA.Wait(ctx, taskA.ID)
	if werr != nil || doneA.Status != StatusCompleted {
		t.Fatalf("A 下载失败: %+v err=%v", doneA, werr)
	}
	t.Cleanup(func() { _ = engA.RemoveResult(taskA.ID) })

	// 等后台做种起来（Seeding=true 且 client 已开始监听）
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, _ := engA.BTStats(taskA.ID, false)
		if st != nil && st.Seeding {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("AutoSeed 后台做种未启动")
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)

	// 下载方 B：不配任何外部 seeder，只连 A 的做种端口
	dirB := t.TempDir()
	engB := New(t.TempDir(), nil)
	ctxB, cancelB := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelB()
	taskB, err := engB.Add(torrentURL, Options{
		Dir:          dirB,
		BTPeers:      []string{fmt.Sprintf("127.0.0.1:%d", port)},
		BTListenPort: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	doneB, werr := engB.Wait(ctxB, taskB.ID)
	if werr != nil || doneB.Status != StatusCompleted {
		t.Fatalf("B 从 AutoSeed 做种方下载失败（说明做种方没有真正上传）: status=%s err=%s werr=%v", doneB.Status, doneB.Error, werr)
	}
	// 内容应与 A 下载到的一致
	aBytes, err := os.ReadFile(filepath.Join(dirA, "manage-payload.bin"))
	if err != nil {
		t.Fatal(err)
	}
	bBytes, err := os.ReadFile(filepath.Join(dirB, "manage-payload.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(aBytes, bBytes) {
		t.Fatalf("B 下载内容与 A 不一致（len %d vs %d）", len(bBytes), len(aBytes))
	}
}

// TestSeedOnlyMarksProgressAndSeeding：seedOnly 直接对已有文件做种时，进度应为 100%（done=total）、
// 且 seeding 标记可见（前台做种），到期后正常 completed。
func TestSeedOnlyMarksProgressAndSeeding(t *testing.T) {
	torrentURL, peerAddr := startManageTestSeeder(t)

	// 先正常下载一份完整文件
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	first, err := eng.Add(torrentURL, Options{Dir: dir, BTPeers: []string{peerAddr}})
	if err != nil {
		t.Fatal(err)
	}
	if f, werr := eng.Wait(ctx, first.ID); werr != nil || f.Status != StatusCompleted {
		t.Fatalf("首次下载失败: %+v err=%v", f, werr)
	}
	if err := eng.RemoveResult(first.ID); err != nil {
		t.Fatal(err)
	}

	// seedOnly：不下载，直接对已有文件做种（800ms 后到期）
	seed, err := eng.Add(torrentURL, Options{
		Dir: dir, BTPeers: []string{peerAddr},
		SeedOnly: true, BTSeed: true, BTSeedTimeMs: 800,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 做种期间应能看到 Seeding=true 且 Done==Total
	sawSeeding := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, v := range eng.ListViews() {
			if v.ID != seed.ID {
				continue
			}
			if v.Seeding {
				sawSeeding = true
			}
			if v.Seeding && v.Total > 0 && v.Done != v.Total {
				t.Fatalf("seedOnly 做种期间进度应为 100%%：done=%d total=%d", v.Done, v.Total)
			}
		}
		if sawSeeding {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	final, werr := eng.Wait(ctx, seed.ID)
	if werr != nil || final.Status != StatusCompleted {
		t.Fatalf("seedOnly 任务未正常完成: %+v err=%v", final, werr)
	}
	if !sawSeeding {
		t.Fatal("seedOnly 做种期间应标记 seeding=true")
	}
	for _, v := range eng.ListViews() {
		if v.ID == seed.ID && v.Total > 0 && v.Done != v.Total {
			t.Fatalf("seedOnly 完成后进度应为 100%%：done=%d total=%d", v.Done, v.Total)
		}
	}
}

// TestPlaylistWithoutYTDLPErrors：显式要求 playlist/netdisk 解析但没装 yt-dlp 时必须报错，
// 不能静默回退去下载页面 HTML（否则用户以为下到了视频/网盘文件）。
func TestPlaylistWithoutYTDLPErrors(t *testing.T) {
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opts := Options{Playlist: true, Resolver: "auto", ResolverPath: "/nonexistent/yt-dlp"}
	if _, err := eng.ResolveOnly(ctx, "https://www.youtube.com/playlist?list=PL123", opts); err == nil {
		t.Fatal("playlist 解析缺少 yt-dlp 应报错")
	} else if !strings.Contains(err.Error(), "需要 yt-dlp") {
		t.Fatalf("错误信息应提示安装 yt-dlp，got %v", err)
	}
	// 非显式 playlist/netdisk：自动识别未装 yt-dlp 时仍应静默回退（不解析）
	items, err := eng.ResolveOnly(ctx, "https://www.youtube.com/watch?v=abc", Options{Resolver: "auto", ResolverPath: "/nonexistent/yt-dlp"})
	if err != nil || len(items) != 0 {
		t.Fatalf("自动模式未装 yt-dlp 应静默回退：items=%+v err=%v", items, err)
	}
}

// TestTerminalEventBeforeWaitReturns：Wait 返回时终态事件必须已经广播（先 saveState → emit → close(doneCh)）。
// 之前 close(doneCh) 在前，CLI `--json` 会在事件发出前退出而丢掉终态事件，消费方也会在 done 之后才看到 state。
func TestTerminalEventBeforeWaitReturns(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-length", "5")
		_, _ = w.Write([]byte("hello"))
	}))
	defer srv.Close()
	var mu sync.Mutex
	var states []Status
	eng := NewWithConfig(t.TempDir(), Config{}, func(ev Event) {
		if ev.Type == "state" {
			mu.Lock()
			states = append(states, ev.Status)
			mu.Unlock()
		}
	})
	task, err := eng.Add(srv.URL+"/a.bin", Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done, werr := eng.Wait(ctx, task.ID)
	if werr != nil || done.Status != StatusCompleted {
		t.Fatalf("wait failed: %+v err=%v", done, werr)
	}
	mu.Lock()
	got := append([]Status(nil), states...)
	mu.Unlock()
	found := false
	for _, s := range got {
		if s == StatusCompleted {
			found = true
		}
	}
	if !found {
		t.Fatalf("Wait 返回时应已广播 completed 状态事件，实际事件=%v", got)
	}
}

// TestWaitWaitsForPostProcessing：后处理（解压/脚本/webhook）完成前，Wait 不应返回终态。
func TestWaitWaitsForPostProcessing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-length", "5")
		_, _ = w.Write([]byte("hello"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	script := filepath.Join(dir, "slow.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	task, err := eng.Add(srv.URL+"/f.bin", Options{Dir: dir, Name: "f.bin", PostScript: script})
	if err != nil {
		t.Fatal(err)
	}
	done, werr := eng.Wait(ctx, task.ID)
	if werr != nil {
		t.Fatal(werr)
	}
	elapsed := time.Since(start)
	if elapsed < 900*time.Millisecond {
		t.Fatalf("Wait 在后处理完成前就返回了（%s）", elapsed)
	}
	if done.PostProcessing {
		t.Fatal("Wait 返回时 PostProcessing 应为 false")
	}
	if !strings.Contains(done.PostStatus, "脚本执行成功") {
		t.Fatalf("Wait 返回时 PostStatus 应已就绪，got %q", done.PostStatus)
	}
}

// TestExtractDirAncestorSymlinkRejected：extractDir 路径中的符号链接祖先不能把解压引到任务目录之外。
func TestExtractDirAncestorSymlinkRejected(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "dl")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skipf("无法创建符号链接: %v", err)
	}
	zipPath := filepath.Join(base, "pkg.zip")
	writeStoredZip(t, zipPath, map[string]string{"pwn.txt": "pwned"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := os.ReadFile(zipPath)
		w.Header().Set("content-length", fmt.Sprint(len(b)))
		_, _ = w.Write(b)
	}))
	defer srv.Close()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	task, err := eng.Add(srv.URL+"/pkg.zip", Options{Dir: dir, Name: "pkg.zip", AutoExtract: true, ExtractDir: "link/sub"})
	if err != nil {
		t.Fatal(err)
	}
	done, werr := eng.Wait(ctx, task.ID)
	if werr != nil {
		t.Fatal(werr)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("下载本身应完成（后处理失败只记 postStatus），got %s", done.Status)
	}
	if !strings.Contains(done.PostStatus, "不安全") {
		t.Fatalf("PostStatus 应记录解压目录不安全，got %q", done.PostStatus)
	}
	if _, err := os.Stat(filepath.Join(outside, "sub", "pwn.txt")); !os.IsNotExist(err) {
		t.Fatalf("文件不应被写到任务目录之外: err=%v", err)
	}
}

// TestExtractRefusesOverwriteExisting：解压不能覆盖预先存在的普通文件。
func TestExtractRefusesOverwriteExisting(t *testing.T) {
	base := t.TempDir()
	zipPath := filepath.Join(base, "pkg.zip")
	writeStoredZip(t, zipPath, map[string]string{"victim.txt": "OVERWRITTEN"})
	dest := filepath.Join(base, "dest")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(dest, "victim.txt")
	if err := os.WriteFile(victim, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := AutoExtractArchive(zipPath, dest); err == nil {
		t.Fatal("覆盖已存在文件应被拒绝")
	}
	b, _ := os.ReadFile(victim)
	if string(b) != "original" {
		t.Fatalf("原有文件内容不应被改动: %q", b)
	}
}

// TestExtractTarAllowsSafeRelativeSymlink：包内相对符号链接（Node 发行包 bin/npm 这种）应允许，
// 但逃逸/绝对链接仍拒绝。
func TestExtractTarAllowsSafeRelativeSymlink(t *testing.T) {
	base := t.TempDir()
	mk := func(path string, linkName string) string {
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		tw := tar.NewWriter(f)
		_ = tw.WriteHeader(&tar.Header{Name: "lib/", Typeflag: tar.TypeDir, Mode: 0o755})
		_ = tw.WriteHeader(&tar.Header{Name: "lib/npm.js", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3})
		_, _ = tw.Write([]byte("abc"))
		_ = tw.WriteHeader(&tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0o755})
		_ = tw.WriteHeader(&tar.Header{Name: "bin/npm", Typeflag: tar.TypeSymlink, Linkname: linkName, Mode: 0o777})
		_ = tw.Close()
		_ = f.Close()
		return path
	}
	safe := mk(filepath.Join(base, "safe.tar"), "../lib/npm.js")
	out := filepath.Join(base, "safe_out")
	ex, err := AutoExtractArchive(safe, out)
	if err != nil {
		t.Fatalf("包内相对符号链接应允许: %v", err)
	}
	link, lerr := os.Readlink(filepath.Join(ex, "bin", "npm"))
	if lerr != nil || link != "../lib/npm.js" {
		t.Fatalf("符号链接不符: %q err=%v", link, lerr)
	}
	escape := mk(filepath.Join(base, "escape.tar"), "../../etc/passwd")
	if _, err := AutoExtractArchive(escape, filepath.Join(base, "escape_out")); err == nil {
		t.Fatal("逃逸的符号链接应被拒绝")
	}
}

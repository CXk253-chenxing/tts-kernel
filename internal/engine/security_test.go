package engine

import (
	"archive/zip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 文件名必须是纯文件名：路径分隔符 / .. 一律拒绝（防止写出 dir 之外）。
func TestAddRejectsPathTraversalName(t *testing.T) {
	eng := New(t.TempDir(), nil)
	for _, name := range []string{"../../pwned.bin", "sub/dir.bin", `..\win.bin`, "..", "a/../b.bin"} {
		if _, err := eng.Add("http://127.0.0.1:1/x", Options{Dir: t.TempDir(), Name: name}); err == nil {
			t.Fatalf("expected Add to reject unsafe name %q", name)
		}
	}
	// 普通文件名不被误伤
	if got := sanitizeName("ok name (1).bin"); got != "ok name (1).bin" {
		t.Fatalf("normal name changed: %q", got)
	}
}

// RFC 5854 的 <files><file/></files> 包裹必须能解析（同时兼容旧的顶层 <file>）。
func TestParseMetalinkFilesWrapper(t *testing.T) {
	rfc := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <files>
    <file name="a.bin">
      <size>3</size>
      <hash type="sha-256">abc</hash>
      <url priority="1">http://example.com/a.bin</url>
      <url priority="2">http://mirror.example.com/a.bin</url>
    </file>
  </files>
</metalink>`)
	files, err := ParseMetalink(rfc)
	if err != nil {
		t.Fatalf("ParseMetalink: %v", err)
	}
	if len(files) != 1 || files[0].Name != "a.bin" || files[0].Size != 3 {
		t.Fatalf("unexpected files: %+v", files)
	}
	if len(files[0].URLs) != 2 || files[0].URLs[0] != "http://example.com/a.bin" {
		t.Fatalf("unexpected urls: %+v", files[0].URLs)
	}
	if files[0].Hashes["sha-256"] != "abc" {
		t.Fatalf("hash not parsed: %+v", files[0].Hashes)
	}
	// 顶层 <file> 写法继续兼容
	legacy := []byte(`<metalink><file name="b.bin"><size>1</size><url>http://example.com/b.bin</url></file></metalink>`)
	if fs, err := ParseMetalink(legacy); err != nil || len(fs) != 1 || fs[0].Name != "b.bin" {
		t.Fatalf("legacy metalink broken: %+v err=%v", fs, err)
	}
	// 恶意文件名被清洗
	evil := []byte(`<metalink><files><file name="../../evil.bin"><size>1</size><url>http://example.com/e.bin</url></file></files></metalink>`)
	if fs, err := ParseMetalink(evil); err != nil || len(fs) != 1 || fs[0].Name != "evil.bin" {
		t.Fatalf("evil name not sanitized: %+v err=%v", fs, err)
	}
}

// detect/ProbeURL：ed2k / metalink 不应再报 "not implemented yet"（它们已实现）。
func TestProbeURLNonHTTPProtocols(t *testing.T) {
	eng := NewWithConfig(t.TempDir(), Config{}, nil)
	ctx := context.Background()
	info, err := eng.ProbeURLWithOptions(ctx, "ed2k://|file|hello%20world.bin|1234|0123456789ABCDEF0123456789ABCDEF|/", Options{})
	if err != nil {
		t.Fatalf("ed2k probe should not error: %v", err)
	}
	if info.FileName != "hello%20world.bin" && info.FileName != "hello world.bin" {
		t.Fatalf("unexpected ed2k name: %q", info.FileName)
	}
	if _, err := eng.ProbeURLWithOptions(ctx, "https://example.com/a.meta4", Options{}); err == nil {
		// 网络请求可能失败（无外网时），但不该是 UnsupportedProtocolError
	} else if strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("metalink wrongly reported unimplemented: %v", err)
	}
	// file:// 仍未实现：保持 UnsupportedProtocolError
	if _, err := eng.ProbeURLWithOptions(ctx, "file:///etc/passwd", Options{}); err == nil {
		t.Fatalf("file:// should remain unsupported")
	}
}

// reserveName 对远端来的名字做清洗：不允许逃出 dir。
func TestReserveNameSanitizes(t *testing.T) {
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ts := &taskState{task: Task{ID: "x", Dir: dir, Name: "../../escape.bin"}}
	got := eng.reserveName(ts)
	if strings.Contains(got, "/") || strings.Contains(got, "..") {
		t.Fatalf("reserveName escaped: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, got)); err == nil {
		t.Fatalf("file should not exist yet")
	}
}

// Windows 保留设备名 / 尾随点空格 / 非法字符会被清洗或拒绝。
func TestSanitizeNameWindowsRules(t *testing.T) {
	cases := map[string]string{
		"CON":       "_CON",
		"con.txt":   "_con.txt",
		"NUL":       "_NUL",
		"COM1.log":  "_COM1.log",
		"a.b. ":     "a.b",
		"a<b>c.bin": "a_b_c.bin",
		"a:b.bin":   "a_b.bin",
		"  ..  ":    "",
		".":         "",
		"":          "",
	}
	for in, want := range cases {
		if got := sanitizeName(in); got != want {
			t.Errorf("sanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
	// Add 拒绝需要清洗的名字（用户必须给安全文件名）
	eng := New(t.TempDir(), nil)
	for _, bad := range []string{"CON", "con.txt", "a.b. ", "a:b.bin", "a<b.bin"} {
		if _, err := eng.Add("http://127.0.0.1:1/x", Options{Dir: t.TempDir(), Name: bad}); err == nil {
			t.Errorf("Add should reject unsafe name %q", bad)
		}
	}
}

// 通过符号链接写入应被拒绝（.part 或 final 指向 dir 之外）。
func TestCheckNoSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.bin")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "evil.bin.part")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if err := checkNoSymlink(link); err == nil {
		t.Fatalf("checkNoSymlink should reject symlink %s", link)
	}
	normal := filepath.Join(dir, "normal.bin.part")
	if err := checkNoSymlink(normal); err != nil {
		t.Fatalf("non-existent path should pass: %v", err)
	}
}

// 连接数上限（防 PlanSegments 因超大连接数 OOM）。
func TestPlanSegmentsClampsConnections(t *testing.T) {
	segs := PlanSegments(1<<30, 1_000_000_000, 1)
	if len(segs) > 64 {
		t.Fatalf("too many segments: %d", len(segs))
	}
	if len(segs) == 0 {
		t.Fatalf("expected segments")
	}
}

// 跨主机子请求不发送敏感头；同主机正常发送。
func TestApplyHeadersCrossHostFiltering(t *testing.T) {
	opts := Options{
		originHost: "origin.example",
		UserAgent:  "UA/1",
		Headers: map[string]string{
			"Authorization": "Bearer secret",
			"Cookie":        "sid=1",
			"X-SSH-Key":     "/root/.ssh/id",
			"X-Custom":      "keep",
		},
	}
	same := httptest.NewRequest("GET", "https://origin.example/a", nil)
	applyHeaders(same, opts)
	if same.Header.Get("Authorization") == "" || same.Header.Get("Cookie") == "" {
		t.Fatalf("same-host request lost sensitive headers: %v", same.Header)
	}
	other := httptest.NewRequest("GET", "https://cdn.other.example/seg.ts", nil)
	applyHeaders(other, opts)
	for _, h := range []string{"Authorization", "Cookie", "X-Ssh-Key"} {
		if other.Header.Get(h) != "" {
			t.Fatalf("cross-host request leaked %s", h)
		}
	}
	if other.Header.Get("X-Custom") != "keep" {
		t.Fatalf("non-sensitive header should be kept")
	}
}

// DASH SegmentTimeline 的 r 过大 / 段数过多应报错（防 OOM）。
func TestDASHTimelineCaps(t *testing.T) {
	tmpl := &mpdSegTemplate{Timescale: 1000, SegmentTimeline: &mpdTimeline{S: []mpdS{{D: 4000, R: 1_000_000_000}}}}
	if _, _, err := resolveSegRefs(tmpl, false, 0); err == nil {
		t.Fatalf("expected error for huge S@r")
	}
	tmpl2 := &mpdSegTemplate{Timescale: 1000, SegmentTimeline: &mpdTimeline{S: []mpdS{{D: 1000, R: -1}}}}
	if _, _, err := resolveSegRefs(tmpl2, true, 1e9); err == nil {
		t.Fatalf("expected error for too many timeline segments")
	}
	// %0Nd 宽度上限：超大宽度不 OOM
	rep := mpdRep{ID: "v", Bandwidth: 1}
	got, err := dashTemplate("seg-$Number%099999999d$.m4s", rep, 5, 0)
	if err != nil {
		t.Fatalf("dashTemplate: %v", err)
	}
	if len(got) > 64 {
		t.Fatalf("width cap failed: %q", got)
	}
}

// TestMirrorDoesNotReceiveSensitiveHeaders：分段下载的镜像（不同 host）不应收到 Cookie/Authorization 等敏感头。
// 回归：originHost 之前只写在 download() 的局部 opts 里，segmentOnce 重新读取 ts.task.Options 时丢失，
// 导致实际下载请求把敏感头发给了镜像 host。
func TestMirrorDoesNotReceiveSensitiveHeaders(t *testing.T) {
	payload := make([]byte, 128*1024)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	var primarySawAuth, mirrorSawSensitive bool
	var mirrorRequests int
	serveRange := func(w http.ResponseWriter, r *http.Request, count *int) bool {
		rng := r.Header.Get("Range")
		if rng == "" {
			w.WriteHeader(200)
			return false
		}
		var start, end int64
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			w.WriteHeader(400)
			return false
		}
		if end >= int64(len(payload)) {
			end = int64(len(payload)) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
		w.WriteHeader(206)
		if *count > 0 {
			_, _ = w.Write(payload[start : end+1])
		}
		*count++
		return true
	}
	primaryCount := 0
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			primarySawAuth = true
		}
		if primaryCount == 0 { // 第一次是 probe（Range 0-0）
			serveRange(w, r, &primaryCount)
			return
		}
		primaryCount++
		w.WriteHeader(500) // 之后的真实分片请求失败，迫使切换到镜像
	}))
	defer primary.Close()
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Api-Key") != "" {
			mirrorSawSensitive = true
		}
		mirrorRequests++
		if r.Header.Get("Range") == "bytes=0-0" {
			// 镜像探测请求
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(payload)))
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(206)
			return
		}
		serveRange(w, r, &mirrorRequests)
	}))
	defer mirror.Close()

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	task, err := eng.Add(primary.URL+"/f.bin", Options{
		Dir: t.TempDir(), Name: "f.bin", Connections: 4, Retries: 3,
		Headers: map[string]string{"Authorization": "Bearer secret", "Cookie": "sid=1", "X-Api-Key": "k"},
		Mirrors: []string{mirror.URL + "/f.bin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if f, werr := eng.Wait(ctx, task.ID); werr != nil || f.Status != StatusCompleted {
		t.Fatalf("任务应通过镜像完成: %+v err=%v", f, werr)
	}
	if !primarySawAuth {
		t.Error("主源（同 host）应收到敏感头")
	}
	if mirrorSawSensitive {
		t.Error("镜像（不同 host）不应收到 Authorization/Cookie/X-Api-Key")
	}
}

// TestDefaultExtractDirRejectsDotDotBase：归档名去后缀后是 "." / ".." 时，默认解压目录不得逃逸下载目录
// （例如 "...zip" → base ".." → 之前会解压到父目录）。
func TestDefaultExtractDirRejectsDotDotBase(t *testing.T) {
	base := t.TempDir()
	for _, name := range []string{"...zip", "...tar.gz", "...rar", "...7z", "..tar.gz"} {
		dir, err := defaultExtractDir(filepath.Join(base, name), Options{})
		if err != nil {
			t.Fatalf("%s: 不应报错: %v", name, err)
		}
		rel, rerr := filepath.Rel(base, dir)
		if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			t.Fatalf("%s: 解压目录逃逸：%q (rel=%q err=%v)", name, dir, rel, rerr)
		}
	}
	// 正常名字仍按去掉后缀命名
	dir, err := defaultExtractDir(filepath.Join(base, "pkg.tar.gz"), Options{})
	if err != nil || dir != filepath.Join(base, "pkg") {
		t.Fatalf("正常归档默认解压目录不符: %q err=%v", dir, err)
	}
}

// TestExtractFailureKeepsPreexistingFile：解压失败时不能删除预先存在的同名文件（之前会按 written 全删）。
func TestExtractFailureKeepsPreexistingFile(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "bad.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("victim.txt")
	_, _ = w.Write([]byte("overwritten"))
	w2, _ := zw.Create("../evil.txt")
	_, _ = w2.Write([]byte("evil"))
	_ = zw.Close()
	_ = f.Close()

	dest := filepath.Join(dir, "dest")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(dest, "victim.txt")
	if err := os.WriteFile(victim, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := AutoExtractArchive(zipPath, dest); err == nil {
		t.Fatal("含 ../ 条目的 zip 应解压失败")
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("预先存在的同名文件不应被清理删除: %v", err)
	}
}

// TestExtractRejectsSymlinkDirEscape：解压目标里预先存在的符号链接目录不能把文件引到 dest 之外。
func TestExtractRejectsSymlinkDirEscape(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "dest")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dest, "sub")); err != nil {
		t.Skipf("无法创建符号链接: %v", err)
	}
	zipPath := filepath.Join(dir, "pkg.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("sub/pwn.txt")
	_, _ = w.Write([]byte("pwned"))
	_ = zw.Close()
	_ = f.Close()
	if _, err := AutoExtractArchive(zipPath, dest); err == nil {
		t.Fatal("经符号链接目录的条目应被拒绝")
	}
	if _, err := os.Stat(filepath.Join(outside, "pwn.txt")); !os.IsNotExist(err) {
		t.Fatalf("文件不应被写到 dest 之外: err=%v", err)
	}
}

// TestCategorySymlinkDirRejected：分类目录（category/autoClassify）若指向已有符号链接目录，必须拒绝写入。
func TestCategorySymlinkDirRejected(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "Videos")); err != nil {
		t.Skipf("无法创建符号链接: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-length", "5")
		_, _ = w.Write([]byte("hello"))
	}))
	defer srv.Close()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task, err := eng.Add(srv.URL+"/movie.mkv", Options{Dir: dir, Name: "movie.mkv", AutoClassify: true})
	if err != nil {
		t.Fatal(err)
	}
	done, werr := eng.Wait(ctx, task.ID)
	if werr != nil || done.Status != StatusFailed {
		t.Fatalf("分类目录为符号链接时应失败: status=%s err=%v werr=%v", done.Status, done.Error, werr)
	}
	if _, err := os.Stat(filepath.Join(outside, "movie.mkv")); !os.IsNotExist(err) {
		t.Fatalf("不应写入符号链接指向的外部目录: err=%v", err)
	}
}

// TestApplyHeadersHTTPSDowngrade：https 任务在 https→http 降级（或跨 host）时不应发送敏感头。
func TestApplyHeadersHTTPSDowngrade(t *testing.T) {
	opts := Options{
		originHost: "origin.example", originScheme: "https",
		Headers: map[string]string{"Authorization": "Bearer x", "Private-Token": "p", "X-Goog-Meta": "g", "X-Custom": "c"},
	}
	req, _ := http.NewRequest("GET", "http://origin.example/a", nil)
	applyHeaders(req, opts)
	if req.Header.Get("Authorization") != "" || req.Header.Get("Private-Token") != "" || req.Header.Get("X-Goog-Meta") != "" {
		t.Fatalf("https→http 降级时敏感头应被剥离: %v", req.Header)
	}
	if req.Header.Get("X-Custom") != "c" {
		t.Fatal("非敏感头应保留")
	}
	req2, _ := http.NewRequest("GET", "https://origin.example/a", nil)
	applyHeaders(req2, opts)
	if req2.Header.Get("Authorization") != "Bearer x" || req2.Header.Get("Private-Token") != "p" {
		t.Fatalf("同 host 且同为 https 时应发送敏感头: %v", req2.Header)
	}
}

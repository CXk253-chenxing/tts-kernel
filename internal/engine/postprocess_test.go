package engine

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeZipArchive(t *testing.T, path string, entries map[string]string, symlinkNames ...string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	symlinks := map[string]bool{}
	for _, s := range symlinkNames {
		symlinks[s] = true
	}
	for name, content := range entries {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		if symlinks[name] {
			hdr.SetMode(os.ModeSymlink | 0o777)
			content = "/tmp/target"
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestClassifyCategory(t *testing.T) {
	cases := map[string]string{
		"a.JPG":     "Images",
		"b.mp4":     "Videos",
		"c.FLAC":    "Music",
		"d.tar.gz":  "Archives",
		"e.7Z":      "Archives",
		"f.pdf":     "Documents",
		"g.apk":     "Software",
		"h.unknown": "Other",
		"noext":     "Other",
	}
	for in, want := range cases {
		if got := ClassifyCategory(in); got != want {
			t.Errorf("ClassifyCategory(%q)=%q want %q", in, got, want)
		}
	}
}

func TestApplyCategoryDir(t *testing.T) {
	base := t.TempDir()
	got, err := ApplyCategoryDir(base, "Movies", false, "x.zip")
	if err != nil || got != filepath.Join(base, "Movies") {
		t.Fatalf("category 目录不符: %q %v", got, err)
	}
	got, err = ApplyCategoryDir(base, "", true, "a.mp4")
	if err != nil || got != filepath.Join(base, "Videos") {
		t.Fatalf("autoClassify 目录不符: %q %v", got, err)
	}
	got, err = ApplyCategoryDir(base, "", false, "a.mp4")
	if err != nil || got != base {
		t.Fatalf("默认目录不符: %q %v", got, err)
	}
	for _, bad := range []string{"..", "a/b", `a\b`, "."} {
		if _, err := ApplyCategoryDir(base, bad, false, "x"); err == nil {
			t.Errorf("非法分类 %q 未被拒绝", bad)
		}
	}
}

func TestExtractZipNormalAndSlipAndSymlink(t *testing.T) {
	base := t.TempDir()
	// 普通多文件 zip
	z1 := filepath.Join(base, "normal.zip")
	writeZipArchive(t, z1, map[string]string{
		"hello.txt":     "hello world",
		"sub/data.json": `{"ok":true}`,
	})
	dest1 := filepath.Join(base, "normal_out")
	gotDir, err := AutoExtractArchive(z1, dest1)
	if err != nil {
		t.Fatalf("zip 解压失败: %v", err)
	}
	if gotDir != dest1 {
		t.Fatalf("返回解压目录不符: %q want %q", gotDir, dest1)
	}
	b, err := os.ReadFile(filepath.Join(dest1, "hello.txt"))
	if err != nil || string(b) != "hello world" {
		t.Fatalf("解压内容不符: %q %v", b, err)
	}
	fi, _ := os.Stat(filepath.Join(dest1, "hello.txt"))
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("权限非 0644: %v", fi.Mode().Perm())
	}

	// Zip Slip 拒绝且不写到外部
	z2 := filepath.Join(base, "slip.zip")
	writeZipArchive(t, z2, map[string]string{"../evil.txt": "pwned"})
	if _, err := AutoExtractArchive(z2, filepath.Join(base, "slip_out")); err == nil {
		t.Fatal("Zip Slip 应被拒绝")
	}
	if _, err := os.Stat(filepath.Join(base, "evil.txt")); !os.IsNotExist(err) {
		t.Fatal("Zip Slip 文件逃逸到了外部目录")
	}

	// 绝对路径 / 盘符拒绝
	for _, badName := range []string{"/abs.txt", "C:/win.txt", "sub/../../up.txt"} {
		zp := filepath.Join(base, "bad.zip")
		writeZipArchive(t, zp, map[string]string{badName: "x"})
		if _, err := AutoExtractArchive(zp, filepath.Join(base, "bad_out")); err == nil {
			t.Errorf("恶意路径 %q 未拒绝", badName)
		}
	}

	// 符号链接拒绝
	zs := filepath.Join(base, "sym.zip")
	writeZipArchive(t, zs, map[string]string{"link.txt": ""}, "link.txt")
	if _, err := AutoExtractArchive(zs, filepath.Join(base, "sym_out")); err == nil {
		t.Fatal("符号链接条目应被拒绝")
	}

	// 损坏 7z / rar 返回错误不 panic
	for _, ext := range []string{".7z", ".rar"} {
		badArc := filepath.Join(base, "broken"+ext)
		os.WriteFile(badArc, []byte("corrupted header data not real archive"), 0o644)
		if _, err := AutoExtractArchive(badArc, filepath.Join(base, "broken_out")); err == nil {
			t.Errorf("损坏 %s 应返回错误", ext)
		}
	}
}

func TestExtractTarGzAndTarAndGzAndRunPostProcess(t *testing.T) {
	base := t.TempDir()
	// 构造顶层都在 pkg/ 下的 tar.gz
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	if err := tw.WriteHeader(&tar.Header{Name: "pkg/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	payload := []byte("tar content")
	if err := tw.WriteHeader(&tar.Header{Name: "pkg/a.txt", Typeflag: tar.TypeReg, Mode: 0o777, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	tw.Write(payload)
	// tar 内 symlink 条目单独测
	tw.Close()

	tgzPath := filepath.Join(base, "mybundle.tar.gz")
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	gzw.Write(tarBuf.Bytes())
	gzw.Close()
	os.WriteFile(tgzPath, gzBuf.Bytes(), 0o644)

	task := Task{
		ID:   "t-extract",
		URL:  "https://example.com/mybundle.tar.gz",
		Dir:  base,
		Name: "mybundle.tar.gz",
		Options: Options{
			AutoExtract:   true,
			ExtractDelete: true,
		},
	}
	exDir, status, err := RunPostProcess(context.Background(), &task)
	if err != nil {
		t.Fatalf("RunPostProcess 失败: %v status=%s", err, status)
	}
	wantExDir := filepath.Join(base, "mybundle")
	if exDir != wantExDir {
		t.Fatalf("ExtractedDir=%q want %q", exDir, wantExDir)
	}
	b, err := os.ReadFile(filepath.Join(exDir, "pkg", "a.txt"))
	if err != nil || string(b) != "tar content" {
		t.Fatalf("解压文件内容不符: %q %v", b, err)
	}
	fi, _ := os.Stat(filepath.Join(exDir, "pkg", "a.txt"))
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("tar 权限未强制 0644: %v", fi.Mode().Perm())
	}
	// ExtractDelete 生效：原压缩包被删
	if _, err := os.Stat(tgzPath); !os.IsNotExist(err) {
		t.Fatal("ExtractDelete=true 未删除原压缩包")
	}

	// 单文件 .gz 解压 + ExtractDir 相对路径
	gzFile := filepath.Join(base, "note.txt.gz")
	var nb bytes.Buffer
	ngz := gzip.NewWriter(&nb)
	ngz.Write([]byte("single gz body"))
	ngz.Close()
	os.WriteFile(gzFile, nb.Bytes(), 0o644)
	gzDest := filepath.Join(base, "custom_out")
	outDir, err := AutoExtractArchive(gzFile, gzDest)
	if err != nil {
		t.Fatalf("单文件 .gz 解压失败: %v", err)
	}
	b, err = os.ReadFile(filepath.Join(outDir, "note.txt"))
	if err != nil || string(b) != "single gz body" {
		t.Fatalf("单文件 gz 内容不符: %q %v", b, err)
	}

	// tar 内 symlink 拒绝
	symTarPath := filepath.Join(base, "sym.tar")
	sf, _ := os.Create(symTarPath)
	stw := tar.NewWriter(sf)
	stw.WriteHeader(&tar.Header{Name: "s", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	stw.Close()
	sf.Close()
	if _, err := AutoExtractArchive(symTarPath, filepath.Join(base, "sym_tar_out")); err == nil {
		t.Fatal("tar symlink 应拒绝")
	}
}

func TestRunPostScriptSafeArgsAndEnv(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker.txt")
	script := filepath.Join(dir, "post.sh")
	content := "#!/bin/sh\nprintf '%s' \"$TTS_FILE\" > " + marker + "\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	// 文件名包含 shell 元字符（若走 sh -c 拼接会被执行）
	pwned := filepath.Join(dir, "pwned")
	trickyName := "a $(touch " + pwned + ") ' \" ;.txt"
	filePath := filepath.Join(dir, trickyName)
	os.WriteFile(filePath, []byte("data"), 0o644)

	err := RunPostScript(context.Background(), script, PostContext{
		TaskID: "task-1",
		Path:   filePath,
		Name:   trickyName,
		Dir:    dir,
		URL:    "https://example.com/file",
		Status: "completed",
	})
	if err != nil {
		t.Fatalf("RunPostScript 失败: %v", err)
	}
	if _, err := os.Stat(pwned); !os.IsNotExist(err) {
		t.Fatal("文件名中的 $(...) 被 shell 执行了（命令注入）")
	}
	b, err := os.ReadFile(marker)
	if err != nil || string(b) != filePath {
		t.Fatalf("脚本参数传递不符: got %q err=%v want %q", b, err, filePath)
	}
}

func TestSendWebhooksAndPostProcess(t *testing.T) {
	var received map[string]any
	var contentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentType = r.Header.Get("Content-Type")
		json.NewDecoder(r.Body).Decode(&received)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n, err := SendWebhooks(context.Background(), []string{srv.URL}, map[string]any{"event": "download.completed", "k": 1})
	if err != nil || n != 1 {
		t.Fatalf("SendWebhooks 失败: n=%d err=%v", n, err)
	}
	if contentType != "application/json" || received["event"] != "download.completed" {
		t.Fatalf("webhook 请求头/body 不符: ct=%s body=%v", contentType, received)
	}
	// 非 http(s) URL 拒绝；全失败返回 error
	if _, err := SendWebhooks(context.Background(), []string{"file:///etc/passwd"}, map[string]any{}); err == nil {
		t.Fatal("非 http(s) webhook 应失败")
	}
	// 全 500 返回 error
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failSrv.Close()
	if _, err := SendWebhooks(context.Background(), []string{failSrv.URL}, map[string]any{}); err == nil {
		t.Fatal("webhook 全失败应返回 error")
	}

	// RunPostProcess 集成脚本 + Webhook + payload 字段验证
	dir := t.TempDir()
	dataFile := filepath.Join(dir, "video.bin")
	os.WriteFile(dataFile, []byte("123456"), 0o644)
	scriptPath := filepath.Join(dir, "ok.sh")
	os.WriteFile(scriptPath, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	received = nil
	task := Task{
		ID:   "task-wh",
		URL:  "https://example.com/video.bin",
		Dir:  dir,
		Name: "video.bin",
		Options: Options{
			PostScript: scriptPath,
			Webhooks:   []string{srv.URL},
		},
	}
	_, status, err := RunPostProcess(context.Background(), &task)
	if err != nil {
		t.Fatalf("RunPostProcess 失败: %v (%s)", err, status)
	}
	if received["event"] != "download.completed" || received["taskId"] != "task-wh" || received["path"] != dataFile {
		t.Fatalf("webhook payload 字段缺失: %v", received)
	}
	if !strings.Contains(status, "Webhook 成功") {
		t.Fatalf("status 摘要未包含 Webhook 结果: %s", status)
	}
}

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

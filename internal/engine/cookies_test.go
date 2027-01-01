package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCookiesFileLoadSendAndSave(t *testing.T) {
	payload := makePayload(128 << 10)
	var sawSID atomic.Int32
	var missing atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("sid"); err == nil && c.Value == "abc" {
			sawSID.Add(1)
		} else {
			missing.Add(1)
		}
		// 模拟服务端下发新 Cookie：应被 jar 记录并写回 SaveCookies。
		http.SetCookie(w, &http.Cookie{Name: "token", Value: "xyz", Path: "/", HttpOnly: true})
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		var start, end int
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			start, end = 0, len(payload)-1
		}
		if end >= len(payload) || end < start {
			end = len(payload) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	tmp := t.TempDir()
	cookieFile := filepath.Join(tmp, "cookies.txt")
	// Netscape 格式：domain, includeSubdomains, path, secure, expiry(0=session), name, value
	if err := os.WriteFile(cookieFile, []byte("# Netscape HTTP Cookie File\n127.0.0.1\tFALSE\t/\tFALSE\t0\tsid\tabc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	saveFile := filepath.Join(tmp, "saved.txt")

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, err := eng.Add(srv.URL+"/f.bin", Options{
		Dir: dir, Name: "f.bin", Connections: 1, MinSegmentSize: 64 << 10,
		Cookies: cookieFile, SaveCookies: saveFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if sawSID.Load() == 0 || missing.Load() != 0 {
		t.Fatalf("cookie 未在请求中发送：saw=%d missing=%d", sawSID.Load(), missing.Load())
	}
	got, err := os.ReadFile(filepath.Join(dir, "f.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatal("payload mismatch")
	}
	saved, err := os.ReadFile(saveFile)
	if err != nil {
		t.Fatalf("读取 SaveCookies: %v", err)
	}
	text := string(saved)
	if !strings.Contains(text, "token") || !strings.Contains(text, "xyz") {
		t.Fatalf("SaveCookies 未包含服务端 Set-Cookie:\n%s", text)
	}
	if !strings.Contains(text, "#HttpOnly_") {
		t.Fatalf("HttpOnly Cookie 应带 #HttpOnly_ 前缀:\n%s", text)
	}
	// 写回的文件应能被再次加载
	rj, err := loadCookieJar(saveFile)
	if err != nil {
		t.Fatalf("重新加载 SaveCookies 失败: %v", err)
	}
	u, _ := url.Parse(srv.URL + "/f.bin")
	if len(rj.Cookies(u)) == 0 {
		t.Fatal("SaveCookies 重新加载后没有 cookie")
	}
	// 权限应为 0600
	fi, err := os.Stat(saveFile)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("SaveCookies 权限=%v want 0600", fi.Mode().Perm())
	}
}

func TestCookiesMissingFileFailsTask(t *testing.T) {
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, err := eng.Add("http://127.0.0.1:1/x", Options{
		Dir: dir, Name: "x.bin", Cookies: filepath.Join(t.TempDir(), "does-not-exist.txt"),
	})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusFailed || !strings.Contains(done.Error, "读取 cookies 文件失败") {
		t.Fatalf("缺失 cookies 文件应失败并提示，got status=%s err=%q", done.Status, done.Error)
	}
}

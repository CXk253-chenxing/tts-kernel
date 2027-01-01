package engine

import (
	"bytes"
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// allow-dir 按真实路径校验：白名单内的符号链接目录指向外部时必须拒绝。
func TestCheckAllowedDirRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "allowed")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(allowed, "downloads")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink 不可用: %v", err)
	}
	eng := NewWithConfig(t.TempDir(), Config{AllowedDirRoots: []string{allowed}}, nil)
	if _, err := eng.Add("http://127.0.0.1:1/x", Options{Dir: link}); err == nil {
		t.Fatalf("指向白名单外的符号链接目录应被拒绝")
	}
	// 白名单内不存在的子目录仍允许
	task, err := eng.Add("http://127.0.0.1:1/x", Options{Dir: filepath.Join(allowed, "sub", "deep")})
	if err != nil {
		t.Fatalf("白名单内的普通子目录应允许：%v", err)
	}
	// 取消并等待任务退出，避免 t.TempDir 清理时后台 goroutine 仍在写状态/分片文件
	// （在包级并发测试下曾偶发 "directory not empty" 清理失败）。
	_ = eng.Cancel(task.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := eng.Wait(ctx, task.ID); err != nil {
		t.Fatalf("等待任务退出失败：%v", err)
	}
	// 白名单外的目录拒绝
	if _, err := eng.Add("http://127.0.0.1:1/x", Options{Dir: outside}); err == nil {
		t.Fatalf("白名单外目录应被拒绝")
	}
}

// SSRF 防护启用时，FTP/SFTP 目标解析到私网/回环地址同样被拒绝。
func TestSSRFBlocksFTPAndSFTPPrivateTargets(t *testing.T) {
	ctx := context.Background()
	if _, err := ssrfAllowedIPs(ctx, "127.0.0.1", false, false); err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("127.0.0.1 应被 SSRF 拒绝：%v", err)
	}
	if _, err := ssrfAllowedIPs(ctx, "localhost", false, false); err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("localhost 应被 SSRF 拒绝：%v", err)
	}
	if ips, err := ssrfAllowedIPs(ctx, "127.0.0.1", false, true); err != nil || len(ips) != 1 {
		t.Fatalf("回环源任务允许回环：%v %v", ips, err)
	}
	if ips, err := ssrfAllowedIPs(ctx, "127.0.0.1", true, false); err != nil || ips != nil {
		t.Fatalf("SSRF 关闭时不额外解析：%v %v", ips, err)
	}
	// FTP 拨号入口同样拒绝（不需要真实 FTP 服务器：检查发生在拨号之前）
	if _, err := dialFTPWithTLS(ctx, mustParseURL("ftp://127.0.0.1:2121/a.bin"), false, false, false); err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("FTP 拨号应被 SSRF 拒绝：%v", err)
	}
	// SFTP 拨号入口同样拒绝
	if _, _, err := dialSFTP(ctx, mustParseURL("sftp://user:pass@127.0.0.1:2222/a.bin"), Options{SSHInsecureIgnoreHostKey: true}, false, false); err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("SFTP 拨号应被 SSRF 拒绝：%v", err)
	}
}

// Webhook 与 HTTP 下载共用 SSRF 策略：启用防护时私网/回环回调被拒，关闭时正常发送。
func TestWebhookSSRFPolicy(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	payload := map[string]any{"event": "download.completed"}

	blocked := postSSRFPolicy{allowPrivate: false, allowLoopback: false}
	if n, err := sendWebhooks(context.Background(), []string{srv.URL}, payload, blocked); err == nil || n != 0 {
		t.Fatalf("SSRF 启用时回环 webhook 应被拒绝：n=%d err=%v", n, err)
	}
	if hits != 0 {
		t.Fatalf("被拒绝的 webhook 不应发出请求（hits=%d）", hits)
	}
	allowed := postSSRFPolicy{allowPrivate: true, allowLoopback: true}
	if n, err := sendWebhooks(context.Background(), []string{srv.URL}, payload, allowed); err != nil || n != 1 {
		t.Fatalf("SSRF 关闭时 webhook 应成功：n=%d err=%v", n, err)
	}
	// 重定向目标在 SSRF 防护启用时重新检查：公网地址 302 到云元数据地址必须被拒
	req := httptest.NewRequest(http.MethodPost, "http://169.254.169.254/latest/meta-data/", nil)
	req = req.WithContext(context.Background())
	if err := webhookRedirectCheck(req, []*http.Request{req}, blocked); err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("重定向到元数据地址应被 SSRF 拒绝：%v", err)
	}
}

// 小文件（< http2ProbeMinSize）跳过 H1/H2 测速：不额外发探测请求，HTTPMode 保持原值。
func TestSmallFileSkipsHTTP2Probe(t *testing.T) {
	oldMin := http2ProbeMinSize
	http2ProbeMinSize = 32 << 20
	defer func() { http2ProbeMinSize = oldMin }()

	payload := makePayload(2 << 20)
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.ServeContent(w, r, "small.bin", time.Time{}, bytes.NewReader(payload))
	}))
	defer srv.Close()

	eng := New(t.TempDir(), nil)
	dir := t.TempDir()
	task, err := eng.Add(srv.URL+"/small.bin", Options{Dir: dir, Connections: 4, MinSegmentSize: 256 << 10})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if done.Options.HTTPMode != "" || done.AppliedHTTPMode != "" {
		t.Fatalf("冷缓存小文件不应测速：HTTPMode=%q applied=%q", done.Options.HTTPMode, done.AppliedHTTPMode)
	}
	if done.DownloadMs <= 0 {
		t.Fatalf("应记录 downloadMs 传输耗时：%d", done.DownloadMs)
	}
	if done.ProbeMs < 0 {
		t.Fatalf("probeMs 不应为负：%d", done.ProbeMs)
	}
}

// 大文件（>= http2ProbeMinSize）的 HTTPS 下载仍会测速，并记录 probeMs。
func TestLargeFileProbesHTTP2AndRecordsProbeMs(t *testing.T) {
	oldMin := http2ProbeMinSize
	http2ProbeMinSize = 1 << 20
	defer func() { http2ProbeMinSize = oldMin }()

	payload := makePayload(2 << 20)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "big.bin", time.Time{}, bytes.NewReader(payload))
	})
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	tr2 := httpClient.Transport.(*http.Transport)
	old2 := tr2.TLSClientConfig
	tr2.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}}
	old1 := http1Transport.TLSClientConfig
	http1Transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}}
	defer func() {
		tr2.TLSClientConfig = old2
		http1Transport.TLSClientConfig = old1
	}()

	eng := New(t.TempDir(), nil)
	dir := t.TempDir()
	task, err := eng.Add(srv.URL+"/big.bin", Options{Dir: dir, Connections: 4, MinSegmentSize: 256 << 10})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if done.AppliedHTTPMode != "h1" && done.AppliedHTTPMode != "h2" {
		t.Fatalf("大文件应记录本次选用协议，appliedHttpMode=%q", done.AppliedHTTPMode)
	}
	if done.Options.HTTPMode != "" {
		t.Fatalf("测速结果不应写回 Options.HTTPMode：%q", done.Options.HTTPMode)
	}
	if done.ProbeMs <= 0 || done.DownloadMs <= 0 {
		t.Fatalf("应记录 probeMs 与 downloadMs：probe=%d download=%d", done.ProbeMs, done.DownloadMs)
	}
}

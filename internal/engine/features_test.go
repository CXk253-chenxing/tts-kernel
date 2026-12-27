package engine

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFilenameFromDispositionDecoding(t *testing.T) {
	cases := []struct {
		header string
		want   string
	}{
		{`attachment; filename="report.pdf"`, "report.pdf"},
		{`attachment; filename*=UTF-8''%E4%B8%AD%E6%96%87.txt`, "中文.txt"},
		{`attachment; filename*=ISO-8859-1''caf%E9.txt`, "café.txt"},
		{`attachment; filename="=?UTF-8?B?5Lit5paH5paH5Lu2LnR4dA==?="`, "中文文件.txt"},
		{`attachment; filename="=?UTF-8?Q?caf=C3=A9.txt?="`, "café.txt"},
		{`attachment; filename="=?UTF-8?B?5Lit5paH?="; filename*=UTF-8''%E4%B8%AD%E6%96%87.txt`, "中文.txt"},
		{`attachments; filename="a;b.txt"`, "a;b.txt"},
	}
	for _, c := range cases {
		if got := filenameFromDisposition(c.header); got != c.want {
			t.Errorf("filenameFromDisposition(%q)=%q want %q", c.header, got, c.want)
		}
	}
}

func TestSharePageHTMLIsRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><body>百度网盘分享页面</body></html>`)
	}))
	defer srv.Close()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task, err := eng.Add(srv.URL+"/s/abc", Options{Dir: t.TempDir(), sharePageHint: true})
	if err != nil {
		t.Fatal(err)
	}
	done, werr := eng.Wait(ctx, task.ID)
	if werr != nil {
		t.Fatal(werr)
	}
	if done.Status != StatusFailed || !strings.Contains(done.Error, "分享页面") {
		t.Fatalf("分享页 HTML 应失败并提示解析器，got status=%s err=%q", done.Status, done.Error)
	}
}

func TestGenericHTMLIsRejectedUnlessAllowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><body>not a file</body></html>`)
	}))
	defer srv.Close()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// 默认拒绝把 HTML 页面当文件
	task, err := eng.Add(srv.URL+"/page", Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	done, _ := eng.Wait(ctx, task.ID)
	if done.Status != StatusFailed || !strings.Contains(done.Error, "HTML") {
		t.Fatalf("HTML 响应默认应拒绝，got status=%s err=%q", done.Status, done.Error)
	}
	// 显式 allowHTML 才允许
	dir := t.TempDir()
	task2, err := eng.Add(srv.URL+"/page", Options{Dir: dir, AllowHTML: true})
	if err != nil {
		t.Fatal(err)
	}
	done2, _ := eng.Wait(ctx, task2.ID)
	if done2.Status != StatusCompleted {
		t.Fatalf("allowHTML=true 时应允许下载，got status=%s err=%q", done2.Status, done2.Error)
	}
	// .html 扩展名视为用户明确要网页
	task3, err := eng.Add(srv.URL+"/page.html", Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if done3, _ := eng.Wait(ctx, task3.ID); done3.Status != StatusCompleted {
		t.Fatalf(".html 扩展名应允许，got status=%s err=%q", done3.Status, done3.Error)
	}
}

func TestSingleStreamGzipDecoded(t *testing.T) {
	payload := []byte(strings.Repeat("gzip-content-", 2000))
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, _ = gz.Write(payload)
	_ = gz.Close()
	raw := compressed.Bytes()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 模拟无视 Accept-Encoding: identity 的服务端：始终返回 gzip 压缩内容，不支持 Range
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", fmt.Sprint(len(raw)))
		if r.Header.Get("Range") != "" {
			// 仍然返回 200，让内核走单流
			w.WriteHeader(http.StatusOK)
		}
		_, _ = w.Write(raw)
	}))
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	task, err := eng.Add(srv.URL+"/file.bin", Options{Dir: dir, Name: "file.bin", Connections: 4})
	if err != nil {
		t.Fatal(err)
	}
	done, werr := eng.Wait(ctx, task.ID)
	if werr != nil {
		t.Fatal(werr)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("gzip 单流下载应完成，got status=%s err=%q", done.Status, done.Error)
	}
	got, err := os.ReadFile(filepath.Join(dir, "file.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("gzip 内容未正确解压：got %d bytes want %d", len(got), len(payload))
	}
	if done.Total != int64(len(payload)) {
		t.Fatalf("解压后总大小应为 %d，got %d", len(payload), done.Total)
	}
}

func TestSSRFCheckURL(t *testing.T) {
	cases := []struct {
		raw             string
		allowPrivate    bool
		allowLoopback   bool
		wantErrContains string
	}{
		{"http://10.0.0.1/x", false, false, "SSRF"},
		{"http://192.168.1.1/x", false, false, "SSRF"},
		{"http://172.16.0.1/x", false, false, "SSRF"},
		{"http://169.254.169.254/latest/meta-data/", false, false, "SSRF"},
		{"http://100.64.0.1/x", false, false, "SSRF"},
		{"http://127.0.0.1/x", false, false, "SSRF"},
		{"http://127.0.0.1/x", false, true, ""},
		{"http://localhost/x", false, false, "SSRF"},
		{"http://8.8.8.8/x", false, false, ""},
		{"http://10.0.0.1/x", true, false, ""},
	}
	for _, c := range cases {
		u, err := url.Parse(c.raw)
		if err != nil {
			t.Fatal(err)
		}
		got := checkSSRFURL(context.Background(), u, c.allowPrivate, c.allowLoopback)
		if c.wantErrContains == "" {
			if got != nil {
				t.Errorf("checkSSRFURL(%q, allowPrivate=%v, allowLoopback=%v) 应通过，got %v", c.raw, c.allowPrivate, c.allowLoopback, got)
			}
		} else if got == nil || !strings.Contains(got.Error(), c.wantErrContains) {
			t.Errorf("checkSSRFURL(%q) 应拒绝，got %v", c.raw, got)
		}
	}
}

// TestSSRFFilterAllowedIPs：混合解析（公网+内网）时只允许公网 IP；全部内网才拒绝。
func TestSSRFFilterAllowedIPs(t *testing.T) {
	addrs := []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}, {IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("192.168.1.5")}}
	allowed, blocked := filterAllowedIPs(addrs, false)
	if len(allowed) != 1 || !allowed[0].Equal(net.ParseIP("8.8.8.8")) || blocked == nil {
		t.Fatalf("混合解析应只放行公网 IP: allowed=%v blocked=%v", allowed, blocked)
	}
	allPrivate := []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}, {IP: net.ParseIP("192.168.1.5")}}
	allowed, blocked = filterAllowedIPs(allPrivate, false)
	if len(allowed) != 0 || blocked == nil {
		t.Fatalf("全部内网应无可用 IP: allowed=%v blocked=%v", allowed, blocked)
	}
	loop := []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}
	if a, _ := filterAllowedIPs(loop, true); len(a) != 1 {
		t.Fatal("allowLoopback=true 时应允许回环")
	}
	if a, _ := filterAllowedIPs(loop, false); len(a) != 0 {
		t.Fatal("allowLoopback=false 时应阻止回环")
	}
}

func TestSSRFBlocksPrivateTargetAndRedirect(t *testing.T) {
	// SSRF 防护默认关闭；启用 blockPrivateNetwork 后才阻止内网/回环/元数据
	eng := NewWithConfig(t.TempDir(), Config{BlockPrivateNetwork: true}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// 直接私网地址
	task, err := eng.Add("http://10.0.0.1/x.bin", Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	done, _ := eng.Wait(ctx, task.ID)
	if done.Status != StatusFailed || !strings.Contains(done.Error, "SSRF") {
		t.Fatalf("直接私网地址应被 SSRF 拦截，got status=%s err=%q", done.Status, done.Error)
	}
	// 公网/回环源重定向到私网：目标也要拦截
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer redir.Close()
	task2, err := eng.Add(redir.URL+"/go", Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	done2, _ := eng.Wait(ctx, task2.ID)
	if done2.Status != StatusFailed || !strings.Contains(done2.Error, "SSRF") {
		t.Fatalf("重定向到元数据地址应被 SSRF 拦截，got status=%s err=%q", done2.Status, done2.Error)
	}
}

// TestSSRFGuardOffByDefault：SSRF 防护默认关闭（默认允许内网/回环），可通过 blockPrivateNetwork 开关启用。
func TestSSRFGuardOffByDefault(t *testing.T) {
	t.Setenv(envAllowPrivateNetwork, "")
	t.Setenv(envBlockPrivateNetwork, "")
	eng := New(t.TempDir(), nil)
	if !allowPrivateNetwork(eng, Options{}) {
		t.Fatal("默认应允许访问内网/回环（SSRF 防护默认关闭）")
	}
	if err := eng.SetSetting("blockPrivateNetwork", true); err != nil {
		t.Fatal(err)
	}
	if allowPrivateNetwork(eng, Options{}) {
		t.Fatal("blockPrivateNetwork=true 时应阻止内网/回环")
	}
	if !allowPrivateNetwork(eng, Options{AllowPrivateNetwork: true}) {
		t.Fatal("启用防护时 allowPrivateNetwork=true 应显式放行")
	}
	if err := eng.UnsetSetting("blockPrivateNetwork"); err != nil {
		t.Fatal(err)
	}
	if !allowPrivateNetwork(eng, Options{}) {
		t.Fatal("关闭 blockPrivateNetwork 后应恢复默认允许")
	}
	// 显式 block 选项（任务级）也能启用防护
	eng2 := New(t.TempDir(), nil)
	if allowPrivateNetwork(eng2, Options{BlockPrivateNetwork: true}) {
		t.Fatal("Options.BlockPrivateNetwork=true 应阻止内网/回环")
	}
}

func TestHTMLProbeContentType(t *testing.T) {
	for _, ct := range []string{"text/html", "text/html; charset=utf-8", "application/xhtml+xml"} {
		if !isHTMLResponse(ct, nil) {
			t.Errorf("Content-Type %q 应识别为 HTML", ct)
		}
	}
	if isHTMLResponse("application/octet-stream", []byte("<html><body>x</body></html>")) == false {
		t.Error("HTML 前缀应被识别")
	}
	if isHTMLResponse("application/octet-stream", []byte("plain")) {
		t.Error("普通字节不应识别为 HTML")
	}
}

func TestSharePageHTMLWithRangeSupportRejected(t *testing.T) {
	page := []byte(`<html><head><title>share</title></head><body><a href="/s/x">x</a></body></html>`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(page)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(page[:1])
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(page)
	}))
	defer srv.Close()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task, err := eng.Add(srv.URL+"/s/abc", Options{Dir: t.TempDir(), sharePageHint: true})
	if err != nil {
		t.Fatal(err)
	}
	done, _ := eng.Wait(ctx, task.ID)
	if done.Status != StatusFailed || !strings.Contains(done.Error, "分享页面") {
		t.Fatalf("支持 Range 的分享页 HTML 也应失败，got status=%s err=%q", done.Status, done.Error)
	}
}

func TestGzipSharePageHTMLRejected(t *testing.T) {
	page := []byte(`<html><body><a href="/s/x">share</a></body></html>`)
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, _ = gz.Write(page)
	_ = gz.Close()
	raw := compressed.Bytes()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", fmt.Sprint(len(raw)))
		_, _ = w.Write(raw)
	}))
	defer srv.Close()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task, err := eng.Add(srv.URL+"/s/abc", Options{Dir: t.TempDir(), sharePageHint: true})
	if err != nil {
		t.Fatal(err)
	}
	done, _ := eng.Wait(ctx, task.ID)
	if done.Status != StatusFailed || !strings.Contains(done.Error, "分享页面") {
		t.Fatalf("gzip 压缩的分享页 HTML 也应被识别并拒绝，got status=%s err=%q", done.Status, done.Error)
	}
}

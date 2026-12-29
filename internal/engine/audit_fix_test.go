package engine

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// RelDir（含外部传入的 options.relDir）不得通过白名单内符号链接写出白名单。
func TestRelDirCannotEscapeAllowedDir(t *testing.T) {
	base := t.TempDir()
	allowed := filepath.Join(base, "allowed")
	outside := filepath.Join(base, "outside")
	_ = os.MkdirAll(allowed, 0o755)
	_ = os.MkdirAll(outside, 0o755)
	if err := os.Symlink(outside, filepath.Join(allowed, "rel")); err != nil {
		t.Skipf("symlink 不可用: %v", err)
	}
	eng := NewWithConfig(t.TempDir(), Config{AllowedDirRoots: []string{allowed}}, nil)
	if _, err := eng.Add("ftp://127.0.0.1:1/x.bin", Options{Dir: allowed, RelDir: "rel", Name: "pwn.bin"}); err == nil {
		t.Fatalf("指向白名单外的 RelDir 应在 Add 阶段被拒绝")
	}
	if _, err := eng.Add("ftp://127.0.0.1:1/x.bin", Options{Dir: allowed, RelDir: "../outside", Name: "pwn.bin"}); err == nil {
		t.Fatalf("包含 .. 的 RelDir 应被拒绝")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("outside 目录不应有任何文件：%d", len(entries))
	}
}

// 引擎级 BlockPrivateNetwork（如 serve --block-private，opts 未单独传）在 FTP 目录树展开阶段同样生效：
// 在拨号前就被 SSRF 拒绝，不会向私网 FTP 建立控制连接。
func TestEngineLevelSSRFBlocksFTPTreeResolve(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 16)
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			accepted <- struct{}{}
			_ = c.Close()
		}
	}()

	eng := NewWithConfig(t.TempDir(), Config{BlockPrivateNetwork: true}, nil)
	url := "ftp://" + ln.Addr().String() + "/"
	_, err = resolveFTPTreeEntries(context.Background(), url, Options{Resolver: "none"}, eng)
	if err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("引擎级 BlockPrivateNetwork 下 FTP 目录树连接应被 SSRF 拒绝，got %v", err)
	}
	select {
	case <-accepted:
		t.Fatalf("FTP 目录树被 SSRF 拒绝前不应建立 TCP 连接")
	default:
	}
	// opts 显式 allowPrivateNetwork=true 时可放行（走到连接本地监听）
	_, err = resolveFTPTreeEntries(context.Background(), url, Options{Resolver: "none", AllowPrivateNetwork: true}, eng)
	if err != nil && strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("显式 allowPrivateNetwork=true 不应被 SSRF 拒绝：%v", err)
	}
}

// 导出的 RunPostProcess 尊重 task.Options.BlockPrivateNetwork；webhook 完成后关闭 keep-alive 连接不泄漏。
func TestRunPostProcessExportedHonorsBlockPrivate(t *testing.T) {
	t.Setenv(envBlockPrivateNetwork, "")
	t.Setenv(envAllowPrivateNetwork, "")
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	f := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(f, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := &Task{URL: "https://example.com/f.txt", Dir: filepath.Dir(f), Name: "f.txt",
		Options: Options{BlockPrivateNetwork: true, Webhooks: []string{srv.URL}}}
	_, status, err := RunPostProcess(context.Background(), task)
	if hits != 0 || err == nil {
		t.Fatalf("BlockPrivateNetwork=true 的 task 调 RunPostProcess 不应发出回环 webhook：hits=%d status=%s err=%v", hits, status, err)
	}
	// 默认（未开 SSRF）正常发送，且结束后主动 CloseIdleConnections，不残留 keep-alive 连接
	task.Options = Options{Webhooks: []string{srv.URL}}
	_, _, err = RunPostProcess(context.Background(), task)
	if err != nil || hits != 1 {
		t.Fatalf("允许回环时 webhook 应成功：hits=%d err=%v", hits, err)
	}
}

// RealPath 对符号链接环（ELOOP）fail-closed，不回退为白名单内词法路径。
func TestRealPathSymlinkLoopFailClosed(t *testing.T) {
	allowed := t.TempDir()
	loop := filepath.Join(allowed, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Skipf("symlink 不可用: %v", err)
	}
	if _, err := RealPath(filepath.Join(loop, "sub")); err == nil {
		t.Fatalf("符号链接环应返回错误（fail-closed）")
	}
}

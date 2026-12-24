package engine

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeFTPServer 是一个最小被动模式 FTP 测试服务器，支持 USER/PASS/FEAT/TYPE/OPTS/
// PWD/CWD/MLSD/MLST/LIST/PASV/EPSV/SIZE/REST/RETR/QUIT。
type fakeFTPServer struct {
	t     *testing.T
	ln    net.Listener
	mu    sync.Mutex
	files map[string][]byte // 绝对路径（以 / 开头）→ 内容
}

func startFakeFTPServer(t *testing.T, files map[string][]byte) *fakeFTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake ftp: %v", err)
	}
	srv := &fakeFTPServer{t: t, ln: ln, files: files}
	go srv.acceptLoop()
	t.Cleanup(func() { _ = srv.ln.Close() })
	return srv
}

func (s *fakeFTPServer) addr() string { return s.ln.Addr().String() }

func (s *fakeFTPServer) acceptLoop() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.serveConn(c)
	}
}

func (s *fakeFTPServer) isDir(p string) bool {
	p = path.Clean(p)
	prefix := p
	if prefix != "/" {
		prefix += "/"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.files {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

func (s *fakeFTPServer) listDir(dir string) (names []string, isDirs []bool) {
	dir = path.Clean(dir)
	prefix := dir
	if prefix != "/" {
		prefix += "/"
	}
	seen := map[string]bool{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.files {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		rest := strings.TrimPrefix(k, prefix)
		if rest == "" {
			continue
		}
		parts := strings.SplitN(rest, "/", 2)
		name := parts[0]
		if seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
		isDirs = append(isDirs, len(parts) == 2)
	}
	return names, isDirs
}

func (s *fakeFTPServer) serveConn(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	writeLine := func(f string, args ...any) {
		_, _ = fmt.Fprintf(c, f+"\r\n", args...)
	}
	writeLine("220 fake ftp ready")
	var cwd = "/"
	var rest int64
	var pasvLn net.Listener
	closePasv := func() {
		if pasvLn != nil {
			_ = pasvLn.Close()
			pasvLn = nil
		}
	}
	defer closePasv()

	acceptData := func() (net.Conn, error) {
		if pasvLn == nil {
			return nil, fmt.Errorf("no pasv")
		}
		_ = pasvLn.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
		dc, err := pasvLn.Accept()
		closePasv()
		return dc, err
	}
	resolve := func(arg string) string {
		if arg == "" {
			return path.Clean(cwd)
		}
		if strings.HasPrefix(arg, "/") {
			return path.Clean(arg)
		}
		return path.Clean(path.Join(cwd, arg))
	}
	sendDirListing := func(remote string, mlsd bool) {
		p := resolve(remote)
		if !s.isDir(p) {
			writeLine("550 not a directory")
			return
		}
		dc, err := acceptData()
		if err != nil {
			writeLine("425 cannot open data connection")
			return
		}
		writeLine("150 here comes the directory listing")
		names, isDirs := s.listDir(p)
		for i, n := range names {
			if mlsd {
				typ := "file"
				sz := 0
				if isDirs[i] {
					typ = "dir"
				} else {
					s.mu.Lock()
					sz = len(s.files[path.Join(p, n)])
					s.mu.Unlock()
				}
				_, _ = fmt.Fprintf(dc, "type=%s;size=%d;modify=20260101000000; %s\r\n", typ, sz, n)
			} else {
				_, _ = fmt.Fprintf(dc, "-rw-r--r-- 1 ftp ftp 123 Jan 01 2026 %s\r\n", n)
			}
		}
		_ = dc.Close()
		writeLine("226 transfer complete")
	}

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		parts := strings.SplitN(line, " ", 2)
		cmd := strings.ToUpper(parts[0])
		arg := ""
		if len(parts) > 1 {
			arg = parts[1]
		}
		switch cmd {
		case "USER":
			writeLine("331 password required")
		case "PASS":
			writeLine("230 logged in")
		case "FEAT":
			_, _ = fmt.Fprintf(c, "211-Features:\r\n MLST Type*;Size*;Modify*;\r\n MLSD\r\n SIZE\r\n REST STREAM\r\n UTF8\r\n211 End\r\n")
		case "OPTS":
			writeLine("200 ok")
		case "TYPE":
			writeLine("200 type set")
		case "PWD":
			writeLine("257 %q is current directory", cwd)
		case "CWD":
			p := resolve(arg)
			if !s.isDir(p) {
				writeLine("550 no such directory")
				continue
			}
			cwd = p
			writeLine("250 directory changed")
		case "PASV":
			closePasv()
			l, lerr := net.Listen("tcp", "127.0.0.1:0")
			if lerr != nil {
				writeLine("425 pasv fail")
				continue
			}
			pasvLn = l
			port := l.Addr().(*net.TCPAddr).Port
			writeLine("227 Entering Passive Mode (127,0,0,1,%d,%d).", port>>8, port&255)
		case "EPSV":
			closePasv()
			l, lerr := net.Listen("tcp", "127.0.0.1:0")
			if lerr != nil {
				writeLine("425 pasv fail")
				continue
			}
			pasvLn = l
			port := l.Addr().(*net.TCPAddr).Port
			writeLine("229 Entering Extended Passive Mode (|||%d|)", port)
		case "MLST":
			p := resolve(arg)
			s.mu.Lock()
			data, isFile := s.files[p]
			s.mu.Unlock()
			if isFile {
				writeLine("250- listing")
				writeLine(" type=file;size=%d;modify=20260101000000; %s", len(data), p)
				writeLine("250 end")
			} else if s.isDir(p) {
				writeLine("250- listing")
				writeLine(" type=dir;modify=20260101000000; %s", p)
				writeLine("250 end")
			} else {
				writeLine("550 not found")
			}
		case "MLSD":
			sendDirListing(arg, true)
		case "LIST":
			sendDirListing(arg, false)
		case "REST":
			off, _ := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
			rest = off
			writeLine("350 restarting at %d", rest)
		case "SIZE":
			p := resolve(arg)
			s.mu.Lock()
			data, ok := s.files[p]
			s.mu.Unlock()
			if !ok {
				writeLine("550 no such file")
				continue
			}
			writeLine("213 %d", len(data))
		case "RETR":
			p := resolve(arg)
			s.mu.Lock()
			data, ok := s.files[p]
			s.mu.Unlock()
			if !ok {
				writeLine("550 no such file")
				continue
			}
			off := rest
			rest = 0
			if off > int64(len(data)) {
				off = int64(len(data))
			}
			dc, derr := acceptData()
			if derr != nil {
				writeLine("425 no data conn")
				continue
			}
			writeLine("150 opening binary mode data connection")
			_, _ = io.Copy(dc, strings.NewReader(string(data[off:])))
			_ = dc.Close()
			writeLine("226 transfer complete")
		case "QUIT":
			writeLine("221 bye")
			return
		default:
			writeLine("502 command not implemented")
		}
	}
}

func TestFTPResolveTreeAndDownload(t *testing.T) {
	files := map[string][]byte{
		"/root/a.txt":             []byte("alpha-content"),
		"/root/skip.log":          []byte("should be excluded"),
		"/root/sub/b.txt":         []byte("beta-sub-content"),
		"/root/sub/deep/c.txt":    []byte("gamma-deep-content"),
		"/root/sub/deep/d.log":    []byte("deep log excluded"),
		"/root/sub/deep/x4/d.txt": []byte("too-deep-for-depth2"),
		"/other/ignored.txt":      []byte("outside root"),
	}
	srv := startFakeFTPServer(t, files)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	rawURL := "ftp://user:pass@" + srv.addr() + "/root/"
	t.Run("ResolveFTPTree_depth_and_filter", func(t *testing.T) {
		items, err := ResolveFTPTree(ctx, rawURL, Options{
			MaxDepth:       2,
			IncludePattern: "*.txt",
			ExcludePattern: "skip",
		})
		if err != nil {
			t.Fatalf("ResolveFTPTree: %v", err)
		}
		gotURLs := map[string]bool{}
		for _, it := range items {
			if !strings.Contains(it.URL, "user:pass@") {
				t.Errorf("user info not preserved in URL: %s", it.URL)
			}
			u := mustParseURL(it.URL)
			gotURLs[u.Path] = true
		}
		for _, want := range []string{"/root/a.txt", "/root/sub/b.txt", "/root/sub/deep/c.txt"} {
			if !gotURLs[want] {
				t.Errorf("missing %s in %+v", want, items)
			}
		}
		for _, bad := range []string{"/root/skip.log", "/other/ignored.txt", "/root/sub/deep/x4/d.txt"} {
			if gotURLs[bad] {
				t.Errorf("unexpected %s in %+v", bad, items)
			}
		}
		// 上限 1 个文件
		one, err := ResolveFTPTree(ctx, rawURL, Options{MaxFiles: 1})
		if err != nil || len(one) != 1 {
			t.Fatalf("MaxFiles=1 should return 1 item, got %d err=%v", len(one), err)
		}
	})

	t.Run("ExpandAdd_downloads_tree_to_subdirs", func(t *testing.T) {
		outDir := t.TempDir()
		eng := New(t.TempDir(), nil)
		files2 := map[string][]byte{
			"/t/a.txt":     []byte("alpha-content"),
			"/t/sub/b.txt": []byte("beta-sub-content"),
		}
		srv2 := startFakeFTPServer(t, files2)
		tasks, err := eng.ExpandAdd(ctx, "ftp://user:pass@"+srv2.addr()+"/t/", Options{
			Dir:            outDir,
			Recursive:      true,
			MaxDepth:       1,
			ExcludePattern: "a.txt",
		})
		if err != nil {
			t.Fatalf("ExpandAdd: %v", err)
		}
		if len(tasks) != 1 {
			t.Fatalf("expected 1 task (sub/b.txt), got %d", len(tasks))
		}
		for _, tk := range tasks {
			final, werr := eng.Wait(ctx, tk.ID)
			if werr != nil || final.Status != StatusCompleted {
				t.Fatalf("task %s failed: %+v err=%v", tk.ID, final, werr)
			}
			if final.Options.Resolver != "none" || final.Options.Recursive {
				t.Errorf("subtask resolver/recursive flags not cleared: %+v", final.Options)
			}
		}
		bData, rerr := os.ReadFile(filepath.Join(outDir, "sub", "b.txt"))
		if rerr != nil || string(bData) != "beta-sub-content" {
			t.Fatalf("sub/b.txt content=%q err=%v", bData, rerr)
		}
		single, err := eng.ExpandAdd(ctx, "ftp://"+srv.addr()+"/root/a.txt", Options{Dir: outDir, Resolver: "none"})
		if err != nil || len(single) != 1 {
			t.Fatalf("single ftp ExpandAdd: %v tasks=%d", err, len(single))
		}
		// 等单文件任务下载完，避免子测试结束清理 TempDir 时后台还在写文件
		if final, werr := eng.Wait(ctx, single[0].ID); werr != nil || final.Status != StatusCompleted {
			t.Fatalf("single ftp task failed: %+v err=%v", final, werr)
		}
	})
}

func TestFTPNormalizeSubDir(t *testing.T) {
	base := t.TempDir()
	ok, err := NormalizeSubDir(base, "a/b")
	if err != nil || ok != filepath.Join(base, "a", "b") {
		t.Fatalf("NormalizeSubDir valid failed: %q err=%v", ok, err)
	}
	if got, err := NormalizeSubDir(base, ""); err != nil || got != base {
		t.Fatalf("empty rel should return base: %q err=%v", got, err)
	}
	for _, bad := range []string{"../escape", "a/../../escape", "..", "/abs/dir", "a/../..", `..\win`} {
		if got, err := NormalizeSubDir(base, bad); err == nil {
			t.Errorf("NormalizeSubDir(%q) should reject, got %q", bad, got)
		}
	}
}

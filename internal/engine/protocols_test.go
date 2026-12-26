package engine

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// ---- 最小 FTP 测试服务器 ----

func startFTPServer(t *testing.T, files map[string][]byte) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveFTPConn(c, files)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func serveFTPConn(c net.Conn, files map[string][]byte) {
	defer c.Close()
	r := bufio.NewReader(c)
	fmt.Fprintf(c, "220 test ftp\r\n")
	var rest int64
	var pasv net.Listener
	defer func() {
		if pasv != nil {
			_ = pasv.Close()
		}
	}()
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
			fmt.Fprintf(c, "331 need pass\r\n")
		case "PASS":
			fmt.Fprintf(c, "230 ok\r\n")
		case "FEAT":
			fmt.Fprintf(c, "211-Features:\r\n211 End\r\n")
		case "TYPE", "OPTS", "PWD", "CWD":
			fmt.Fprintf(c, "200 ok\r\n")
		case "PASV":
			if pasv != nil {
				_ = pasv.Close()
			}
			l, lerr := net.Listen("tcp", "127.0.0.1:0")
			if lerr != nil {
				fmt.Fprintf(c, "425 fail\r\n")
				continue
			}
			pasv = l
			port := l.Addr().(*net.TCPAddr).Port
			fmt.Fprintf(c, "227 Entering Passive Mode (127,0,0,1,%d,%d)\r\n", port>>8, port&255)
		case "REST":
			rest, _ = strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
			fmt.Fprintf(c, "350 restarting at %d\r\n", rest)
		case "SIZE":
			data, ok := files[arg]
			if !ok {
				fmt.Fprintf(c, "550 no such file\r\n")
				continue
			}
			fmt.Fprintf(c, "213 %d\r\n", len(data))
		case "RETR":
			data, ok := files[arg]
			if !ok {
				fmt.Fprintf(c, "550 no such file\r\n")
				continue
			}
			if pasv == nil {
				fmt.Fprintf(c, "425 use PASV\r\n")
				continue
			}
			off := rest
			rest = 0
			if off > int64(len(data)) {
				off = int64(len(data))
			}
			fmt.Fprintf(c, "150 opening data\r\n")
			dc, derr := pasv.Accept()
			if derr == nil {
				_, _ = dc.Write(data[off:])
				_ = dc.Close()
			}
			_ = pasv.Close()
			pasv = nil
			fmt.Fprintf(c, "226 transfer complete\r\n")
		case "QUIT":
			fmt.Fprintf(c, "221 bye\r\n")
			return
		default:
			fmt.Fprintf(c, "502 not implemented\r\n")
		}
	}
}

func TestFTPDownload(t *testing.T) {
	payload := makePayload(300 << 10)
	addr, stop := startFTPServer(t, map[string][]byte{"/blob.bin": payload})
	defer stop()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, err := eng.Add("ftp://user:pass@"+addr+"/blob.bin", Options{Dir: dir, Connections: 1})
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
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if shaOf(got) != shaOf(payload) {
		t.Fatal("ftp content mismatch")
	}
}

func TestFTPMultiConnectionDownload(t *testing.T) {
	payload := makePayload(4 << 20)
	addr, stop := startFTPServer(t, map[string][]byte{"/big.bin": payload})
	defer stop()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, err := eng.Add("ftp://user:pass@"+addr+"/big.bin", Options{
		Dir: dir, Connections: 4, MinSegmentSize: 256 << 10,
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
	if len(done.Segments) < 2 {
		t.Fatalf("应按多连接分片下载（segments=%d）", len(done.Segments))
	}
	// 2× 连接数的分片队列：4 连接 4MiB / 256KiB 应规划出 8 段（worker 动态领取，慢连接不拖累整体）
	if len(done.Segments) != 8 {
		t.Fatalf("分片队列应为 2× 连接数（4 连接 → 8 段），got %d", len(done.Segments))
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if shaOf(got) != shaOf(payload) {
		t.Fatal("ftp multi-connection content mismatch")
	}
}

// ---- 最小 SSH/SFTP 测试服务器 ----

func startSFTPServer(t *testing.T, user, pass string) (string, string, func()) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if c.User() == user && string(pw) == pass {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
	}
	cfg.AddHostKey(signer)
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					_ = c.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(ssh.UnknownChannelType, "only session")
						continue
					}
					ch, requests, err := newCh.Accept()
					if err != nil {
						continue
					}
					go func() {
						for req := range requests {
							if req.Type == "subsystem" {
								_ = req.Reply(true, nil)
								srv, serr := sftp.NewServer(ch)
								if serr == nil {
									_ = srv.Serve()
									_ = srv.Close()
								}
								return
							}
							_ = req.Reply(false, nil)
						}
					}()
				}
				_ = sc.Close()
			}(c)
		}
	}()
	return ln.Addr().String(), pubLine, func() { _ = ln.Close() }
}

func TestSFTPDownload(t *testing.T) {
	dir := t.TempDir()
	payload := makePayload(200 << 10)
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "blob.bin")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	addr, pubLine, stop := startSFTPServer(t, "u", "p")
	defer stop()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, err := eng.Add("sftp://u:p@"+addr+src, Options{Dir: dir, Connections: 1, SSHHostKey: pubLine})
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
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if shaOf(got) != shaOf(payload) {
		t.Fatal("sftp content mismatch")
	}
}

func TestSFTPHostKeyVerification(t *testing.T) {
	dir := t.TempDir()
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "blob.bin")
	if err := os.WriteFile(src, makePayload(64<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	addr, pubLine, stop := startSFTPServer(t, "u", "p")
	defer stop()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 未配置 sshHostKey / sshKnownHosts → 默认拒绝（不再无条件跳过主机密钥校验）
	task, err := eng.Add("sftp://u:p@"+addr+src, Options{Dir: dir, Connections: 1})
	if err != nil {
		t.Fatal(err)
	}
	done, _ := eng.Wait(ctx, task.ID)
	if done.Status != StatusFailed || !(strings.Contains(done.Error, "主机密钥") || strings.Contains(done.Error, "known_hosts") || strings.Contains(done.Error, "knownhosts")) {
		t.Fatalf("默认应要求主机密钥校验，got status=%s err=%q", done.Status, done.Error)
	}
	// 显式关闭校验 → 可以下载
	taskInsecure, err := eng.Add("sftp://u:p@"+addr+src, Options{Dir: dir, Connections: 1, SSHInsecureIgnoreHostKey: true})
	if err != nil {
		t.Fatal(err)
	}
	doneInsecure, _ := eng.Wait(ctx, taskInsecure.ID)
	if doneInsecure.Status != StatusCompleted {
		t.Fatalf("显式 sshInsecureIgnoreHostKey=true 应允许下载，got status=%s err=%q", doneInsecure.Status, doneInsecure.Error)
	}
	// 显式给了不存在的 known_hosts → 拒绝
	taskBad, err := eng.Add("sftp://u:p@"+addr+src, Options{Dir: dir, Connections: 1, SSHKnownHosts: filepath.Join(t.TempDir(), "no-such-known-hosts")})
	if err != nil {
		t.Fatal(err)
	}
	doneBad, _ := eng.Wait(ctx, taskBad.ID)
	if doneBad.Status != StatusFailed || !strings.Contains(doneBad.Error, "known_hosts") {
		t.Fatalf("expected known_hosts error, got status=%s err=%q", doneBad.Status, doneBad.Error)
	}
	// 错误的主机公钥 → 拒绝
	other := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
	task2, err := eng.Add("sftp://u:p@"+addr+src, Options{Dir: dir, Connections: 1, SSHHostKey: other})
	if err != nil {
		t.Fatal(err)
	}
	done2, _ := eng.Wait(ctx, task2.ID)
	if done2.Status != StatusFailed || !strings.Contains(done2.Error, "mismatch") {
		t.Fatalf("expected host key mismatch, got status=%s err=%q", done2.Status, done2.Error)
	}
	// 正确的主机公钥 → 成功
	task3, err := eng.Add("sftp://u:p@"+addr+src, Options{Dir: dir, Connections: 1, SSHHostKey: pubLine})
	if err != nil {
		t.Fatal(err)
	}
	done3, _ := eng.Wait(ctx, task3.ID)
	if done3.Status != StatusCompleted {
		t.Fatalf("expected success with correct host key, got status=%s err=%q", done3.Status, done3.Error)
	}
}

// TestFTPDoesNotResumeStalePartFromOtherTask：新任务不能继承同名残留 .part（否则会把不同文件拼在一起）。
func TestFTPDoesNotResumeStalePartFromOtherTask(t *testing.T) {
	payload := []byte("0123456789-ftp-payload")
	srv := startFakeFTPServer(t, map[string][]byte{"/x.bin": payload})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.bin.part"), []byte("XXXX"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	task, err := eng.Add("ftp://user:pass@"+srv.addr()+"/x.bin", Options{Dir: dir, Name: "x.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if f, werr := eng.Wait(ctx, task.ID); werr != nil || f.Status != StatusCompleted {
		t.Fatalf("ftp task failed: %+v err=%v", f, werr)
	}
	got, err := os.ReadFile(filepath.Join(dir, "x.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("stale .part 被错误续传：got %q want %q", got, payload)
	}
}

// TestSFTPDoesNotResumeStalePartFromOtherTask：同上（SFTP）。
func TestSFTPDoesNotResumeStalePartFromOtherTask(t *testing.T) {
	payload := []byte("0123456789-sftp-payload")
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "blob.bin")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	addr, pubLine, stop := startSFTPServer(t, "u", "p")
	defer stop()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "blob.bin.part"), []byte("ZZZZ"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	task, err := eng.Add("sftp://u:p@"+addr+src, Options{Dir: dir, Name: "blob.bin", Connections: 1, SSHHostKey: pubLine})
	if err != nil {
		t.Fatal(err)
	}
	if f, werr := eng.Wait(ctx, task.ID); werr != nil || f.Status != StatusCompleted {
		t.Fatalf("sftp task failed: %+v err=%v", f, werr)
	}
	got, err := os.ReadFile(filepath.Join(dir, "blob.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("stale .part 被错误续传：got %q want %q", got, payload)
	}
}

package engine

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// startSOCKS5TestServer 启动一个最小 SOCKS5 CONNECT 代理（可要求用户名/密码），用于测试
// kernel 的 socks5:// 代理路径。只支持 CONNECT + 无认证/用户名密码认证。
func startSOCKS5TestServer(t *testing.T, user, pass string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(15 * time.Second))
				br := bufio.NewReader(c)
				ver, err := br.ReadByte()
				if err != nil || ver != 5 {
					return
				}
				n, err := br.ReadByte()
				if err != nil {
					return
				}
				methods := make([]byte, int(n))
				if _, err := io.ReadFull(br, methods); err != nil {
					return
				}
				auth := user != ""
				want := byte(0)
				if auth {
					want = 2
				}
				found := false
				for _, m := range methods {
					if m == want {
						found = true
						break
					}
				}
				if !found {
					_, _ = c.Write([]byte{5, 0xff})
					return
				}
				_, _ = c.Write([]byte{5, want})
				if auth {
					av, _ := br.ReadByte()
					ulen, _ := br.ReadByte()
					u := make([]byte, int(ulen))
					_, _ = io.ReadFull(br, u)
					plen, _ := br.ReadByte()
					p := make([]byte, int(plen))
					_, _ = io.ReadFull(br, p)
					if av != 1 || string(u) != user || string(p) != pass {
						_, _ = c.Write([]byte{1, 1})
						return
					}
					_, _ = c.Write([]byte{1, 0})
				}
				// CONNECT request
				hdr := make([]byte, 4)
				if _, err := io.ReadFull(br, hdr); err != nil {
					return
				}
				if hdr[0] != 5 || hdr[1] != 1 {
					_, _ = c.Write([]byte{5, 7, 0, 1, 0, 0, 0, 0, 0, 0})
					return
				}
				var host string
				switch hdr[3] {
				case 1: // IPv4
					b := make([]byte, 4)
					if _, err := io.ReadFull(br, b); err != nil {
						return
					}
					host = net.IP(b).String()
				case 3: // domain
					l, err := br.ReadByte()
					if err != nil {
						return
					}
					b := make([]byte, int(l))
					if _, err := io.ReadFull(br, b); err != nil {
						return
					}
					host = string(b)
				case 4: // IPv6
					b := make([]byte, 16)
					if _, err := io.ReadFull(br, b); err != nil {
						return
					}
					host = net.IP(b).String()
				default:
					_, _ = c.Write([]byte{5, 8, 0, 1, 0, 0, 0, 0, 0, 0})
					return
				}
				portBuf := make([]byte, 2)
				if _, err := io.ReadFull(br, portBuf); err != nil {
					return
				}
				port := int(binary.BigEndian.Uint16(portBuf))
				up, err := net.DialTimeout("tcp", net.JoinHostPort(host, fmt.Sprint(port)), 5*time.Second)
				if err != nil {
					_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
					return
				}
				defer up.Close()
				_, _ = c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
				// 缓存 reader 里可能已有的数据（CONNECT 后客户端紧跟着 TLS/HTTP）
				go func() {
					if _, err := io.Copy(up, br); err == nil {
						if tc, ok := up.(*net.TCPConn); ok {
							_ = tc.CloseWrite()
						}
					}
				}()
				_, _ = io.Copy(c, up)
			}(c)
		}
	}()
	return ln.Addr().String()
}

func TestSOCKS5ProxyDownload(t *testing.T) {
	payload := makePayload(512 << 10)
	srv := rangeServer(payload, `"socks-etag"`, true)
	defer srv.Close()
	proxyAddr := startSOCKS5TestServer(t, "", "")

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, err := eng.Add(srv.URL+"/f.bin", Options{
		Dir: dir, Name: "f.bin", Connections: 2, MinSegmentSize: 128 << 10,
		Proxy: "socks5://" + proxyAddr,
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, err := os.ReadFile(filepath.Join(dir, "f.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatal("payload mismatch")
	}
}

func TestSOCKS5ProxyAuthDownload(t *testing.T) {
	payload := makePayload(256 << 10)
	srv := rangeServer(payload, `"socks-auth"`, true)
	defer srv.Close()
	proxyAddr := startSOCKS5TestServer(t, "user", "pass")

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, err := eng.Add(srv.URL+"/f.bin", Options{
		Dir: dir, Name: "f.bin", Connections: 1, MinSegmentSize: 64 << 10,
		Proxy: "socks5h://user:pass@" + proxyAddr,
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, err := os.ReadFile(filepath.Join(dir, "f.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatal("payload mismatch")
	}
}

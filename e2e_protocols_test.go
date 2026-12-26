package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// ---------------- 本地测试服务器（FTP / SFTP / BT seeder） ----------------

func e2eStartFTPServer(t *testing.T, files map[string][]byte) (string, func()) {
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
			go e2eServeFTP(c, files)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func e2eServeFTP(c net.Conn, files map[string][]byte) {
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

func e2eStartSFTPServer(t *testing.T, user, pass string) (string, func()) {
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
			return nil, fmt.Errorf("denied")
		},
	}
	cfg.AddHostKey(signer)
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
	return ln.Addr().String(), func() { _ = ln.Close() }
}

type e2eSeeder struct {
	peerAddr string
	torrent  []byte
	infoHash string
	payload  []byte
	name     string
}

func e2eStartSeeder(t *testing.T, name string, payload []byte) *e2eSeeder {
	t.Helper()
	seedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(seedDir, name), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	info := metainfo.Info{PieceLength: 32 << 10}
	if err := info.BuildFromFilePath(filepath.Join(seedDir, name)); err != nil {
		t.Fatal(err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := &metainfo.MetaInfo{InfoBytes: infoBytes}
	scfg := torrent.NewDefaultClientConfig()
	scfg.DataDir = seedDir
	scfg.Seed = true
	scfg.NoDHT = true
	scfg.DisableTrackers = true
	scfg.NoDefaultPortForwarding = true
	seeder, err := torrent.NewClient(scfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seeder.Close() })
	st, err := seeder.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	<-st.GotInfo()
	if err := st.VerifyDataContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	peerAddr := ""
	for _, a := range seeder.ListenAddrs() {
		host, port, serr := net.SplitHostPort(a.String())
		if serr != nil {
			continue
		}
		if host == "::" || host == "0.0.0.0" || host == "" {
			host = "127.0.0.1"
		}
		peerAddr = net.JoinHostPort(host, port)
		break
	}
	if peerAddr == "" {
		t.Skip("seeder has no listen address")
	}
	tb, err := bencode.Marshal(mi)
	if err != nil {
		t.Fatal(err)
	}
	ih := mi.HashInfoBytes()
	return &e2eSeeder{peerAddr: peerAddr, torrent: tb, infoHash: ih.HexString(), payload: payload, name: name}
}

// ---------------- 本地 HTTP 资源（HTTP/Metalink/HLS/DASH/BT .torrent） ----------------

func e2eStartHTTPServer(t *testing.T, payload []byte, seed *e2eSeeder) *httptest.Server {
	t.Helper()
	hls0 := bytes.Repeat([]byte{0x41}, 4096)
	hls1 := bytes.Repeat([]byte{0x42}, 4096)
	dashInit := []byte("DASHINIT")
	dash1 := bytes.Repeat([]byte{0x43}, 2048)
	dash2 := bytes.Repeat([]byte{0x44}, 2048)
	sum := sha256.Sum256(payload)
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/file.bin", func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.WriteHeader(200)
			_, _ = w.Write(payload)
			return
		}
		var start, end int
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			start = 0
			end = len(payload) - 1
		}
		if end >= len(payload) || end < start {
			end = len(payload) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(206)
		_, _ = w.Write(payload[start : end+1])
	})
	mux.HandleFunc("/a.meta4", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink"><files><file name="ml.bin"><size>%d</size><hash type="sha-256">%s</hash><url priority="1">%s/file.bin</url></file></files></metalink>`,
			len(payload), hex.EncodeToString(sum[:]), srv.URL)
	})
	mux.HandleFunc("/hls.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:4,\n%s/hls-0.ts\n#EXTINF:4,\n%s/hls-1.ts\n#EXT-X-ENDLIST\n", srv.URL, srv.URL)
	})
	mux.HandleFunc("/hls-0.ts", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(hls0) })
	mux.HandleFunc("/hls-1.ts", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(hls1) })
	mux.HandleFunc("/dash.mpd", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<?xml version="1.0"?>
<MPD type="static" mediaPresentationDuration="PT8S" minBufferTime="PT2S"><Period><AdaptationSet mimeType="video/mp4"><Representation id="v" bandwidth="100000"><SegmentTemplate timescale="1" duration="4" startNumber="1" initialization="%s/dash-init.bin" media="%s/dash-$Number$.bin"/></Representation></AdaptationSet></Period></MPD>`, srv.URL, srv.URL)
	})
	mux.HandleFunc("/dash-init.bin", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(dashInit) })
	mux.HandleFunc("/dash-1.bin", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(dash1) })
	mux.HandleFunc("/dash-2.bin", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(dash2) })
	if seed != nil {
		mux.HandleFunc("/bt.torrent", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(seed.torrent) })
	}
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// ---------------- 协议驱动：NDJSON serve / aria2 JSON-RPC ----------------

type ndjsonClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	events chan map[string]any
}

func e2eStartServe(t *testing.T, bin, stateDir string) *ndjsonClient {
	t.Helper()
	cmd := exec.Command(bin, "serve", "--state", stateDir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := &ndjsonClient{cmd: cmd, stdin: stdin, events: make(chan map[string]any, 256)}
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var ev map[string]any
			if json.Unmarshal(sc.Bytes(), &ev) == nil {
				select {
				case c.events <- ev:
				default:
				}
			}
		}
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return c
}

func (c *ndjsonClient) send(v any) {
	raw, _ := json.Marshal(v)
	_, _ = c.stdin.Write(append(raw, '\n'))
}

func (c *ndjsonClient) add(urls []string, options map[string]any) (string, error) {
	c.send(map[string]any{"op": "add", "urls": urls, "options": options})
	deadline := time.After(120 * time.Second)
	for {
		select {
		case ev := <-c.events:
			if ev["ev"] == "added" {
				if id, ok := ev["id"].(string); ok {
					return id, nil
				}
			}
			if ev["ev"] == "error" {
				return "", fmt.Errorf("%v", ev["message"])
			}
		case <-deadline:
			return "", fmt.Errorf("timeout waiting for added")
		}
	}
}

func (c *ndjsonClient) waitDone(id string, timeout time.Duration) error {
	c.send(map[string]any{"op": "list"})
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-c.events:
			if ev["ev"] == "state" && ev["id"] == id {
				if ev["status"] == "completed" {
					return nil
				}
				if ev["status"] == "failed" || ev["status"] == "canceled" {
					return fmt.Errorf("task %s: %v", id, ev["error"])
				}
			}
		case <-deadline:
			return fmt.Errorf("timeout waiting task %s", id)
		}
	}
}

type rpcClient struct {
	base string
}

func e2eFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func e2eStartRPC(t *testing.T, bin, stateDir string) *rpcClient {
	t.Helper()
	port := e2eFreePort(t)
	cmd := exec.Command(bin, "rpc", "--listen", fmt.Sprintf("127.0.0.1:%d", port), "--state", stateDir)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	base := fmt.Sprintf("http://127.0.0.1:%d/jsonrpc", port)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := rpcCall(base, "aria2.getVersion"); err == nil {
			return &rpcClient{base: base}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("rpc server did not start on %s", base)
	return nil
}

func rpcCall(base, method string, params ...any) (map[string]any, error) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": method, "params": params})
	resp, err := http.Post(base, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if e, ok := out["error"].(map[string]any); ok {
		return out, fmt.Errorf("%v: %v", e["code"], e["message"])
	}
	return out, nil
}

func (r *rpcClient) addTorrent(tb []byte, options map[string]any) (string, error) {
	out, err := rpcCall(r.base, "aria2.addTorrent", base64.StdEncoding.EncodeToString(tb), []string{}, options)
	if err != nil {
		return "", err
	}
	gid, _ := out["result"].(string)
	return gid, nil
}

func (r *rpcClient) addURI(urls []string, options map[string]any) (string, error) {
	out, err := rpcCall(r.base, "aria2.addUri", urls, options)
	if err != nil {
		return "", err
	}
	gid, _ := out["result"].(string)
	return gid, nil
}

func (r *rpcClient) waitComplete(gid string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out, err := rpcCall(r.base, "aria2.tellStatus", gid)
		if err != nil {
			return err
		}
		res, _ := out["result"].(map[string]any)
		switch res["status"] {
		case "complete":
			return nil
		case "error", "removed":
			return fmt.Errorf("status=%v errorCode=%v errorMessage=%v", res["status"], res["errorCode"], res["errorMessage"])
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting gid %s", gid)
}

// ---------------- 全协议 e2e ----------------

type protoCase struct {
	name       string
	url        string
	ndjsonOpts map[string]any // 追加到 options（dir/out 由测试填）
	rpcOpts    map[string]any // aria2 选项
	torrent    []byte         // 非空则 RPC 用 addTorrent
	want       []byte
	wantName   string
}

func e2eRun(t *testing.T, bin string, server *httptest.Server, ftpAddr, sftpAddr string, sftpSrc string, seed *e2eSeeder, payload []byte) {
	t.Helper()
	hlsWant := append(bytes.Repeat([]byte{0x41}, 4096), bytes.Repeat([]byte{0x42}, 4096)...)
	dashWant := append([]byte("DASHINIT"), append(bytes.Repeat([]byte{0x43}, 2048), bytes.Repeat([]byte{0x44}, 2048)...)...)
	cases := []protoCase{
		{name: "HTTP", url: server.URL + "/file.bin", want: payload, wantName: "http.bin"},
		{name: "Metalink", url: server.URL + "/a.meta4", want: payload, wantName: "ml.bin"},
		{name: "HLS", url: server.URL + "/hls.m3u8", want: hlsWant, wantName: "hls.ts"},
		{name: "DASH", url: server.URL + "/dash.mpd", want: dashWant, wantName: "dash.mp4"},
		{name: "FTP", url: "ftp://" + ftpAddr + "/ftp.bin", want: payload, wantName: "ftp.bin"},
		{name: "SFTP", url: "sftp://u:p@" + sftpAddr + sftpSrc, want: payload, wantName: "sftp.bin",
			ndjsonOpts: map[string]any{"sshInsecureIgnoreHostKey": true},
			rpcOpts:    map[string]any{"ssh-insecure-ignore-host-key": "true"}},
		{name: "BT", url: server.URL + "/bt.torrent", want: payload, wantName: seed.name,
			ndjsonOpts: map[string]any{"btPeers": []string{seed.peerAddr}},
			rpcOpts:    map[string]any{"bt-peers": []string{seed.peerAddr}},
			torrent:    seed.torrent},
		{name: "Magnet", url: "magnet:?xt=urn:btih:" + seed.infoHash, want: payload, wantName: seed.name,
			ndjsonOpts: map[string]any{"btPeers": []string{seed.peerAddr}},
			rpcOpts:    map[string]any{"bt-peers": []string{seed.peerAddr}}},
	}

	for _, tc := range cases {
		tc := tc
		t.Run("NDJSON/"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			state := t.TempDir()
			cli := e2eStartServe(t, bin, state)
			opts := map[string]any{"dir": dir, "connections": 4, "name": tc.wantName}
			for k, v := range tc.ndjsonOpts {
				opts[k] = v
			}
			id, err := cli.add([]string{tc.url}, opts)
			if err != nil {
				t.Fatalf("add: %v", err)
			}
			if err := cli.waitDone(id, 90*time.Second); err != nil {
				t.Fatalf("wait: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(dir, tc.wantName))
			if err != nil {
				t.Fatalf("read output: %v", err)
			}
			if sha256.Sum256(got) != sha256.Sum256(tc.want) {
				t.Fatalf("content mismatch (got %d bytes, want %d)", len(got), len(tc.want))
			}
		})
		t.Run("RPC/"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			state := t.TempDir()
			cli := e2eStartRPC(t, bin, state)
			opts := map[string]any{"dir": dir, "split": "4"}
			if tc.name != "Metalink" && tc.name != "HLS" && tc.name != "DASH" {
				opts["out"] = tc.wantName
			}
			for k, v := range tc.rpcOpts {
				opts[k] = v
			}
			var gid string
			var err error
			if len(tc.torrent) > 0 {
				gid, err = cli.addTorrent(tc.torrent, opts)
			} else {
				gid, err = cli.addURI([]string{tc.url}, opts)
			}
			if err != nil {
				t.Fatalf("add: %v", err)
			}
			if err := cli.waitComplete(gid, 90*time.Second); err != nil {
				t.Fatalf("wait: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(dir, tc.wantName))
			if err != nil {
				t.Fatalf("read output: %v", err)
			}
			if sha256.Sum256(got) != sha256.Sum256(tc.want) {
				t.Fatalf("content mismatch (got %d bytes, want %d)", len(got), len(tc.want))
			}
		})
	}
}

var (
	e2eBuildOnce sync.Once
	e2eBinPath   string
	e2eBuildErr  error
)

func e2eBinary(t *testing.T) string {
	t.Helper()
	e2eBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "tts-kernel-e2e-bin-*")
		if err != nil {
			e2eBuildErr = err
			return
		}
		e2eBinPath = filepath.Join(dir, "tts-kernel")
		cmd := exec.Command("go", "build", "-o", e2eBinPath, ".")
		out, err := cmd.CombinedOutput()
		if err != nil {
			e2eBuildErr = fmt.Errorf("go build: %v\n%s", err, out)
		}
	})
	if e2eBuildErr != nil {
		t.Fatalf("build kernel: %v", e2eBuildErr)
	}
	return e2eBinPath
}

// TestE2EAllProtocolsBothProtocols 对每个协议分别走 NDJSON over stdio（serve）与 aria2 JSON-RPC（rpc）。
// 覆盖：HTTP、Metalink、HLS、DASH、FTP、SFTP、BT(.torrent)、Magnet。
// ED2K 依赖公网 eMule 网络，单独在 TestE2EED2K 中（默认短超时，网络不可达则跳过）。
func TestE2EAllProtocolsBothProtocols(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping e2e in short mode")
	}
	bin := e2eBinary(t)
	payload := make([]byte, 300*1024)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	seed := e2eStartSeeder(t, "bt-payload.bin", payload)
	server := e2eStartHTTPServer(t, payload, seed)
	ftpAddr, ftpStop := e2eStartFTPServer(t, map[string][]byte{"/ftp.bin": payload})
	defer ftpStop()
	sftpAddr, sftpStop := e2eStartSFTPServer(t, "u", "p")
	defer sftpStop()
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "sftp-src.bin")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	e2eRun(t, bin, server, ftpAddr, sftpAddr, src, seed, payload)
}

// TestE2EED2K 尝试真实 ED2K 下载（依赖公网 eMule 网络；不可达则跳过）。
func TestE2EED2K(t *testing.T) {
	link := os.Getenv("DSH_E2E_ED2K_LINK")
	if link == "" {
		t.Skip("set DSH_E2E_ED2K_LINK to a real ed2k:// link to run the ED2K e2e")
	}
	bin := e2eBinary(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	dir := t.TempDir()
	state := t.TempDir()
	cmd := exec.CommandContext(ctx, bin, "serve", "--state", state)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() }()
	raw, _ := json.Marshal(map[string]any{"op": "add", "url": link, "options": map[string]any{"dir": dir, "connections": 2}})
	_, _ = stdin.Write(append(raw, '\n'))
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	id := ""
	for sc.Scan() {
		var ev map[string]any
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		if ev["ev"] == "added" {
			id, _ = ev["id"].(string)
		}
		if ev["ev"] == "error" {
			t.Fatalf("ed2k add error: %v", ev["message"])
		}
		if ev["ev"] == "state" && ev["id"] == id {
			switch ev["status"] {
			case "completed":
				return
			case "failed", "canceled":
				t.Fatalf("ed2k task ended %v: %v", ev["status"], ev["error"])
			}
		}
	}
}

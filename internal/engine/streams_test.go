package engine

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func encryptAES128(t *testing.T, plain, key, iv []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	p := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(p))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, p)
	return out
}

func seqIV(seq int64) []byte {
	iv := make([]byte, 16)
	binary.BigEndian.PutUint64(iv[8:], uint64(seq))
	return iv
}

func serveStatic(t *testing.T, files map[string][]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	}))
}

func TestHLSDownload(t *testing.T) {
	files := map[string][]byte{
		"/media.m3u8": []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:2,\ns0.ts\n#EXTINF:2,\ns1.ts\n#EXTINF:2,\ns2.ts\n#EXT-X-ENDLIST\n"),
		"/s0.ts":      []byte("AAA"),
		"/s1.ts":      []byte("BBB"),
		"/s2.ts":      []byte("CCC"),
	}
	srv := serveStatic(t, files)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/media.m3u8", Options{Dir: dir, Connections: 3})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if string(got) != "AAABBBCCC" {
		t.Fatalf("hls concat = %q", got)
	}
	if done.Protocol != string(ProtocolHLS) {
		t.Fatalf("protocol=%s", done.Protocol)
	}
}

func TestHLSMasterPicksHighestBandwidth(t *testing.T) {
	m := map[string][]byte{}
	m["/master.m3u8"] = []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=900\nhigh.m3u8\n")
	m["/low.m3u8"] = []byte("#EXTM3U\n#EXTINF:2,\nl.ts\n#EXT-X-ENDLIST\n")
	m["/high.m3u8"] = []byte("#EXTM3U\n#EXTINF:2,\nh.ts\n#EXT-X-ENDLIST\n")
	m["/l.ts"] = []byte("LOW")
	m["/h.ts"] = []byte("HIGH")
	srv := serveStatic(t, m)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/master.m3u8", Options{Dir: dir, Connections: 2})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if string(got) != "HIGH" {
		t.Fatalf("expected highest bandwidth variant, got %q", got)
	}
}

func TestHLSAES128(t *testing.T) {
	key := []byte("0123456789abcdef")
	plain := [][]byte{[]byte("first-segment-data"), []byte("second-segment-data"), []byte("third")}
	files := map[string][]byte{"/key.bin": key}
	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n")
	for i, p := range plain {
		enc := encryptAES128(t, p, key, seqIV(int64(i)))
		name := fmt.Sprintf("e%d.ts", i)
		files["/"+name] = enc
		playlist.WriteString(fmt.Sprintf("#EXTINF:2,\n%s\n", name))
	}
	playlist.WriteString("#EXT-X-ENDLIST\n")
	files["/enc.m3u8"] = []byte(playlist.String())
	srv := serveStatic(t, files)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/enc.m3u8", Options{Dir: dir, Connections: 3})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	want := "first-segment-datasecond-segment-datathird"
	if string(got) != want {
		t.Fatalf("aes hls = %q want %q", got, want)
	}
}

func TestHLSAES128LargeSegmentStreaming(t *testing.T) {
	key := []byte("0123456789abcdef")
	// 超过 128KiB 的流式缓冲区，且长度不是 16 的倍数，覆盖跨块 CBC 状态与 PKCS#7 去填充。
	plain := bytes.Repeat([]byte("0123456789abcdef"), 40000)
	plain = append(plain, []byte("tail")...)
	enc := encryptAES128(t, plain, key, seqIV(0))
	files := map[string][]byte{
		"/key.bin":  key,
		"/big.ts":   enc,
		"/enc.m3u8": []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n#EXTINF:2,\nbig.ts\n#EXT-X-ENDLIST\n"),
	}
	srv := serveStatic(t, files)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/enc.m3u8", Options{Dir: dir, Connections: 2})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if !bytes.Equal(got, plain) {
		t.Fatalf("large aes hls mismatch: got %d bytes want %d", len(got), len(plain))
	}
}

func TestDASHAudioVideoTracksDownloadInParallel(t *testing.T) {
	m := map[string][]byte{
		"/manifest.mpd": []byte(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" mediaPresentationDuration="PT4S" type="static">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v" bandwidth="1000">
        <SegmentTemplate timescale="1" duration="2" startNumber="1" initialization="v-init.mp4" media="v$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio">
      <Representation id="a" bandwidth="100">
        <SegmentTemplate timescale="1" duration="2" startNumber="1" initialization="a-init.mp4" media="a$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`),
		"/v-init.mp4": []byte("VINIT"),
		"/v1.m4s":     []byte("v1"),
		"/v2.m4s":     []byte("v2"),
		"/a-init.mp4": []byte("AINIT"),
		"/a1.m4s":     []byte("a1"),
		"/a2.m4s":     []byte("a2"),
	}
	audioSeen := make(chan struct{})
	var audioOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v") {
			// 视频轨请求必须等到音频轨请求出现：串行下载会等到超时失败
			select {
			case <-audioSeen:
			case <-time.After(2 * time.Second):
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/a") {
			audioOnce.Do(func() { close(audioSeen) })
		}
		if data, ok := m[r.URL.Path]; ok {
			_, _ = w.Write(data)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/manifest.mpd", Options{Dir: dir, Connections: 4, MuxMode: "none"})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if len(done.Files) != 2 {
		t.Fatalf("expected 2 track files, got %v", done.Files)
	}
	if v, _ := os.ReadFile(done.Files[0]); string(v) != "VINITv1v2" {
		t.Fatalf("video track = %q", v)
	}
	if a, _ := os.ReadFile(done.Files[1]); string(a) != "AINITa1a2" {
		t.Fatalf("audio track = %q", a)
	}
}

func TestHLSAES128RustDecryptPath(t *testing.T) {
	tool := findRustTool()
	if tool == "" {
		t.Skip("未找到 dsh-dl-rs，跳过 Rust 解密路径测试")
	}
	key := []byte("0123456789abcdef")
	plain := bytes.Repeat([]byte("rust-decrypt-0123456789"), 1<<16) // ~1.3MiB
	iv := seqIV(7)
	enc := encryptAES128(t, plain, key, iv)
	dst := filepath.Join(t.TempDir(), "plain.bin")
	k := &hlsKey{method: "AES-128", uri: "key.bin"}
	n, err := (&Engine{}).decryptHLSToFile(context.Background(), bytes.NewReader(enc), dst, key, k, 7)
	if err != nil {
		t.Fatalf("Rust decrypt: %v", err)
	}
	if n != int64(len(plain)) {
		t.Fatalf("Rust decrypt size=%d want %d", n, len(plain))
	}
	got, _ := os.ReadFile(dst)
	if !bytes.Equal(got, plain) {
		t.Fatalf("Rust decrypt content mismatch")
	}
}

func TestDASHSegmentTemplate(t *testing.T) {
	files := map[string][]byte{
		"/manifest.mpd": []byte(`<?xml version="1.0" encoding="UTF-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" mediaPresentationDuration="PT6S" type="static">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v1" bandwidth="1000">
        <SegmentTemplate timescale="1" duration="2" startNumber="1" initialization="init.mp4" media="seg-$Number%03d$.m4s"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`),
		"/init.mp4":    []byte("INIT"),
		"/seg-001.m4s": []byte("one"),
		"/seg-002.m4s": []byte("two"),
		"/seg-003.m4s": []byte("three"),
	}
	srv := serveStatic(t, files)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/manifest.mpd", Options{Dir: dir, Connections: 3})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if string(got) != "INITonetwothree" {
		t.Fatalf("dash concat = %q", got)
	}
	if done.Protocol != string(ProtocolDASH) {
		t.Fatalf("protocol=%s", done.Protocol)
	}
}

func TestHLSSpeedLimitApplied(t *testing.T) {
	seg := bytes.Repeat([]byte("x"), 64<<10)
	m := map[string][]byte{}
	var pl strings.Builder
	pl.WriteString("#EXTM3U\n")
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("sp%d.ts", i)
		m["/"+name] = seg
		pl.WriteString(fmt.Sprintf("#EXTINF:2,\n%s\n", name))
	}
	pl.WriteString("#EXT-X-ENDLIST\n")
	m["/slow.m3u8"] = []byte(pl.String())
	srv := serveStatic(t, m)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	task, _ := eng.Add(srv.URL+"/slow.m3u8", Options{Dir: dir, Connections: 1, SpeedLimit: 64 << 10})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if elapsed := time.Since(start); elapsed < 1200*time.Millisecond {
		t.Fatalf("HLS speed limit not applied: finished in %v (192KB at 64KB/s should take ~3s)", elapsed)
	}
}

func TestHLSLiveStream(t *testing.T) {
	var calls int32
	m := map[string][]byte{
		"/s0.ts": []byte("0"),
		"/s1.ts": []byte("1"),
		"/s2.ts": []byte("2"),
		"/s3.ts": []byte("3"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/live.m3u8" {
			if b, ok := m[r.URL.Path]; ok {
				_, _ = w.Write(b)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		n := atomic.AddInt32(&calls, 1)
		switch {
		case n == 1:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2,\ns0.ts\n#EXTINF:2,\ns1.ts\n"))
		case n == 2:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:2,\ns1.ts\n#EXTINF:2,\ns2.ts\n"))
		default:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:2\n#EXTINF:2,\ns2.ts\n#EXTINF:2,\ns3.ts\n#EXT-X-ENDLIST\n"))
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/live.m3u8", Options{Dir: dir, Connections: 1})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if string(got) != "0123" {
		t.Fatalf("live hls = %q, want 0123", got)
	}
}

func TestHLSLiveAES128(t *testing.T) {
	key := []byte("0123456789abcdef")
	plain := [][]byte{[]byte("live0"), []byte("live1"), []byte("live2")}
	files := map[string][]byte{"/key.bin": key}
	for i, p := range plain {
		files[fmt.Sprintf("/s%d.ts", i)] = encryptAES128(t, p, key, seqIV(int64(i)))
	}
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/live.m3u8" {
			if b, ok := files[r.URL.Path]; ok {
				_, _ = w.Write(b)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		n := atomic.AddInt32(&calls, 1)
		keyLine := "#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n"
		switch {
		case n == 1:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:0\n" + keyLine + "#EXTINF:2,\ns0.ts\n#EXTINF:2,\ns1.ts\n"))
		case n == 2:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:1\n" + keyLine + "#EXTINF:2,\ns1.ts\n#EXTINF:2,\ns2.ts\n"))
		default:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:2\n" + keyLine + "#EXTINF:2,\ns2.ts\n#EXT-X-ENDLIST\n"))
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/live.m3u8", Options{Dir: dir, Connections: 1})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if string(got) != "live0live1live2" {
		t.Fatalf("live aes hls = %q, want live0live1live2", got)
	}
}

func TestDASHAudioVideoTracks(t *testing.T) {
	m := map[string][]byte{
		"/manifest.mpd": []byte(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" mediaPresentationDuration="PT4S" type="static">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v" bandwidth="1000">
        <SegmentTemplate timescale="1" duration="2" startNumber="1" initialization="v-init.mp4" media="v$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio">
      <Representation id="a" bandwidth="100">
        <SegmentTemplate timescale="1" duration="2" startNumber="1" initialization="a-init.mp4" media="a$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`),
		"/v-init.mp4": []byte("VINIT"),
		"/v1.m4s":     []byte("v1"),
		"/v2.m4s":     []byte("v2"),
		"/a-init.mp4": []byte("AINIT"),
		"/a1.m4s":     []byte("a1"),
		"/a2.m4s":     []byte("a2"),
	}
	srv := serveStatic(t, m)
	defer srv.Close()
	// 模拟没有 ffmpeg 的环境 → 应保留两条分离轨
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/manifest.mpd", Options{Dir: dir, Connections: 2})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if len(done.Files) != 2 {
		t.Fatalf("expected 2 track files, got %v", done.Files)
	}
	v, rerr := os.ReadFile(done.Files[0])
	if rerr != nil || string(v) != "VINITv1v2" {
		t.Fatalf("video track = %q (%v)", v, rerr)
	}
	a, rerr := os.ReadFile(done.Files[1])
	if rerr != nil || string(a) != "AINITa1a2" {
		t.Fatalf("audio track = %q (%v)", a, rerr)
	}
}

// TestHLSAdaptiveDecryptAlwaysGo 覆盖 HLS AES-128 解密主路径：任意分片大小都走 Go 流式，
// 结果必须与明文一致（Go 硬件 AES 在所有尺寸都更快，见 decryptHLSAdaptive 注释）。
func TestHLSAdaptiveDecryptAlwaysGo(t *testing.T) {
	key := []byte("0123456789abcdef")
	k := &hlsKey{method: "AES-128", uri: "key.bin"}
	dir := t.TempDir()
	eng := &Engine{}

	cases := []struct {
		name     string
		plainLen int
	}{
		{"小分片", 512 << 10},
		{"4MiB 分片", 4 << 20},
		{"8MiB 分片", 8 << 20},
		{"20MiB 分片", 20 << 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plain := bytes.Repeat([]byte("0123456789abcdef"), tc.plainLen/16)
			enc := encryptAES128(t, plain, key, seqIV(3))
			dst := filepath.Join(dir, tc.name+".bin")
			n, err := eng.decryptHLSAdaptive(context.Background(), bytes.NewReader(enc), dst, key, k, 3, int64(len(enc)))
			if err != nil {
				t.Fatalf("decryptHLSAdaptive: %v", err)
			}
			if n != int64(len(plain)) {
				t.Fatalf("size=%d want %d", n, len(plain))
			}
			got, rerr := os.ReadFile(dst)
			if rerr != nil {
				t.Fatal(rerr)
			}
			if !bytes.Equal(got, plain) {
				t.Fatalf("content mismatch: got %d bytes want %d", len(got), len(plain))
			}
		})
	}

	// 未知长度（chunked）同样必须正确
	plain := bytes.Repeat([]byte("0123456789abcdef"), (5<<20)/16)
	enc := encryptAES128(t, plain, key, seqIV(4))
	dst := filepath.Join(dir, "unknown.bin")
	n, err := eng.decryptHLSAdaptive(context.Background(), bytes.NewReader(enc), dst, key, k, 4, -1)
	if err != nil {
		t.Fatalf("unknown length: %v", err)
	}
	if n != int64(len(plain)) {
		t.Fatalf("unknown length size=%d want %d", n, len(plain))
	}
	got, _ := os.ReadFile(dst)
	if !bytes.Equal(got, plain) {
		t.Fatal("unknown length content mismatch")
	}
}

// TestHLSLargeSegmentEndToEnd 端到端：8MiB 大分片 HLS 下载 + AES-128 解密，结果正确。
func TestHLSLargeSegmentEndToEnd(t *testing.T) {
	key := []byte("0123456789abcdef")
	plain := bytes.Repeat([]byte("0123456789abcdef"), (8<<20)/16)
	enc := encryptAES128(t, plain, key, seqIV(0))
	files := map[string][]byte{
		"/key.bin":  key,
		"/big.ts":   enc,
		"/enc.m3u8": []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n#EXTINF:2,\nbig.ts\n#EXT-X-ENDLIST\n"),
	}
	srv := serveStatic(t, files)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/enc.m3u8", Options{Dir: dir, Connections: 2})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if !bytes.Equal(got, plain) {
		t.Fatalf("8MiB 大分片解密结果不一致: got %d bytes want %d", len(got), len(plain))
	}
}

// TestMuxAutoOrder 覆盖 DASH 合并的按大小自动选择：小文件纯 Go 优先，大文件 Rust 优先。
func TestMuxAutoOrder(t *testing.T) {
	const mb = int64(1 << 20)
	cases := []struct {
		name string
		mode string
		v, a int64
		want []string
	}{
		{"auto 小文件纯 Go 优先", "auto", 1 * mb, 1 * mb, []string{"purego", "rust"}},
		{"auto 刚好低于阈值", "auto", 3 * mb, 4*mb + 1024, []string{"purego", "rust"}},
		{"auto 达到阈值走 Rust", "auto", 4 * mb, 4 * mb, []string{"rust", "purego"}},
		{"auto 大文件走 Rust", "auto", 100 * mb, 20 * mb, []string{"rust", "purego"}},
		{"purego 只用纯 Go", "purego", 100 * mb, 20 * mb, []string{"purego"}},
		{"ffmpeg 不走内置合并", "ffmpeg", 100 * mb, 20 * mb, nil},
		{"none 不走内置合并", "none", 1 * mb, 1 * mb, nil},
		{"未知模式不走内置合并", "weird", 100 * mb, 20 * mb, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := muxAutoOrder(tc.mode, tc.v, tc.a)
			if len(got) != len(tc.want) {
				t.Fatalf("muxAutoOrder(%q,%d,%d)=%v want %v", tc.mode, tc.v, tc.a, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("muxAutoOrder(%q,%d,%d)=%v want %v", tc.mode, tc.v, tc.a, got, tc.want)
				}
			}
		})
	}
}

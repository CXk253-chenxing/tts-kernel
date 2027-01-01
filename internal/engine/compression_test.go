package engine

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

func gzipBytes(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

func brotliBytes(b []byte) []byte {
	var buf bytes.Buffer
	w := brotli.NewWriter(&buf)
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

func zstdBytes(b []byte) []byte {
	var buf bytes.Buffer
	w, _ := zstd.NewWriter(&buf)
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

// 单流下载：服务器无视 Accept-Encoding: identity 返回压缩体时，内核应解压并正确落盘。
func TestSingleStreamDecompressionGzipBrZstd(t *testing.T) {
	payload := makePayload(256 << 10)
	cases := []struct {
		name string
		enc  string
		body []byte
	}{
		{"gzip", "gzip", gzipBytes(payload)},
		{"br", "br", brotliBytes(payload)},
		{"zstd", "zstd", zstdBytes(payload)},
		{"double", "gzip, br", gzipBytes(brotliBytes(payload))}, // 外层 gzip、内层 br：按逆序解码
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Encoding", tc.enc)
				w.Header().Set("Content-Length", fmt.Sprint(len(tc.body)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()

			eng := New(t.TempDir(), nil)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			dir := t.TempDir()
			task, err := eng.Add(srv.URL+"/f.bin", Options{Dir: dir, Name: "f.bin", Connections: 1})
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
			got, err := os.ReadFile(filepath.Join(dir, "f.bin"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("%s: payload mismatch (got %d bytes)", tc.name, len(got))
			}
		})
	}
}

// HLS 清单请求（fetchText 走 clientFor）应接受压缩响应并解压。
func TestHLSManifestGzip(t *testing.T) {
	playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n#EXT-X-ENDLIST\n"
	seg := bytes.Repeat([]byte{0x47, 0x40}, 64<<10) // TS 包头样式
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzipBytes([]byte(playlist)))
			return
		}
		_, _ = w.Write(seg)
	}))
	defer srv.Close()

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, err := eng.Add(srv.URL+"/v.m3u8", Options{Dir: dir, Name: "v.ts"})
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
	got, err := os.ReadFile(filepath.Join(dir, "v.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(seg) {
		t.Fatalf("segment size mismatch: got %d want %d", len(got), len(seg))
	}
}

// wrapDecompressedBody 直接测试：双编码逆序解码、不支持的编码原样放行。
func TestWrapDecompressedBody(t *testing.T) {
	payload := []byte("hello compressed world")
	double := gzipBytes(brotliBytes(payload))
	body, ok, err := wrapDecompressedBody(io.NopCloser(bytes.NewReader(double)), "gzip, br")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	got, _ := io.ReadAll(body)
	if !bytes.Equal(got, payload) {
		t.Fatalf("double decode mismatch: %q", got)
	}

	raw := []byte{1, 2, 3}
	body2, ok2, err2 := wrapDecompressedBody(io.NopCloser(bytes.NewReader(raw)), "deflate")
	if err2 != nil || ok2 {
		t.Fatalf("unsupported encoding should pass through: ok=%v err=%v", ok2, err2)
	}
	got2, _ := io.ReadAll(body2)
	if !bytes.Equal(got2, raw) {
		t.Fatalf("passthrough mismatch: %v", got2)
	}
}

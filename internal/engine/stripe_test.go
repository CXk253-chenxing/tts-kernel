package engine

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// stripedServer 统计该镜像收到的分片请求数。
func stripedServer(payload []byte, etag string, hits *atomic.Int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		if hits != nil && rng != "bytes=0-0" { // 探测请求不计入分片命中
			hits.Add(1)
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
	}))
}

func TestStripeMirrorsSpreadsSegments(t *testing.T) {
	payload := makePayload(1 << 20)
	var h1, h2 atomic.Int64
	primary := stripedServer(payload, `"same-etag"`, &h1)
	defer primary.Close()
	mirror := stripedServer(payload, `"same-etag"`, &h2)
	defer mirror.Close()

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, err := eng.Add(primary.URL+"/f.bin", Options{
		Dir: dir, Name: "f.bin", Connections: 8, MinSegmentSize: 64 << 10,
		Mirrors: []string{mirror.URL + "/f.bin"}, StripeMirrors: true,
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
	if len(done.Mirrors) != 1 {
		t.Fatalf("mirror should be kept (same etag): %v", done.Mirrors)
	}
	if h1.Load() == 0 || h2.Load() == 0 {
		t.Fatalf("条带化应同时使用主源与镜像：primary=%d mirror=%d", h1.Load(), h2.Load())
	}
	got, err := os.ReadFile(filepath.Join(dir, "f.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("payload mismatch")
	}
}

// 非条带化（默认）：主源可用时不应请求镜像。
func TestNoStripeUsesPrimaryOnly(t *testing.T) {
	payload := makePayload(512 << 10)
	var h1, h2 atomic.Int64
	primary := stripedServer(payload, `"same"`, &h1)
	defer primary.Close()
	mirror := stripedServer(payload, `"same"`, &h2)
	defer mirror.Close()

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, err := eng.Add(primary.URL+"/f.bin", Options{
		Dir: t.TempDir(), Name: "f.bin", Connections: 4, MinSegmentSize: 64 << 10,
		Mirrors: []string{mirror.URL + "/f.bin"},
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
	if h2.Load() != 0 {
		t.Fatalf("默认模式主源可用时不应请求镜像，got %d", h2.Load())
	}
}

// ETag 不一致的镜像必须被剔除（不能参与条带化/故障切换）。
func TestMirrorWithDifferentETagIsRejected(t *testing.T) {
	payload := makePayload(256 << 10)
	primary := stripedServer(payload, `"etag-a"`, nil)
	defer primary.Close()
	mirror := stripedServer(payload, `"etag-b"`, nil)
	defer mirror.Close()

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	task, err := eng.Add(primary.URL+"/f.bin", Options{
		Dir: t.TempDir(), Name: "f.bin", Connections: 2, MinSegmentSize: 64 << 10,
		Mirrors: []string{mirror.URL + "/f.bin"}, StripeMirrors: true,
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
	if len(done.Mirrors) != 0 {
		t.Fatalf("ETag 不一致的镜像应被剔除，got %v", done.Mirrors)
	}
}

package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func rangeServerHandler(payload []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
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
	})
}

func TestStartAtDelaysTask(t *testing.T) {
	payload := makePayload(64 << 10)
	srv := httptest.NewServer(rangeServerHandler(payload))
	defer srv.Close()

	eng := New(t.TempDir(), nil)
	startAt := time.Now().Add(400 * time.Millisecond).UnixMilli()
	dir := t.TempDir()
	task, err := eng.Add(srv.URL+"/f.bin", Options{
		Dir: dir, Name: "f.bin", Connections: 1, StartAtMs: startAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 立刻查询应仍为 queued（未开始）
	ts := eng.get(task.ID)
	ts.mu.Lock()
	st := ts.task.Status
	ts.mu.Unlock()
	if st != StatusQueued {
		t.Fatalf("StartAt 未到应保持 queued，got %s", st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if done.StartedAt == nil || done.StartedAt.UnixMilli() < startAt-50 {
		t.Fatalf("任务不应早于 startAt 开始：startedAt=%v startAt=%d", done.StartedAt, startAt)
	}
	got, err := os.ReadFile(filepath.Join(dir, "f.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatal("payload mismatch")
	}
}

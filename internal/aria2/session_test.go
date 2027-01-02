package aria2

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tts-kernel/internal/engine"
)

func TestSaveSessionWritesPendingTasks(t *testing.T) {
	// 慢速服务器让任务保持 downloading，再 pause 使其进入未结束状态
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(8<<20))
		w.WriteHeader(http.StatusOK)
		buf := make([]byte, 64<<10)
		for i := 0; i < 128; i++ {
			if _, err := w.Write(buf); err != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(50 * time.Millisecond)
		}
	}))
	defer slow.Close()

	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	sessionFile := filepath.Join(t.TempDir(), "session.txt")
	srv := NewServer(eng, Config{Secret: "", StateDir: t.TempDir(), SaveSession: sessionFile})
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()

	dir := t.TempDir()
	out, err := call(t, httpSrv.URL, "aria2.addUri", []string{slow.URL + "/big.bin"}, map[string]any{
		"dir": dir, "out": "big.bin", "split": "2", "max-connection-per-server": "2", "pause": "true",
	})
	if err != nil {
		t.Fatalf("addUri: %v", err)
	}
	gid, _ := out["result"].(string)
	// 等任务进入 paused 或 downloading，再暂停
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		res, _ := call(t, httpSrv.URL, "aria2.tellStatus", gid)
		if res != nil {
			st, _ := res["result"].(map[string]any)["status"].(string)
			if st == "paused" || st == "active" || st == "waiting" {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, _ = call(t, httpSrv.URL, "aria2.forcePause", gid)

	resp, err := http.Post(httpSrv.URL+"/jsonrpc", "application/json",
		strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"aria2.saveSession","params":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var rpcOut map[string]any
	_ = json.Unmarshal(body, &rpcOut)
	if rpcOut["error"] != nil {
		t.Fatalf("saveSession error: %v", rpcOut["error"])
	}
	data, err := os.ReadFile(sessionFile)
	if err != nil {
		t.Fatalf("session file not written: %v", err)
	}
	text := string(data)
	if !strings.Contains(text, slow.URL+"/big.bin") {
		t.Fatalf("session 应包含任务 URL:\n%s", text)
	}
	if !strings.Contains(text, "out=big.bin") || !strings.Contains(text, "dir="+dir) {
		t.Fatalf("session 应包含 dir/out 选项:\n%s", text)
	}
	if fi, _ := os.Stat(sessionFile); fi.Mode().Perm() != 0o600 {
		t.Fatalf("session 文件权限应为 0600，got %v", fi.Mode().Perm())
	}
}

func TestSaveSessionWithoutPathReturnsError(t *testing.T) {
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	srv := NewServer(eng, Config{Secret: "", StateDir: t.TempDir()})
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()
	resp, err := http.Post(httpSrv.URL+"/jsonrpc", "application/json",
		strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"aria2.saveSession","params":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out["error"] == nil {
		t.Fatal("未配置 save-session 时应返回错误")
	}
}

func TestLoadInputFileImportsTasks(t *testing.T) {
	payload := make([]byte, 256<<10)
	// 避免依赖 aria2 测试里的 rangeServer（在 rpc_test.go，同包可用）
	srv := rangeServer(t, payload)
	defer srv.Close()
	dir := t.TempDir()
	input := filepath.Join(t.TempDir(), "input.txt")
	content := "# comment\n" + srv.URL + "/a.bin\n  dir=" + dir + "\n  out=a.bin\n  split=2\n  max-connection-per-server=2\n\n" +
		srv.URL + "/b.bin\n  dir=" + dir + "\n  out=b.bin\n"
	if err := os.WriteFile(input, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	n, err := LoadInputFile(eng, input)
	if err != nil || n != 2 {
		t.Fatalf("LoadInputFile n=%d err=%v", n, err)
	}
	views := eng.ListViews()
	if len(views) != 2 {
		t.Fatalf("应导入 2 条任务，got %d", len(views))
	}
	// 至少有一条带 out=a.bin
	found := false
	for _, v := range views {
		if v.Name == "a.bin" || v.Name == "b.bin" {
			found = true
		}
	}
	if !found {
		t.Fatalf("导入任务缺少 out 名称: %+v", views)
	}
	// 等任务完成（本地服务器）
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, v := range views {
		done, werr := eng.Wait(ctx, v.ID)
		if werr != nil {
			t.Fatal(werr)
		}
		if done.Status != engine.StatusCompleted {
			t.Fatalf("task %s status=%s err=%s", v.ID, done.Status, done.Error)
		}
	}
}

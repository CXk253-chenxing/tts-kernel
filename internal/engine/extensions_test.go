package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeExtScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExtensionRegisterValidation(t *testing.T) {
	ClearExtensions()
	defer ClearExtensions()
	dir := t.TempDir()
	cmd := writeExtScript(t, dir, "ext.sh", "#!/bin/sh\necho '{}'\n")
	if err := RegisterExtension(Extension{Name: "ok", Command: cmd, Schemes: []string{"myproto"}}); err != nil {
		t.Fatalf("合法扩展应注册成功: %v", err)
	}
	bad := []Extension{
		{Name: "Bad Name", Command: cmd},
		{Name: "rel", Command: "relative/path"},
		{Name: "missing", Command: filepath.Join(dir, "nope")},
		{Name: "hijack", Command: cmd, Schemes: []string{"http"}},
		{Name: "badhook", Command: cmd, Hooks: []string{"download.everything"}},
		{Name: "ok2", Command: cmd, Schemes: []string{"myproto"}}, // scheme 冲突
	}
	for _, ext := range bad {
		if err := RegisterExtension(ext); err == nil {
			t.Errorf("非法扩展应被拒绝: %+v", ext)
		}
	}
	if err := RegisterFeature(Feature{Name: "my-feature", Description: "d"}); err != nil {
		t.Fatalf("注册功能失败: %v", err)
	}
	if len(ListFeatures()) != 1 {
		t.Fatalf("功能列表不符: %+v", ListFeatures())
	}
	// 重名替换
	if err := RegisterExtension(Extension{Name: "ok", Command: cmd, Schemes: []string{"other"}}); err != nil {
		t.Fatalf("同名替换应允许: %v", err)
	}
	if len(ListExtensions()) != 1 || ListExtensions()[0].Schemes[0] != "other" {
		t.Fatalf("同名替换失败: %+v", ListExtensions())
	}
	if !UnregisterExtension("ok") || UnregisterExtension("ok") {
		t.Fatal("UnregisterExtension 返回值不符")
	}
}

func TestExtensionResolveBySchemeAndName(t *testing.T) {
	ClearExtensions()
	defer ClearExtensions()
	dir := t.TempDir()
	// 扩展：把 myproto://... 解析成 http URL
	cmd := writeExtScript(t, dir, "ext.sh", `#!/bin/sh
u="$1"
case "$u" in
  myproto://*) echo "{\"url\":\"https://example.com/from-ext.bin\",\"name\":\"from-ext.bin\"}" ;;
  *) echo "{\"url\":\"$TTS_RESOLVER_URL\",\"name\":\"echo.bin\"}" ;;
esac
`)
	if err := RegisterExtension(Extension{Name: "proto", Command: cmd, Schemes: []string{"myproto"}}); err != nil {
		t.Fatal(err)
	}
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1) scheme 自动命中扩展
	items, err := eng.ResolveOnly(ctx, "myproto://video/123", Options{})
	if err != nil || len(items) != 1 || items[0].URL != "https://example.com/from-ext.bin" {
		t.Fatalf("scheme 扩展解析不符: items=%+v err=%v", items, err)
	}
	// 2) resolver: ext:<name>
	items, err = eng.ResolveOnly(ctx, "https://example.com/raw", Options{Resolver: "ext:proto"})
	if err != nil || len(items) != 1 || items[0].Name != "echo.bin" {
		t.Fatalf("ext:<name> 解析不符: items=%+v err=%v", items, err)
	}
	// 3) 未注册扩展名报错
	if _, err = eng.ResolveOnly(ctx, "https://example.com/x", Options{Resolver: "ext:nope"}); err == nil || !strings.Contains(err.Error(), "未注册") {
		t.Fatalf("未注册扩展应报错: %v", err)
	}
	// 4) protocols 列表包含扩展 scheme
	found := false
	for _, p := range Protocols() {
		if p.Protocol == "myproto" && p.Implemented {
			found = true
		}
	}
	if !found {
		t.Fatal("protocols 未包含扩展声明的 scheme")
	}
	// 5) AddAuto 能通过扩展 scheme 创建任务（解析后仍走内核下载）
	payload := []byte("hello-extension")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-length", "15")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	// 用一个返回 srv.URL 的扩展
	cmd2 := writeExtScript(t, dir, "ext2.sh", `#!/bin/sh
echo "{\"url\":\"`+srv.URL+`/f.bin\",\"name\":\"f.bin\"}"
`)
	if err := RegisterExtension(Extension{Name: "proto2", Command: cmd2, Schemes: []string{"myproto2"}}); err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	tasks, err := eng.AddAuto(ctx, "myproto2://x", Options{Dir: outDir})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("AddAuto 扩展 scheme 失败: tasks=%+v err=%v", tasks, err)
	}
	if f, werr := eng.Wait(ctx, tasks[0].ID); werr != nil || f.Status != StatusCompleted {
		t.Fatalf("扩展解析出的任务未完成: %+v err=%v", f, werr)
	}
	if b, rerr := os.ReadFile(filepath.Join(outDir, "f.bin")); rerr != nil || string(b) != string(payload) {
		t.Fatalf("下载内容不符: %q err=%v", b, rerr)
	}
}

func TestExtensionHookAndManifest(t *testing.T) {
	ClearExtensions()
	defer ClearExtensions()
	dir := t.TempDir()
	marker := filepath.Join(dir, "hook.json")
	hookCmd := writeExtScript(t, dir, "hook.sh", `#!/bin/sh
event="$1"
cat > "`+marker+`"
`)
	manifest := map[string]any{
		"extensions": []map[string]any{{
			"name":    "hooky",
			"command": hookCmd,
			"hooks":   []string{"download.completed"},
		}},
		"features": []map[string]any{{"name": "hooky-feature", "version": "1.0.0"}},
	}
	raw, _ := json.Marshal(manifest)
	manifestPath := filepath.Join(dir, "extensions.json")
	if err := os.WriteFile(manifestPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	n, err := LoadExtensionManifest(manifestPath)
	if err != nil || n != 1 {
		t.Fatalf("加载清单失败: n=%d err=%v", n, err)
	}
	if len(ListFeatures()) != 1 || ListFeatures()[0].Name != "hooky-feature" {
		t.Fatalf("清单里的功能未注册: %+v", ListFeatures())
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-length", "5")
		_, _ = w.Write([]byte("hello"))
	}))
	defer srv.Close()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task, err := eng.Add(srv.URL+"/a.bin", Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if f, werr := eng.Wait(ctx, task.ID); werr != nil || f.Status != StatusCompleted {
		t.Fatalf("任务未完成: %+v err=%v", f, werr)
	}
	// 钩子异步执行：等 marker 出现
	deadline := time.Now().Add(5 * time.Second)
	var payload map[string]any
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(marker); rerr == nil && len(b) > 0 {
			if json.Unmarshal(b, &payload) == nil && payload["event"] == "download.completed" {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if payload == nil || payload["taskId"] != task.ID || payload["event"] != "download.completed" {
		t.Fatalf("扩展钩子未收到正确事件: %v", payload)
	}
}

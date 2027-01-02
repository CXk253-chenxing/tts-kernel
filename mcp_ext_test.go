package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tts-kernel/internal/engine"
)

func TestExtensionInstallPersistAndLoad(t *testing.T) {
	stateDir := t.TempDir()
	ext := engine.Extension{
		Name: "test-ext", Version: "1.0.0", Description: "test", Command: "/bin/sh",
		Schemes: []string{"testext"}, Hooks: []string{"download.completed"},
	}
	norm, err := engine.InstallExtension(stateDir, ext)
	if err != nil {
		t.Fatalf("InstallExtension: %v", err)
	}
	if norm.Name != "test-ext" {
		t.Fatalf("norm=%+v", norm)
	}
	// 持久化文件存在且 0600
	storePath := filepath.Join(stateDir, "extensions.json")
	fi, err := os.Stat(storePath)
	if err != nil {
		t.Fatalf("extensions.json 未生成: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("permissions=%v want 0600", fi.Mode().Perm())
	}
	// 卸载：注销并从文件移除
	existed, err := engine.UninstallExtension(stateDir, "test-ext")
	if err != nil || !existed {
		t.Fatalf("UninstallExtension existed=%v err=%v", existed, err)
	}
	data, _ := os.ReadFile(storePath)
	if strings.Contains(string(data), "test-ext") {
		t.Fatalf("卸载后 extensions.json 仍包含扩展: %s", data)
	}
	// 再装一次并模拟重启加载
	if _, err := engine.InstallExtension(stateDir, ext); err != nil {
		t.Fatal(err)
	}
	if errs := engine.LoadInstalledExtensions(stateDir); len(errs) > 0 {
		t.Fatalf("LoadInstalledExtensions errors: %v", errs)
	}
	found := false
	for _, e := range engine.ListExtensions() {
		if e.Name == "test-ext" {
			found = true
		}
	}
	if !found {
		t.Fatal("重启加载后未注册扩展")
	}
	engine.UnregisterExtension("test-ext")
}

func TestMCPExtensionToolActions(t *testing.T) {
	stateDir := t.TempDir()
	eng := engine.NewWithConfig(stateDir, engine.Config{}, nil)
	srv := newMCPServer(eng, mcpServerConfig{stateDir: stateDir})
	call := func(args map[string]any) mcpToolResult {
		raw, _ := json.Marshal(args)
		params, _ := json.Marshal(map[string]any{"name": "extensions", "arguments": json.RawMessage(raw)})
		out, rpcErr := srv.handleToolCall(params)
		if rpcErr != nil {
			t.Fatalf("handleToolCall error: %+v", rpcErr)
		}
		res, ok := out.(mcpToolResult)
		if !ok {
			t.Fatalf("unexpected result type %T", out)
		}
		return res
	}
	// validate
	res := call(map[string]any{"action": "validate", "manifest": map[string]any{"name": "mcp-ext", "command": "/bin/sh"}})
	if res.IsError {
		t.Fatalf("validate failed: %+v", res)
	}
	// test（可执行）
	res = call(map[string]any{"action": "test", "manifest": map[string]any{"name": "mcp-ext", "command": "/bin/sh"}})
	if res.IsError || !strings.Contains(res.Content[0].Text, `"ok": true`) {
		t.Fatalf("test failed: %+v", res)
	}
	// test（不存在）
	res = call(map[string]any{"action": "test", "manifest": map[string]any{"name": "bad-ext", "command": "/nonexistent/bin/xyz"}})
	if !strings.Contains(res.Content[0].Text, `"ok": false`) {
		t.Fatalf("不存在 command 应 ok=false: %s", res.Content[0].Text)
	}
	// install
	res = call(map[string]any{"action": "install", "manifest": map[string]any{"name": "mcp-ext", "command": "/bin/sh"}})
	if res.IsError || !strings.Contains(res.Content[0].Text, "mcp-ext") {
		t.Fatalf("install failed: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "extensions.json")); err != nil {
		t.Fatalf("install 未持久化: %v", err)
	}
	// list 应包含
	res = call(map[string]any{"action": "list"})
	if !strings.Contains(res.Content[0].Text, "mcp-ext") {
		t.Fatalf("list 缺少已安装扩展: %s", res.Content[0].Text)
	}
	// uninstall
	res = call(map[string]any{"action": "uninstall", "name": "mcp-ext"})
	if res.IsError {
		t.Fatalf("uninstall failed: %+v", res)
	}
	res = call(map[string]any{"action": "list"})
	if strings.Contains(res.Content[0].Text, "mcp-ext") {
		t.Fatalf("uninstall 后 list 仍包含: %s", res.Content[0].Text)
	}
}

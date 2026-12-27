package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestCmdConfigCLI(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) (int, map[string]any) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		old := os.Stdout
		os.Stdout = w
		code := cmdConfig(append([]string{"--state", dir}, args...))
		_ = w.Close()
		os.Stdout = old
		raw, _ := io.ReadAll(r)
		_ = r.Close()
		var out map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &out)
		}
		return code, out
	}
	code, out := run("set", "connections", "4")
	if code != 0 {
		t.Fatalf("config set 退出码=%d out=%v", code, out)
	}
	eff, _ := out["effective"].(map[string]any)
	if eff["connections"] != float64(4) {
		t.Fatalf("connections 未生效: %v", eff)
	}
	code, out = run("toggle", "allowHTML")
	if code != 0 || out["effective"].(map[string]any)["allowHTML"] != true {
		t.Fatalf("toggle allowHTML 失败: code=%d out=%v", code, out)
	}
	code, out = run("get")
	if code != 0 {
		t.Fatalf("config get 退出码=%d", code)
	}
	if raw := out["settings"].(map[string]any); raw["allowHTML"] != true || raw["connections"] != float64(4) {
		t.Fatalf("config get settings=%v", raw)
	}
	code, out = run("unset", "connections")
	if code != 0 || out["effective"].(map[string]any)["connections"] != float64(16) {
		t.Fatalf("unset connections 后应回退 16: code=%d out=%v", code, out)
	}
	code, out = run("reset")
	if code != 0 {
		t.Fatalf("reset 退出码=%d", code)
	}
	if raw := out["settings"].(map[string]any); len(raw) != 0 {
		t.Fatalf("reset 后 settings 应为空: %v", raw)
	}
	if code, _ = run("set", "noSuchKey", "1"); code != 1 {
		t.Fatalf("未知开关应返回 1，got %d", code)
	}

	// --state 写在动作/参数之后也应生效（flag.Parse 遇首个非 flag 会停止）
	trailingDir := t.TempDir()
	r2, w2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w2
	code = cmdConfig([]string{"set", "fsync", "false", "--state", trailingDir})
	_ = w2.Close()
	os.Stdout = old
	_, _ = io.ReadAll(r2)
	_ = r2.Close()
	if code != 0 {
		t.Fatalf("尾部 --state 写法失败: code=%d", code)
	}
	raw, err := os.ReadFile(filepath.Join(trailingDir, "settings.json"))
	var persisted map[string]any
	if err != nil || json.Unmarshal(raw, &persisted) != nil || persisted["fsync"] != false {
		t.Fatalf("尾部 --state 未写入预期目录: err=%v raw=%s", err, raw)
	}
}

// TestCmdConfigBlockPrivateNetwork：SSRF 防护开关默认关闭，可切换启用。
func TestCmdConfigBlockPrivateNetwork(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) (int, map[string]any) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		old := os.Stdout
		os.Stdout = w
		code := cmdConfig(append([]string{"--state", dir}, args...))
		_ = w.Close()
		os.Stdout = old
		raw, _ := io.ReadAll(r)
		_ = r.Close()
		var out map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &out)
		}
		return code, out
	}
	code, out := run("get")
	eff, _ := out["effective"].(map[string]any)
	if code != 0 || eff["blockPrivateNetwork"] != false || eff["allowPrivateNetwork"] != true {
		t.Fatalf("默认应为 SSRF 防护关闭（允许内网）: code=%d effective=%v", code, eff)
	}
	code, out = run("set", "blockPrivateNetwork", "true")
	eff, _ = out["effective"].(map[string]any)
	if code != 0 || eff["blockPrivateNetwork"] != true || eff["allowPrivateNetwork"] != false {
		t.Fatalf("启用防护后应阻止内网: code=%d effective=%v", code, eff)
	}
	// 重新读取（新进程/新 Engine 从 settings.json 加载）应保持启用状态
	code, out = run("get")
	eff, _ = out["effective"].(map[string]any)
	if code != 0 || eff["blockPrivateNetwork"] != true || eff["allowPrivateNetwork"] != false {
		t.Fatalf("settings.json 持久化后应保持启用: code=%d effective=%v", code, eff)
	}
	code, out = run("unset", "blockPrivateNetwork")
	eff, _ = out["effective"].(map[string]any)
	if code != 0 || eff["blockPrivateNetwork"] != false || eff["allowPrivateNetwork"] != true {
		t.Fatalf("关闭防护后应恢复默认: code=%d effective=%v", code, eff)
	}
}

package main

import (
	"encoding/json"
	"io"
	"os"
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
}

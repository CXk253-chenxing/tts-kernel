package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"tts-kernel/internal/engine"
)

// cmdConfig 是运行时开关/默认值的 CLI：tts-kernel config [--state DIR] <get|set|unset|toggle|reset> [key] [value]。
func cmdConfig(args []string) int {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	stateDir := fs.String("state", defaultStateDir(), "state dir")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	action := "get"
	if len(rest) > 0 {
		action = strings.ToLower(strings.TrimSpace(rest[0]))
		rest = rest[1:]
	}
	eng := engine.New(*stateDir, nil)
	view := func(ok bool) int {
		v := eng.SettingsView()
		if ok {
			v["ok"] = true
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(v); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	switch action {
	case "get", "list":
		return view(false)
	case "set":
		if len(rest) < 2 {
			fmt.Fprintln(os.Stderr, "用法: tts-kernel config [--state DIR] set <key> <value>")
			return 2
		}
		if err := eng.SetSetting(strings.TrimSpace(rest[0]), strings.Join(rest[1:], " ")); err != nil {
			fmt.Fprintln(os.Stderr, "config set 失败:", err)
			return 1
		}
		return view(true)
	case "unset":
		if len(rest) < 1 {
			fmt.Fprintln(os.Stderr, "用法: tts-kernel config [--state DIR] unset <key>")
			return 2
		}
		if err := eng.UnsetSetting(strings.TrimSpace(rest[0])); err != nil {
			fmt.Fprintln(os.Stderr, "config unset 失败:", err)
			return 1
		}
		return view(true)
	case "toggle":
		if len(rest) < 1 {
			fmt.Fprintln(os.Stderr, "用法: tts-kernel config [--state DIR] toggle <key>")
			return 2
		}
		key := strings.TrimSpace(rest[0])
		spec, ok := engine.SupportedSettings()[key]
		if !ok {
			fmt.Fprintf(os.Stderr, "config toggle 失败: 不支持的开关 %q\n", key)
			return 1
		}
		if spec.Type != "bool" {
			fmt.Fprintf(os.Stderr, "config toggle 只支持布尔开关: %s 是 %s\n", key, spec.Type)
			return 1
		}
		eff, _ := eng.SettingsView()["effective"].(map[string]any)
		cur, _ := eff[key].(bool)
		if err := eng.SetSetting(key, !cur); err != nil {
			fmt.Fprintln(os.Stderr, "config toggle 失败:", err)
			return 1
		}
		return view(true)
	case "reset":
		if err := eng.ResetSettings(); err != nil {
			fmt.Fprintln(os.Stderr, "config reset 失败:", err)
			return 1
		}
		return view(true)
	default:
		fmt.Fprintln(os.Stderr, "未知 config 动作:", action)
		fmt.Fprintln(os.Stderr, "用法: tts-kernel config [--state DIR] <get|set|unset|toggle|reset> [key] [value]")
		return 2
	}
}

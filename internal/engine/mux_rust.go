package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// findRustTool 查找 dsh-dl-rs：显式环境变量 → 内核同目录 → PATH。
// 插件把 dsh-dl-rs 与 tts-kernel 放在同一个 bin/<platform>/ 目录，所以同目录优先即可。
func findRustTool() string {
	for _, key := range []string{"TTS_RUST_TOOL", "DSH_DL_RUST_TOOL"} {
		if p := strings.TrimSpace(os.Getenv(key)); p != "" {
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	name := "dsh-dl-rs"
	if filepath.Separator == '\\' {
		name += ".exe"
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

// MuxDASHRust 使用 Rust 工具 dsh-dl-rs 的流式 mux 合并 DASH 双轨（H.264 + AAC）。
// 它只保存 sample 元数据、逐 sample 读写，不把整个输入文件读入内存；
// 找不到工具或遇到不支持的编码时返回 error，由调用方回退纯 Go / ffmpeg。
func MuxDASHRust(ctx context.Context, vPath, aPath, outPath string) error {
	tool := findRustTool()
	if tool == "" {
		return fmt.Errorf("未找到 dsh-dl-rs（Rust mux 需要随包工具或 TTS_RUST_TOOL）")
	}
	cmd := exec.CommandContext(ctx, tool, "mux", vPath, aPath, outPath)
	cmd.Stdin = nil
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 600 {
			msg = msg[:600] + "…"
		}
		if msg != "" {
			return fmt.Errorf("rust mux: %w (%s)", err, msg)
		}
		return fmt.Errorf("rust mux: %w", err)
	}
	if st, err := os.Stat(outPath); err != nil || st.Size() == 0 {
		return fmt.Errorf("rust mux: 输出文件无效（%v）", err)
	}
	return nil
}

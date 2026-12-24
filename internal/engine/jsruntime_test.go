package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeJSScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestJSResolverGojaSandbox(t *testing.T) {
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1) 只用 console.log + process.argv：不依赖 node 也能解析
	script := writeJSScript(t, dir, "ok.js", `
const u = process.argv[2]
console.log(JSON.stringify({ url: u.replace('/share', '/file') + '.bin', name: 'ok.bin' }))
`)
	items, err := eng.ResolveOnly(ctx, "https://example.com/share", Options{Resolver: "js", ResolverScript: script, JSRuntime: "goja"})
	if err != nil {
		t.Fatalf("goja 沙箱解析失败: %v", err)
	}
	if len(items) != 1 || items[0].URL != "https://example.com/file.bin" || items[0].Name != "ok.bin" {
		t.Fatalf("解析结果不符: %+v", items)
	}

	// 2) 沙箱严格性：没有 require / module / 宿主 env / 定时器
	strict := writeJSScript(t, dir, "strict.js", `
if (typeof require !== 'undefined') throw new Error('require leaked')
if (typeof module !== 'undefined') throw new Error('module leaked')
if (typeof setTimeout !== 'undefined') throw new Error('setTimeout leaked')
if (process.env.HOME !== undefined) throw new Error('host env leaked')
if (process.env.TTS_RESOLVER_URL !== process.argv[2]) throw new Error('resolver env mismatch')
console.log(JSON.stringify({ url: process.argv[2], name: 'strict.bin' }))
`)
	items, err = eng.ResolveOnly(ctx, "https://example.com/strict", Options{Resolver: "js", ResolverScript: strict, JSRuntime: "goja"})
	if err != nil {
		t.Fatalf("沙箱应允许 console/process.argv 且不泄漏宿主能力: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("解析结果为空: %+v", items)
	}

	// 3) 用到 Node API：goja 模式下报 NEED_NODE（带说明）
	nodeAPI := writeJSScript(t, dir, "nodeapi.js", `
const fs = require('fs')
console.log(JSON.stringify({ url: 'https://example.com/x.bin', name: 'x.bin' }))
`)
	_, err = eng.ResolveOnly(ctx, "https://example.com/x", Options{Resolver: "js", ResolverScript: nodeAPI, JSRuntime: "goja"})
	if err == nil || !errors.Is(err, ErrNeedNode) {
		t.Fatalf("goja 模式遇到 Node API 应返回 ErrNeedNode，got %v", err)
	}
	if !strings.HasPrefix(err.Error(), "NEED_NODE:") {
		t.Fatalf("错误文本应以 NEED_NODE: 开头: %v", err)
	}

	// 3.5) 默认（不传 jsRuntime）= 仅 goja 沙箱：脚本不能自己触发回退到完整 node
	_, err = eng.ResolveOnly(ctx, "https://example.com/x", Options{Resolver: "js", ResolverScript: nodeAPI})
	if err == nil || !errors.Is(err, ErrNeedNode) {
		t.Fatalf("默认 jsRuntime 应为仅 goja 沙箱（不得自动回退 node），got %v", err)
	}

	// 4) auto 模式：node 不可用（nodePath 指向不存在）→ NEED_NODE；node 可用时回退成功
	_, err = eng.ResolveOnly(ctx, "https://example.com/x", Options{Resolver: "js", ResolverScript: nodeAPI, JSRuntime: "auto", NodePath: "/nonexistent/node"})
	if err == nil || !errors.Is(err, ErrNeedNode) {
		t.Fatalf("auto 模式 node 不可用时应返回 ErrNeedNode，got %v", err)
	}
	if _, lookErr := os.Stat("/usr/local/bin/node"); lookErr == nil {
		items, err = eng.ResolveOnly(ctx, "https://example.com/x", Options{Resolver: "js", ResolverScript: nodeAPI, JSRuntime: "auto"})
		if err != nil || len(items) != 1 {
			t.Fatalf("auto 模式应回退到外部 node 并成功: items=%+v err=%v", items, err)
		}
	}

	// 5) 死循环被超时打断
	loop := writeJSScript(t, dir, "loop.js", `while (true) {}`)
	start := time.Now()
	_, err = eng.ResolveOnly(ctx, "https://example.com/loop", Options{Resolver: "js", ResolverScript: loop, JSRuntime: "goja", TimeoutMs: 300})
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("死循环应被超时打断，got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("超时未及时生效：%s", time.Since(start))
	}

	// 5.5) process.exit(0) 应视为正常结束（保留已写入 stdout）
	exitScript := writeJSScript(t, dir, "exit0.js", `
process.stdout.write(JSON.stringify({ url: 'https://example.com/exit.bin', name: 'exit.bin' }))
process.exit(0)
`)
	items, err = eng.ResolveOnly(ctx, "https://example.com/exit", Options{Resolver: "js", ResolverScript: exitScript, JSRuntime: "goja"})
	if err != nil || len(items) != 1 || items[0].URL != "https://example.com/exit.bin" {
		t.Fatalf("process.exit(0) 应按正常结束处理: items=%+v err=%v", items, err)
	}

	// 6) Promise/async 脚本：goja 是否执行微任务（若不支持则应给出明确错误，而不是空结果）
	asyncScript := writeJSScript(t, dir, "async.js", `
Promise.resolve().then(() => console.log(JSON.stringify({ url: 'https://example.com/a.bin', name: 'a.bin' })))
`)
	items, err = eng.ResolveOnly(ctx, "https://example.com/a", Options{Resolver: "js", ResolverScript: asyncScript, JSRuntime: "goja"})
	if err != nil {
		t.Logf("goja 不支持异步脚本（将回退 node / 提示）：%v", err)
	} else if len(items) != 1 || items[0].URL != "https://example.com/a.bin" {
		t.Fatalf("异步脚本结果不符: %+v", items)
	}
}

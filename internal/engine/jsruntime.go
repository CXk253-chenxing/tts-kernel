package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dop251/goja"
)

// errJSSandboxUnsupported 表示脚本用到了内置 goja 沙箱没有提供的 Node API
// （require / fetch / setTimeout / Buffer 等）。调用方可以据此回退到外部 node，或在
// 没有 Node 环境时提示用户下载 Node.js 运行时。
var errJSSandboxUnsupported = errors.New("js sandbox: script needs Node APIs")

// ErrJSSandboxUnsupported 是 errJSSandboxUnsupported 的导出别名（供 main 的 __js-sandbox 子命令识别）。
var ErrJSSandboxUnsupported = errJSSandboxUnsupported

// ErrNeedNode 是给上层（插件）的明确信号：脚本需要 Node.js 环境，但当前没有安装。
// 错误文本以 "NEED_NODE:" 开头，插件据此提示用户是否下载 Node.js。
var ErrNeedNode = errors.New("NEED_NODE")

// jsSandboxTimeout 限制 goja 沙箱内脚本的执行时间（比外部进程更严格，默认最多 30s）。
func jsSandboxTimeout(opts Options) time.Duration {
	d := resolverTimeout(opts)
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	if d <= 0 {
		d = 30 * time.Second
	}
	return d
}

// jsSandboxUnsupportedAPIs 是「Node 才有」的全局标识符：脚本引用它们时（ReferenceError）
// 判定为需要 Node 环境，而不是脚本写错。
var jsSandboxUnsupportedAPIs = []string{
	"require", "module", "exports", "__dirname", "__filename",
	"fetch", "XMLHttpRequest", "WebSocket", "Buffer",
	"setTimeout", "setInterval", "setImmediate", "queueMicrotask",
	"URL", "URLSearchParams", "TextDecoder", "TextEncoder",
	"atob", "btoa", "global", "window", "document", "navigator",
	"AbortController", "AbortSignal", "crypto",
}

// isJSSandboxUnsupported 判断 goja 抛出的异常是否属于「缺少 Node API」。
func isJSSandboxUnsupported(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	if !strings.Contains(msg, "is not defined") && !strings.Contains(msg, "not defined") {
		return false
	}
	for _, api := range jsSandboxUnsupportedAPIs {
		if strings.Contains(msg, api) {
			return true
		}
	}
	return false
}

// runJSResolverGoja 用内置 goja 沙箱执行 JS 解析脚本（不依赖外部 Node.js）。
//
// 沙箱刻意从严：
//   - 只注入 console（log/info/warn/error/debug）与极简 process（argv / env 仅含
//     TTS_RESOLVER_URL / exit）；
//   - 不提供 require / module / exports / fs / 网络 / 定时器 / 子进程等任何宿主能力；
//   - 脚本与 stdout 大小有上限，执行有超时（ctx 取消也会中断），栈深度受限；
//   - 不允许访问内核进程的环境变量（只暴露 TTS_RESOLVER_URL，避免泄露宿主凭据）。
func runJSResolverGojaInProcess(ctx context.Context, rawURL string, scriptPath string, opts Options) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	st, err := os.Stat(scriptPath)
	if err != nil {
		return nil, fmt.Errorf("JS 解析脚本不存在或不可读：%s: %w", scriptPath, err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("JS 解析脚本是目录：%s", scriptPath)
	}
	const maxScriptSize = 2 << 20
	if st.Size() > maxScriptSize {
		return nil, fmt.Errorf("JS 解析脚本过大（%d 字节，上限 2MB）", st.Size())
	}
	src, err := os.ReadFile(scriptPath)
	if err != nil {
		return nil, fmt.Errorf("读取 JS 解析脚本失败：%w", err)
	}

	vm := goja.New()
	vm.SetMaxCallStackSize(1024)

	var stdout, stderr strings.Builder
	overflow := false
	appendOut := func(b *strings.Builder, s string) {
		if overflow {
			return
		}
		if b.Len()+len(s) > resolverMaxStdout {
			overflow = true
			vm.Interrupt("output limit exceeded")
			return
		}
		b.WriteString(s)
	}

	// console：只写缓冲，不接触宿主 stdout/stderr
	consoleObj := vm.NewObject()
	writeConsole := func(dst *strings.Builder) func(goja.FunctionCall) goja.Value {
		return func(call goja.FunctionCall) goja.Value {
			parts := make([]string, 0, len(call.Arguments))
			for _, a := range call.Arguments {
				if goja.IsUndefined(a) || goja.IsNull(a) {
					parts = append(parts, "null")
					continue
				}
				sv := a.String()
				if len(sv) > 1<<20 {
					// 单参数过大：直接打断，避免在 cap 检查前构造超大字符串
					overflow = true
					vm.Interrupt("console argument too large")
					return goja.Undefined()
				}
				parts = append(parts, sv)
			}
			appendOut(dst, strings.Join(parts, " ")+"\n")
			return goja.Undefined()
		}
	}
	for _, name := range []string{"log", "info", "debug"} {
		_ = consoleObj.Set(name, writeConsole(&stdout))
	}
	for _, name := range []string{"warn", "error"} {
		_ = consoleObj.Set(name, writeConsole(&stderr))
	}
	_ = vm.Set("console", consoleObj)

	// process：只暴露 argv 与 TTS_RESOLVER_URL（不暴露宿主 env）
	proc := vm.NewObject()
	argv := make([]string, 0, 3+len(opts.ResolverArgs))
	argv = append(argv, "node", scriptPath, rawURL)
	argv = append(argv, opts.ResolverArgs...)
	_ = proc.Set("argv", argv)
	env := vm.NewObject()
	_ = env.Set("TTS_RESOLVER_URL", rawURL)
	_ = proc.Set("env", env)
	// 极简 stdout/stderr：只是写缓冲（方便用 process.stdout.write 输出 JSON），没有任何宿主能力
	makeStream := func(dst *strings.Builder) *goja.Object {
		obj := vm.NewObject()
		_ = obj.Set("write", func(call goja.FunctionCall) goja.Value {
			for _, a := range call.Arguments {
				appendOut(dst, a.String())
			}
			return vm.ToValue(true)
		})
		return obj
	}
	_ = proc.Set("stdout", makeStream(&stdout))
	_ = proc.Set("stderr", makeStream(&stderr))
	exitedZero := false
	_ = proc.Set("exit", func(call goja.FunctionCall) goja.Value {
		code := 0
		if len(call.Arguments) > 0 {
			code = int(call.Argument(0).ToInteger())
		}
		if code == 0 {
			// Node 语义：exit(0) 是正常结束；这里用哨兵异常跳出脚本，稍后按成功处理（保留已写入的 stdout）
			exitedZero = true
			panic(vm.NewGoError(errors.New("__js_exit_0__")))
		}
		panic(vm.NewGoError(fmt.Errorf("process.exit(%d)", code)))
	})
	_ = vm.Set("process", proc)

	// 超时与取消：用 Interrupt 打断长时间运行的脚本
	timeout := jsSandboxTimeout(opts)
	timer := time.AfterFunc(timeout, func() {
		vm.Interrupt(fmt.Errorf("JS 沙箱执行超时（%s）", timeout))
	})
	defer timer.Stop()
	stopCtx := context.AfterFunc(ctx, func() {
		vm.Interrupt(ctx.Err())
	})
	defer stopCtx()

	_, runErr := vm.RunScript(filepath.Base(scriptPath), string(src))
	vm.ClearInterrupt()
	if exitedZero && runErr != nil {
		// process.exit(0)：视为正常结束（输出已写入 stdout 缓冲）
		runErr = nil
	}

	if runErr != nil {
		// 输出超限
		if overflow {
			return nil, fmt.Errorf("JS 解析器输出超过 %dMB 上限，已终止", resolverMaxStdout>>20)
		}
		var interrupted *goja.InterruptedError
		if errors.As(runErr, &interrupted) {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("JS 解析器被取消: %w", ctx.Err())
			}
			return nil, fmt.Errorf("JS 解析器执行超时（%s）已终止%s", timeout, stderrSuffix(stderr.String()))
		}
		if isJSSandboxUnsupported(runErr) {
			return nil, fmt.Errorf("%w: %v%s", errJSSandboxUnsupported, runErr, stderrSuffix(stderr.String()))
		}
		return nil, fmt.Errorf("JS 解析脚本执行失败: %v%s", runErr, stderrSuffix(stderr.String()))
	}
	if overflow {
		return nil, fmt.Errorf("JS 解析器输出超过 %dMB 上限，已终止", resolverMaxStdout>>20)
	}
	return []byte(stdout.String()), nil
}

// stderrSuffix 把控制台 stderr 输出截成可读后缀（最多 4KB）。
func stderrSuffix(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) > resolverMaxStderr {
		s = s[len(s)-resolverMaxStderr:]
	}
	return "；脚本 stderr: " + s
}

// RunJSResolverGojaChild 是 `tts-kernel __js-sandbox` 子命令的入口：在独立进程里执行 goja 沙箱。
func RunJSResolverGojaChild(rawURL, scriptPath string, opts Options) ([]byte, error) {
	return runJSResolverGojaInProcess(context.Background(), rawURL, scriptPath, opts)
}

// runJSResolverGoja 在隔离的子进程里执行 goja 沙箱（带内存上限、崩溃隔离）；
// 测试二进制 / 显式 TTS_JS_INPROCESS=1 时退回进程内执行。
func runJSResolverGoja(ctx context.Context, rawURL string, scriptPath string, opts Options) ([]byte, error) {
	if os.Getenv("TTS_JS_INPROCESS") == "1" || strings.HasSuffix(filepath.Base(os.Args[0]), ".test") {
		return runJSResolverGojaInProcess(ctx, rawURL, scriptPath, opts)
	}
	exe, err := os.Executable()
	if err != nil {
		return runJSResolverGojaInProcess(ctx, rawURL, scriptPath, opts)
	}
	args := []string{"__js-sandbox", scriptPath, rawURL}
	args = append(args, opts.ResolverArgs...)
	timeout := jsSandboxTimeout(opts)
	out, stderr, err := runResolverCommandSplit(ctx, exe, args, []string{"TTS_RESOLVER_URL=" + rawURL}, timeout)
	if err != nil {
		if strings.Contains(stderr, "JS_SANDBOX_UNSUPPORTED") {
			return nil, fmt.Errorf("%w: %s", errJSSandboxUnsupported, strings.TrimSpace(strings.TrimPrefix(stderr, "JS_SANDBOX_UNSUPPORTED")))
		}
		if strings.Contains(stderr, "JS_SANDBOX_OUTPUT_LIMIT") {
			return nil, fmt.Errorf("JS 解析器输出超过 %dMB 上限，已终止", resolverMaxStdout>>20)
		}
		return nil, err
	}
	return out, nil
}

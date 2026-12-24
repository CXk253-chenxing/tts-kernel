package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newResolverTestEngine(t *testing.T) *Engine {
	t.Helper()
	return NewWithConfig(t.TempDir(), Config{MaxConcurrent: 8}, nil)
}

func waitAllTasks(t *testing.T, eng *Engine, tasks []*Task) []*Task {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out := make([]*Task, 0, len(tasks))
	for _, tk := range tasks {
		done, err := eng.Wait(ctx, tk.ID)
		if err != nil {
			t.Fatalf("Wait(%s): %v", tk.ID, err)
		}
		if done.Status != StatusCompleted {
			t.Fatalf("task %s not completed: status=%s err=%s", tk.ID, done.Status, done.Error)
		}
		out = append(out, done)
	}
	return out
}

func TestResolverJSExpandAndDownload(t *testing.T) {
	payloads := map[string][]byte{
		"/files/one.mp4": []byte("video-one-content-123456"),
		"/files/two.mp4": []byte("video-two-content-abcdef"),
	}
	var scriptHits int32
	var firstHits, secondHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&scriptHits, 1)
		if r.URL.Path == "/files/one.mp4" {
			atomic.AddInt32(&firstHits, 1)
		} else {
			atomic.AddInt32(&secondHits, 1)
		}
		data, ok := payloads[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	defer srv.Close()

	// JS 脚本检查环境变量 TTS_RESOLVER_URL 和 argv，输出 playlist JSON（含 headers 与 mirrors）
	script := filepath.Join(t.TempDir(), "resolver.js")
	jsSrc := `
const u = process.argv[2];
if (!u || u !== process.env.TTS_RESOLVER_URL) {
  console.error("URL mismatch: argv=" + u + " env=" + process.env.TTS_RESOLVER_URL);
  process.exit(2);
}
process.stdout.write(JSON.stringify({
  title: "demo-playlist",
  entries: [
    { url: u + "/files/one.mp4", name: "first.mp4", headers: { "X-Token": "abc", "Bad Header": "evil", "X-Crlf": "a\nb" } },
    { url: process.env.TTS_RESOLVER_URL + "/files/two.mp4", name: "../../evil-temp-name.mp4", headers: { "X-Token": "def" } }
  ]
}));
`
	if err := os.WriteFile(script, []byte(jsSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := newResolverTestEngine(t)
	outDir := t.TempDir()
	ctx := context.Background()
	// 先用 ResolveOnly 验证请求头清洗
	items, err := eng.ResolveOnly(ctx, srv.URL, Options{Resolver: "js", ResolverScript: script})
	if err != nil {
		t.Fatalf("ResolveOnly: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	if _, hasBad := items[0].Headers["Bad Header"]; hasBad {
		t.Errorf("invalid header name should be dropped: %v", items[0].Headers)
	}
	if _, hasCrlf := items[0].Headers["X-Crlf"]; hasCrlf {
		t.Errorf("header value with LF should be dropped: %v", items[0].Headers)
	}

	beforeHits := atomic.LoadInt32(&scriptHits)
	tasks, err := eng.AddResolved(ctx, srv.URL, Options{
		Resolver:       "js",
		ResolverScript: script,
		Dir:            outDir,
		Headers:        map[string]string{"X-Base": "base-val"},
	})
	if err != nil {
		t.Fatalf("AddResolved: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(tasks))
	}
	done := waitAllTasks(t, eng, tasks)
	// probe（Range bytes=0-0）+ download 请求都是直接打向文件 URL；AddResolved 内脚本只执行一次
	if atomic.LoadInt32(&firstHits) < 1 || atomic.LoadInt32(&secondHits) < 1 || atomic.LoadInt32(&scriptHits)-beforeHits > 4 {
		t.Fatalf("unexpected request counts: one=%d two=%d", firstHits, secondHits)
	}
	seenContent := map[string]bool{}
	for _, tk := range done {
		data, rerr := os.ReadFile(filepath.Join(outDir, tk.Name))
		if rerr != nil {
			t.Fatalf("read downloaded file: %v", rerr)
		}
		seenContent[string(data)] = true
		if tk.Options.Resolver != "none" {
			t.Errorf("subtask Options.Resolver should be none, got %q", tk.Options.Resolver)
		}
	}
	if !seenContent["video-one-content-123456"] || !seenContent["video-two-content-abcdef"] {
		t.Fatalf("downloaded content mismatch: %v", seenContent)
	}
	// 清洗后的文件名必须是纯文件名（sanitizeName 去掉目录部分）
	for _, tk := range done {
		if strings.ContainsAny(tk.Name, "/\\") || tk.Name == "" {
			t.Errorf("unsafe task name %q", tk.Name)
		}
	}
}

func TestResolverFakeYTDLP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:1,\nseg0.ts\n#EXT-X-ENDLIST\n"))
		case "/seg0.ts":
			_, _ = w.Write([]byte("segment-data-000"))
		case "/v2.mp4":
			_, _ = w.Write([]byte("mp4-binary-payload"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "yt-dlp")
	script := fmt.Sprintf(`#!/bin/sh
has_np=0
for a in "$@"; do [ "$a" = "--no-playlist" ] && has_np=1; done
[ "$has_np" = "1" ] || { echo "missing --no-playlist" >&2; exit 3; }
cat <<'EOF'
{"id":"1","title":"Stream One","ext":"m3u8","url":%q,"http_headers":{"X-Media":"m1"}}
{"id":"2","title":"Stream Two","ext":"mp4","webpage_url":"https://www.youtube.com/watch?v=x","requested_downloads":[{"url":%q}],"http_headers":{"Referer":"https://ref.example/","Content-Length":"999"}}
EOF
`, srv.URL+"/v1.m3u8", srv.URL+"/v2.mp4")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	eng := newResolverTestEngine(t)
	ctx := context.Background()
	directTasks, err := eng.AddResolved(ctx, srv.URL+"/v2.mp4", Options{
		Resolver:     "none",
		ResolverPath: "/nonexistent/yt-dlp",
		Dir:          t.TempDir(),
		Name:         "direct.mp4",
	})
	if err != nil || len(directTasks) != 1 {
		t.Fatalf("Resolver none should bypass yt-dlp: %v", err)
	}
	waitAllTasks(t, eng, directTasks)

	if _, err := eng.AddResolved(ctx, "https://www.youtube.com/playlist?list=abc", Options{
		Resolver:     "ytdlp",
		ResolverPath: fakeBin,
		Playlist:     true,
		Dir:          t.TempDir(),
	}); err == nil {
		t.Fatalf("expected fake yt-dlp to fail when --no-playlist missing")
	}

	tasks, err := eng.AddResolved(ctx, "https://www.youtube.com/watch?v=abc", Options{
		Resolver:     "ytdlp",
		ResolverPath: fakeBin,
		Dir:          t.TempDir(),
	})
	if err != nil {
		t.Fatalf("AddResolved ytdlp: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("expected 2 ytdlp tasks, got %d", len(tasks))
	}
	done := waitAllTasks(t, eng, tasks)
	names := map[string]bool{}
	for _, tk := range done {
		names[tk.Name] = true
		if tk.Options.Headers["Content-Length"] != "" {
			t.Errorf("Content-Length must not be accepted from resolver: %+v", tk.Options.Headers)
		}
	}
	if !names["Stream One.m3u8"] || !names["Stream Two.mp4"] {
		t.Errorf("unexpected ytdlp task names: %v", names)
	}
}

func TestResolverCommandAndSecurity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("cmd-ok"))
	}))
	defer srv.Close()

	ctx := context.Background()
	t.Run("command_output_json", func(t *testing.T) {
		// 直接复用本测试二进制作为自定义 resolver 命令？用 sh 之外的轻量方式：
		// 使用 python3（若可用）或 node 包装成可执行脚本（shebang #!/usr/bin/env node）。
		dir := t.TempDir()
		bin := filepath.Join(dir, "myresolver")
		script := "#!/usr/bin/env node\nconst u = process.argv[process.argv.length - 1];\nconsole.log(JSON.stringify([{url: u + '/file.bin', name: 'cmd-file.bin'}]));\n"
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		eng := newResolverTestEngine(t)
		tasks, err := eng.AddResolved(ctx, srv.URL, Options{
			Resolver:        "command",
			ResolverCommand: bin,
			Dir:             t.TempDir(),
		})
		if err != nil || len(tasks) != 1 {
			t.Fatalf("command resolver: tasks=%d err=%v", len(tasks), err)
		}
		done := waitAllTasks(t, eng, tasks)
		data, _ := os.ReadFile(filepath.Join(done[0].Dir, "cmd-file.bin"))
		if string(data) != "cmd-ok" {
			t.Fatalf("unexpected content %q", data)
		}
	})

	t.Run("command_rejects_shell_and_non_http_scheme", func(t *testing.T) {
		eng := newResolverTestEngine(t)
		_, err := eng.AddResolved(ctx, srv.URL, Options{Resolver: "command", ResolverCommand: "sh -c 'echo hi'"})
		if err == nil {
			t.Fatal("sh -c in ResolverCommand must be rejected")
		}
		// 输出 file:///etc/passwd 的脚本必须被拒绝
		dir := t.TempDir()
		evilJS := filepath.Join(dir, "evil.js")
		if err := os.WriteFile(evilJS, []byte(`console.log(JSON.stringify([{url:"file:///etc/passwd", name:"passwd"}]));`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err = eng.AddResolved(ctx, srv.URL, Options{Resolver: "js", ResolverScript: evilJS})
		if err == nil || !strings.Contains(err.Error(), "不允许") && !strings.Contains(err.Error(), "协议") {
			t.Fatalf("expected file:// scheme rejection, got %v", err)
		}
	})

	t.Run("bad_json_and_timeout", func(t *testing.T) {
		dir := t.TempDir()
		badJS := filepath.Join(dir, "bad.js")
		_ = os.WriteFile(badJS, []byte(`console.log("this is not json{{{");`), 0o644)
		eng := newResolverTestEngine(t)
		if _, err := eng.AddResolved(ctx, srv.URL, Options{Resolver: "js", ResolverScript: badJS}); err == nil {
			t.Fatal("bad JSON must return error")
		}
		// 超时测试：TimeoutMs=500ms，脚本死循环
		slowJS := filepath.Join(dir, "slow.js")
		// goja 沙箱没有 setTimeout：用死循环验证超时中断（默认 jsRuntime=goja）
		_ = os.WriteFile(slowJS, []byte(`while (true) {}`), 0o644)
		start := time.Now()
		_, err := eng.AddResolved(ctx, srv.URL, Options{Resolver: "js", ResolverScript: slowJS, TimeoutMs: 500})
		if err == nil {
			t.Fatal("timeout script must return error")
		}
		if time.Since(start) > 4*time.Second {
			t.Fatalf("timeout took too long: %v", time.Since(start))
		}
	})

	t.Run("missing_ytdlp_clear_error", func(t *testing.T) {
		eng := newResolverTestEngine(t)
		_, err := eng.ResolveOnly(ctx, "https://www.youtube.com/watch?v=1", Options{Resolver: "ytdlp", ResolverPath: "/no/such/yt-dlp-binary"})
		if err == nil || !strings.Contains(err.Error(), "yt-dlp") {
			t.Fatalf("expected clear yt-dlp missing error, got %v", err)
		}
	})

	t.Run("auto_direct_url_no_ytdlp", func(t *testing.T) {
		eng := newResolverTestEngine(t)
		items, err := eng.ResolveOnly(ctx, srv.URL+"/direct.bin", Options{Resolver: "auto", ResolverPath: "/no/such/yt-dlp"})
		if err != nil || items != nil {
			t.Fatalf("plain direct URL in auto mode should not invoke yt-dlp: items=%v err=%v", items, err)
		}
		// auto 命中视频页但 yt-dlp 不存在时优雅回退
		items, err = eng.ResolveOnly(ctx, "https://www.bilibili.com/video/BV123", Options{Resolver: "auto", ResolverPath: "/no/such/yt-dlp"})
		if err != nil || items != nil {
			t.Fatalf("auto mode without yt-dlp should fall back cleanly: items=%v err=%v", items, err)
		}
	})
}

func TestGithubMirrorFunctions(t *testing.T) {
	raw := "https://github.com/owner/repo/releases/download/v1.0/app.zip"
	m := ExpandGithubMirrors(raw, []string{"https://gh-proxy.com/", "https://ghfast.top/"})
	if len(m) != 2 || m[0] != "https://gh-proxy.com/"+raw {
		t.Fatalf("unexpected ExpandGithubMirrors: %v", m)
	}
	nonGH := "https://example.com/file.zip"
	nm := ExpandGithubMirrors(nonGH, []string{"https://gh-proxy.com/"})
	if len(nm) != 1 || nm[0] != nonGH {
		t.Fatalf("non-GitHub URL must be returned unchanged: %v", nm)
	}
	opts := Options{GithubMirrorAuto: true, GithubMirror: "https://custom.example"}
	ApplyGithubMirror(&opts)
	if len(opts.Mirrors) == 0 {
		t.Logf("ApplyGithubMirror with no existing github mirrors: %+v", opts.Mirrors)
	}
	// ExpandAdd 会把 GitHub 镜像候选并入子任务 Mirrors
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("gh-mirror-ok"))
	}))
	defer srv.Close()
	// 非 GitHub host 不生成镜像 URL
	eng := newResolverTestEngine(t)
	ctx := context.Background()
	tasks, err := eng.ExpandAdd(ctx, srv.URL+"/normal.bin", Options{Dir: t.TempDir(), GithubMirrorAuto: true, Resolver: "none"})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("ExpandAdd non-github: %v", err)
	}
	waitAllTasks(t, eng, tasks)
	if len(tasks[0].Mirrors) != 0 {
		t.Errorf("non-GitHub task should not gain github mirror URLs: %v", tasks[0].Mirrors)
	}
}

func TestHTTPRecursiveExpand(t *testing.T) {
	var externalHits int32
	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&externalHits, 1)
		_, _ = w.Write([]byte("external"))
	}))
	defer extSrv.Close()

	var base string
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base = srv.URL
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/":
			fmt.Fprintf(w, `<html><body>
<a href="/d1/">dir1</a>
<a href="/a.txt">a</a>
<a href="/b.pdf">b</a>
<a href="%s/ext.bin">ext</a>
<a href="mailto:x@y.com">mail</a>
<a href="javascript:void(0)">js</a>
<a href="/../escape.txt">esc</a>
</body></html>`, extSrv.URL)
		case "/d1/":
			fmt.Fprint(w, `<a href="c.txt">c</a> <a href="/d2/">d2</a>`)
		case "/d2/":
			fmt.Fprint(w, `<a href="e.txt">e</a>`)
		case "/a.txt":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("root-a"))
		case "/b.pdf":
			_, _ = w.Write([]byte("root-b"))
		case "/d1/c.txt":
			_, _ = w.Write([]byte("d1-c"))
		case "/d2/e.txt":
			_, _ = w.Write([]byte("d2-e"))
		case "/escape.txt":
			_, _ = w.Write([]byte("escape"))
		default:
			http.NotFound(w, r)
		}
	})

	ctx := context.Background()
	// MaxDepth=1：只能进入 /d1/ 不能进入 /d2/
	items, err := ResolveHTTPRecursive(ctx, base+"/", Options{MaxDepth: 1, IncludePattern: "*.txt"})
	if err != nil {
		t.Fatalf("ResolveHTTPRecursive: %v", err)
	}
	for _, it := range items {
		if strings.Contains(it.URL, "d2/") {
			t.Errorf("MaxDepth=1 should not reach d2: %s", it.URL)
		}
	}
	if atomic.LoadInt32(&externalHits) != 0 {
		t.Fatalf("must not request cross-host URLs during recursion")
	}

	// ExpandAdd 下载并验证子目录映射
	eng := newResolverTestEngine(t)
	outDir := t.TempDir()
	tasks, err := eng.ExpandAdd(ctx, base+"/", Options{
		Dir:            outDir,
		Recursive:      true,
		MaxDepth:       1,
		IncludePattern: "*.txt",
	})
	if err != nil {
		t.Fatalf("ExpandAdd recursive: %v", err)
	}
	done := waitAllTasks(t, eng, tasks)
	var paths []string
	for _, tk := range done {
		rel, _ := filepath.Rel(outDir, filepath.Join(tk.Dir, tk.Name))
		paths = append(paths, filepath.ToSlash(rel))
	}
	joined := strings.Join(paths, ",")
	if !strings.Contains(joined, "a.txt") || !strings.Contains(joined, "d1/c.txt") {
		t.Errorf("expected a.txt and d1/c.txt downloaded, got %v", paths)
	}

	// MaxFiles 限制
	maxTwo, err := ResolveHTTPRecursive(ctx, base+"/", Options{MaxFiles: 2})
	if err != nil || len(maxTwo) > 2 {
		t.Fatalf("MaxFiles=2 violated: n=%d err=%v", len(maxTwo), err)
	}
}

func TestResolverTimeoutBoundedBy120s(t *testing.T) {
	if got := resolverTimeout(Options{TimeoutMs: 600000}); got != 120*time.Second {
		t.Fatalf("expected cap at 120s, got %v", got)
	}
	if got := resolverTimeout(Options{}); got != 60*time.Second {
		t.Fatalf("expected default 60s, got %v", got)
	}
	if runtime.GOOS == "windows" {
		t.Skip("skip node check on windows")
	}
}

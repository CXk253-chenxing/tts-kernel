package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"tts-kernel/internal/aria2"
	"tts-kernel/internal/engine"
)

const (
	kernelVersion = "0.6.2"
	// ndjsonAPI 是 NDJSON 服务协议版本；插件启动时可据此检查版本兼容性。
	ndjsonAPI = 2
)

func usage() {
	fmt.Fprintln(os.Stderr, `tts-kernel —— DSH 下载内核
用法：
  tts-kernel fetch <url> [选项]     下载一个直链
  tts-kernel serve [选项]            NDJSON 服务模式（stdin 命令 / stdout 事件；插件使用；可按需 rpc-start 启动 aria2 RPC）
  tts-kernel mcp [选项]              MCP stdio 服务（JSON-RPC 2.0；与 serve/NDJSON 独立；可用 rpc 工具启停 aria2 RPC）
  tts-kernel rpc [选项]              aria2 JSON-RPC 兼容层（HTTP /jsonrpc；独立进程；也可由 mcp/serve 按需启动）
  tts-kernel detect <url>            协议探测（打印 JSON：协议/大小/Range/ETag/文件名）
  tts-kernel resolve <url> [选项]    只解析（yt-dlp / JS 脚本 / 自定义命令 / FTP 目录树 / 网页递归），打印解析出的直链列表
  tts-kernel protocols               列出协议支持状态
  tts-kernel extensions              列出已注册扩展与功能（--extension 加载清单）
  tts-kernel config [--state DIR] <get|set|unset|toggle|reset> [key] [value]
                                      运行时开关/默认值（持久化到 stateDir/settings.json）
  tts-kernel dir [目录]              查看/设置默认下载目录（Android 默认 /storage/emulated/0/Download）
  tts-kernel version

选项：
  --dir <目录>         下载目录（默认：Android /storage/emulated/0/Download；其它平台 .）
                       可用 tts-kernel dir <目录> 持久修改，或环境变量 TTS_DIR 覆盖
  --name <文件名>      指定文件名（默认按 Content-Disposition / URL 推断）
  --conn <n>           连接数（默认 16）
  --min-seg <字节>     最小分片（默认 512KiB）
  --rate <字节/秒>     限速，0 不限（默认 0）
  --sha256 <hex>       完成后校验
  --retries <n>        每分片重试次数（默认 3）
  --state <目录>       状态目录（默认 ~/.dsh/tts-kernel）
  --json               事件以 NDJSON 输出到 stdout
  --proxy <url>        代理（http:// 或 https://）
  --header <k: v>      自定义请求头（可重复）
  --user-agent <ua>    User-Agent
  --priority <n>       队列优先级（数字大优先）
  --max-concurrent <n> 同时下载任务数（默认 0 不限）
  --global-rate <n>    全局限速（字节/秒，默认 0）
  --host-limit <n>     每主机连接上限（默认 32）
  --resume             启动时自动恢复暂停的任务（serve）
  --verify-resume      续传时按段 SHA-256 校验已下载数据
  --checksum <值>      校验：裸 hex / algo:hex / SRI（md5/sha1/sha256/sha512）
  --timeout <毫秒>     单任务超时
  --cleanup-on-failure 失败时删除 .part
  --mirror-auto        按 --mirror-prefix 生成镜像候选
  --mirror-prefix <前缀> 自动镜像前缀（可重复）
  --auto-proxy         境外走代理、境内直连（配合 --proxy/--overseas-host）
  --bt-files <csv>     BT 只下这些文件下标
  --seed               下完做种；--seed-ratio / --seed-time 控制
  --bt-upload          BT 下载期间允许上传（互惠；默认 false 纯下载）
  --tracker <url>      自定义 BT tracker（可重复）
  --tracker-sub <url>  tracker 订阅地址（文本 / JSON / bencode，可重复）
  --auto-seed          下载完成后转后台自动做种（任务本身正常完成，不阻塞）
  --resolver <模式>    auto(默认) | ytdlp | js | command | none
  --resolver-script <文件>  JS 解析脚本（默认 goja 沙箱；jsRuntime=node 时用 node 执行；stdout 输出 JSON）
  --resolver-command <cmd>  自定义解析命令（可执行文件，URL 作为最后参数）
  --playlist / --netdisk    强制按播放列表 / 网盘链接解析
  --recursive          递归展开网页链接 / FTP 目录树
  --max-depth <n>      递归深度（默认 2，上限 5）；--max-files <n> 最多文件数
  --include / --exclude 文件通配过滤（可重复）
  --ftps-insecure      FTPS/FTPES 跳过证书校验（自签证书）
  --github-mirror <前缀> GitHub 下载镜像前缀（可重复）；--github-mirror-auto 自动加公共镜像
  --mux-mode <模式>    DASH 音视频合并：auto(默认，按输入大小选纯 Go/Rust 流式，失败回退，最后 ffmpeg) | purego | ffmpeg | none
  --extension <文件>   加载扩展清单（JSON，可重复；生态扩展注册通道）
  --auto-extract       下载完成后自动解压（zip/7z/rar/tar*）；--extract-dir 指定子目录；--extract-delete 删原包
  --category <目录>    下载到分类子目录；--auto-classify 按扩展名自动分类（Images/Videos/...）
  --post-script <脚本> 下载后执行脚本（.sh/.py/可执行文件，传文件路径为 argv[1]）
  --webhook <url>      完成后 POST JSON 通知（可重复）
  --allow-dir <目录>   目录白名单（可重复；serve/fetch；显式配置但全部为空/非法时启动失败）
  --allow-private      启用 SSRF 防护时显式允许访问内网/回环/链路本地地址（默认 false；未启用防护时无需设置）
  --block-private      启用 SSRF 防护：阻止访问内网/回环/链路本地/云元数据（默认 false：默认允许）
  --allow-html         允许下载返回 HTML 的页面（默认拒绝，避免把分享页当文件）`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		fmt.Println("tts-kernel " + kernelVersion)
	case "fetch":
		os.Exit(cmdFetch(os.Args[2:]))
	case "serve":
		os.Exit(cmdServe(os.Args[2:]))
	case "mcp":
		os.Exit(cmdMCP(os.Args[2:]))
	case "rpc":
		os.Exit(cmdRPC(os.Args[2:]))
	case "detect":
		os.Exit(cmdDetect(os.Args[2:]))
	case "resolve":
		os.Exit(cmdResolve(os.Args[2:]))
	case "dir":
		os.Exit(cmdDir(os.Args[2:]))
	case "__js-sandbox":
		os.Exit(cmdJSSandbox(os.Args[2:]))
	case "extensions":
		os.Exit(cmdExtensions(os.Args[2:]))
	case "protocols":
		os.Exit(cmdProtocols(os.Args[2:]))
	case "config":
		os.Exit(cmdConfig(os.Args[2:]))
	default:
		usage()
		os.Exit(2)
	}
}

func cmdFetch(args []string) int {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	dir := fs.String("dir", defaultDownloadDir(), "download dir")
	name := fs.String("name", "", "file name")
	conns := fs.Int("conn", 16, "connections")
	minSeg := fs.Int64("min-seg", 512<<10, "min segment size")
	rate := fs.Int64("rate", 0, "speed limit bytes/s")
	sha := fs.String("sha256", "", "expected sha256")
	retries := fs.Int("retries", 3, "retries per segment")
	stateDir := fs.String("state", defaultStateDir(), "state dir")
	asJSON := fs.Bool("json", false, "NDJSON events")
	proxy := fs.String("proxy", "", "proxy url (http/https/socks5/socks5h)")
	headers := headerFlag{}
	fs.Var(&headers, "header", "custom header k:v (repeatable)")
	stripeMirrors := fs.Bool("stripe-mirrors", false, "stripe Range segments across multiple mirrors (default: primary first, mirrors only on failure)")
	subtitles := fs.String("subtitles", "", "HLS/DASH subtitles: all | comma-separated language codes (e.g. zh,en); saved as <name>.<lang>.vtt")
	audioLang := fs.String("audio-lang", "", "DASH audio language (empty = highest bandwidth; e.g. zh/en)")
	tlsCAFile := fs.String("tls-ca-file", "", "custom CA certificate PEM file (replaces system roots)")
	tlsClientCert := fs.String("tls-client-cert", "", "client certificate PEM file (mTLS; needs --tls-client-key)")
	tlsClientKey := fs.String("tls-client-key", "", "client private key PEM file")
	tlsInsecure := fs.Bool("tls-insecure", false, "explicitly skip TLS certificate verification (dangerous; testing/controlled env only)")
	netrc := fs.Bool("netrc", false, "use ~/.netrc (or $NETRC) credentials for Basic Auth when the request has no Authorization header")
	netrcFile := fs.String("netrc-file", "", "custom netrc file path")
	digestAuth := fs.Bool("digest-auth", false, "answer HTTP Digest auth challenges (401) using URL/netrc credentials")
	ntlmAuth := fs.Bool("ntlm-auth", false, "perform NTLMv2 authentication when the server requests NTLM/Negotiate (credentials from URL/netrc)")
	startAt := fs.String("start-at", "", "delay start until: unix ms, RFC3339, or duration like 10m / 1h")
	cookiesFile := fs.String("cookies", "", "Netscape cookie file to send with the task")
	saveCookies := fs.String("save-cookies", "", "write cookies seen during the task to this Netscape file")
	ua := fs.String("user-agent", "", "user agent")
	priority := fs.Int("priority", 0, "queue priority")
	maxConcurrent := fs.Int("max-concurrent", 0, "max concurrent tasks")
	globalRate := fs.Int64("global-rate", 0, "global rate limit")
	hostLimit := fs.Int("host-limit", 32, "per-host connection limit")
	verifyResume := fs.Bool("verify-resume", false, "verify per-segment hashes on resume")
	mirrorsFlag := mirrorFlag{}
	fs.Var(&mirrorsFlag, "mirror", "mirror url (repeatable)")
	checksum := fs.String("checksum", "", "checksum: bare hex / algo:hex / SRI (md5,sha1,sha256,sha512)")
	timeoutMs := fs.Int64("timeout", 0, "per-task timeout in ms")
	cleanup := fs.Bool("cleanup-on-failure", false, "delete .part on failure")
	btFilesFlag := fs.String("bt-files", "", "comma-separated file indexes to download for torrents")
	btSeed := fs.Bool("seed", false, "seed after torrent completes")
	btUpload := fs.Bool("bt-upload", false, "allow BT upload while downloading (reciprocity; default pure download)")
	btSeedRatio := fs.Float64("seed-ratio", 0, "stop seeding at this ratio (default 1.0)")
	btSeedTime := fs.Int64("seed-time", 0, "max seeding time in ms (0 = no time limit)")
	http2 := fs.Bool("http2", false, "force HTTP/2")
	http1 := fs.Bool("http1", false, "force HTTP/1.1 (default: auto pick by small-sample speed test)")
	http3 := fs.Bool("http3", false, "prefer HTTP/3 (QUIC; HTTPS only, falls back to HTTP/1.1/2 on failure)")
	h3Conns := fs.Int("h3-connections", 0, "parallel HTTP/3 QUIC connections per host (0=auto min(4,connections), 1=single, 2..16)")
	h3CC := fs.String("h3-congestion-control", "", "HTTP/3 congestion control: newreno (default) | prague (experimental, needs ECN)")
	h3StreamWin := fs.Int64("h3-max-stream-window", 0, "HTTP/3 max stream receive window bytes (0=quic-go default 6MiB)")
	h3ConnWin := fs.Int64("h3-max-conn-window", 0, "HTTP/3 max connection receive window bytes (0=quic-go default 15MiB)")
	maxBW := fs.Int64("max-bandwidth", 0, "HLS variant / DASH representation bandwidth cap in bps (0 = highest)")
	autoMirror := fs.Bool("mirror-auto", false, "auto-generate mirror candidates from --mirror-prefix")
	prefixFlag := mirrorFlag{}
	fs.Var(&prefixFlag, "mirror-prefix", "mirror prefix for --mirror-auto (repeatable)")
	autoProxy := fs.Bool("auto-proxy", false, "overseas hosts via proxy, others direct (needs --proxy)")
	overseasFlag := mirrorFlag{}
	fs.Var(&overseasFlag, "overseas-host", "host suffix routed via proxy when --auto-proxy (repeatable)")
	resolver := fs.String("resolver", "", "resolver mode: auto|ytdlp|js|command|none")
	resolverPath := fs.String("resolver-path", "", "yt-dlp binary path")
	resolverScript := fs.String("resolver-script", "", "JS resolver script path (goja sandbox by default; node when jsRuntime=node)")
	resolverCommand := fs.String("resolver-command", "", "custom resolver executable")
	playlist := fs.Bool("playlist", false, "treat as playlist")
	netdisk := fs.Bool("netdisk", false, "treat as netdisk share link")
	recursive := fs.Bool("recursive", false, "recursive expand (web links / FTP tree)")
	maxDepth := fs.Int("max-depth", 0, "max recursion depth (default 2)")
	maxFiles := fs.Int("max-files", 0, "max files when expanding")
	includeFlag := mirrorFlag{}
	fs.Var(&includeFlag, "include", "include glob (repeatable)")
	excludeFlag := mirrorFlag{}
	fs.Var(&excludeFlag, "exclude", "exclude glob (repeatable)")
	ftpsInsecure := fs.Bool("ftps-insecure", false, "skip TLS verify for FTPS/FTPES")
	trackersFlag := mirrorFlag{}
	fs.Var(&trackersFlag, "tracker", "custom BT tracker URL (repeatable)")
	trackerSubsFlag := mirrorFlag{}
	fs.Var(&trackerSubsFlag, "tracker-sub", "BT tracker subscription URL (repeatable)")
	autoSeed := fs.Bool("auto-seed", false, "seed in background after completion")
	seedOnly := fs.Bool("seed-only", false, "seed existing files without downloading")
	autoExtract := fs.Bool("auto-extract", false, "auto extract archives after completion")
	extractDir := fs.String("extract-dir", "", "extract into subdir (relative)")
	extractDelete := fs.Bool("extract-delete", false, "delete archive after extraction")
	category := fs.String("category", "", "download into category subdir")
	autoClassify := fs.Bool("auto-classify", false, "auto classify by extension")
	postScript := fs.String("post-script", "", "script to run after download")
	webhookFlag := mirrorFlag{}
	fs.Var(&webhookFlag, "webhook", "webhook URL on completion (repeatable)")
	githubMirror := fs.String("github-mirror", "", "GitHub download mirror prefix")
	githubMirrorAuto := fs.Bool("github-mirror-auto", false, "add built-in GitHub mirrors")
	muxMode := fs.String("mux-mode", "", "DASH mux: auto(by input size: pure Go or Rust streaming, fallback, then ffmpeg)|purego|ffmpeg|none")
	extensionFlag := mirrorFlag{}
	fs.Var(&extensionFlag, "extension", "extension manifest JSON (repeatable)")
	fetchAllowDirs := mirrorFlag{}
	fs.Var(&fetchAllowDirs, "allow-dir", "restrict download dirs to these roots (repeatable; empty = unrestricted)")
	fetchAllowPrivate := fs.Bool("allow-private", false, "with SSRF guard enabled, allow private/loopback network targets")
	fetchBlockPrivate := fs.Bool("block-private", false, "enable SSRF guard: block private/loopback/link-local/metadata targets (default false: allowed)")
	fetchAllowHTML := fs.Bool("allow-html", false, "allow downloading HTML responses as files")
	// 允许 URL 写在选项前（Go flag 遇到首个非选项就停止解析，这里把首个位置参数挪到末尾）
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = append(append([]string{}, args[1:]...), args[0])
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "缺少 url")
		return 2
	}
	url := fs.Arg(0)
	mirrors := []string(mirrorsFlag)
	roots, rerr := resolveAllowedDirs([]string(fetchAllowDirs))
	if rerr != nil {
		fmt.Fprintln(os.Stderr, "allow-dir 配置无效:", rerr)
		return 2
	}
	if len(roots) > 0 && !withinAllowedDir(*dir, roots) {
		fmt.Fprintf(os.Stderr, "目录不在允许的 allow-dir 范围内: %s\n", *dir)
		return 2
	}
	for _, msg := range loadExtensions([]string(extensionFlag)) {
		fmt.Fprintln(os.Stderr, "扩展加载失败:", msg)
	}
	for _, msg := range engine.LoadInstalledExtensions(*stateDir) {
		fmt.Fprintln(os.Stderr, "已安装扩展加载失败:", msg)
	}

	emit := func(ev engine.Event) {
		if *asJSON {
			line, _ := json.Marshal(ev)
			fmt.Println(string(line))
			return
		}
		if ev.Type == "progress" && ev.Total > 0 {
			pct := float64(ev.Done) * 100 / float64(ev.Total)
			fmt.Fprintf(os.Stderr, "\r%5.1f%%  %10d / %-10d  %s/s", pct, ev.Done, ev.Total, humanBytes(int64(ev.Speed)))
		} else if ev.Type == "progress" && ev.Done > 0 {
			// 直播 HLS / 未知总长：只有已下载量
			fmt.Fprintf(os.Stderr, "\r已下载 %10d  %s/s（总长未知）", ev.Done, humanBytes(int64(ev.Speed)))
		}
		if ev.Type == "state" {
			fmt.Fprintf(os.Stderr, "\n状态: %s\n", ev.Status)
		}
	}
	eng := engine.NewWithConfig(*stateDir, engine.Config{
		MaxConcurrent: *maxConcurrent, GlobalRate: *globalRate, HostLimit: *hostLimit,
		MirrorPrefixes: []string(prefixFlag), OverseasHosts: []string(overseasFlag),
		AllowPrivateNetwork: *fetchAllowPrivate, BlockPrivateNetwork: *fetchBlockPrivate,
		AllowedDirRoots: roots,
	}, emit)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 显式传入的连接数/分片才覆盖引擎设置；未传时让 settings/默认值生效
	setFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })
	taskConns := 0
	if setFlags["conn"] {
		taskConns = *conns
	}
	taskMinSeg := int64(0)
	if setFlags["min-seg"] {
		taskMinSeg = *minSeg
	}
	tasks, err := eng.AddAuto(ctx, url, engine.Options{
		Connections: taskConns, MinSegmentSize: taskMinSeg, SpeedLimit: *rate,
		SHA256: *sha, Retries: *retries, Dir: *dir, Name: *name,
		Proxy: *proxy, Headers: headers.Map(), UserAgent: *ua, Priority: *priority,
		Cookies: *cookiesFile, SaveCookies: *saveCookies, StripeMirrors: *stripeMirrors, Subtitles: *subtitles, AudioLang: *audioLang,
		TLSCAFile: *tlsCAFile, TLSClientCert: *tlsClientCert, TLSClientKey: *tlsClientKey, TLSInsecureSkipVerify: *tlsInsecure,
		Netrc: *netrc, NetrcFile: *netrcFile, DigestAuth: *digestAuth, NTLMAuth: *ntlmAuth, StartAtMs: parseStartAtFlag(*startAt),
		VerifyResume: *verifyResume, Mirrors: mirrors,
		Checksum: *checksum, TimeoutMs: *timeoutMs, CleanupOnFailure: *cleanup, AutoMirror: *autoMirror,
		AutoProxy: *autoProxy,
		BTFiles:   parseIndexList(*btFilesFlag), BTSeed: *btSeed, BTSeedRatio: *btSeedRatio, BTSeedTimeMs: *btSeedTime, BTUpload: *btUpload,
		HTTP2: *http2, HTTPMode: httpModeFlag(*http1, *http2, *http3), MaxBandwidth: *maxBW,
		H3Connections: *h3Conns, H3CongestionControl: *h3CC, H3MaxStreamWindow: *h3StreamWin, H3MaxConnWindow: *h3ConnWin,
		Resolver: *resolver, ResolverPath: *resolverPath, ResolverScript: *resolverScript, ResolverCommand: *resolverCommand,
		AllowPrivateNetwork: *fetchAllowPrivate, BlockPrivateNetwork: *fetchBlockPrivate, AllowHTML: *fetchAllowHTML,
		Playlist: *playlist, Netdisk: *netdisk, Recursive: *recursive, MaxDepth: *maxDepth, MaxFiles: *maxFiles,
		IncludePattern: strings.Join(includeFlag, ","), ExcludePattern: strings.Join(excludeFlag, ","),
		FTPSInsecure: *ftpsInsecure, Trackers: []string(trackersFlag), TrackerSubscriptions: []string(trackerSubsFlag),
		AutoSeed: *autoSeed, SeedOnly: *seedOnly,
		AutoExtract: *autoExtract, ExtractDir: *extractDir, ExtractDelete: *extractDelete,
		Category: *category, AutoClassify: *autoClassify, PostScript: *postScript, Webhooks: []string(webhookFlag),
		GithubMirror: *githubMirror, GithubMirrorAuto: *githubMirrorAuto, MuxMode: *muxMode,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "创建任务失败:", err)
		return 1
	}
	code := 0
	for _, t := range tasks {
		done, werr := eng.Wait(ctx, t.ID)
		if werr != nil {
			fmt.Fprintln(os.Stderr, "\n等待被中断:", werr)
			return 1
		}
		if done.Status != engine.StatusCompleted {
			fmt.Fprintf(os.Stderr, "\n失败: %s (%s)\n", done.Error, done.Status)
			code = 1
			continue
		}
		fmt.Fprintf(os.Stderr, "\n完成: %s/%s (%s)\n", done.Dir, done.Name, humanBytes(done.Total))
	}
	return code
}

// loadExtensions 加载扩展清单：环境变量 TTS_EXTENSIONS（按路径分隔符拆分）+ 命令行 --extension。
// 返回加载失败的信息列表（调用方打印到 stderr，不中断启动）。
func loadExtensions(paths []string) []string {
	var all []string
	if env := strings.TrimSpace(os.Getenv("TTS_EXTENSIONS")); env != "" {
		for _, p := range strings.Split(env, string(os.PathListSeparator)) {
			if p = strings.TrimSpace(p); p != "" {
				all = append(all, p)
			}
		}
	}
	all = append(all, paths...)
	var errs []string
	for _, p := range all {
		if _, err := engine.LoadExtensionManifest(p); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", p, err))
		}
	}
	return errs
}

// cmdProtocols 列出协议支持状态（含 --extension 加载的扩展 scheme）。
func cmdProtocols(args []string) int {
	fs := flag.NewFlagSet("protocols", flag.ContinueOnError)
	ext := mirrorFlag{}
	fs.Var(&ext, "extension", "extension manifest JSON (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	for _, msg := range loadExtensions([]string(ext)) {
		fmt.Fprintln(os.Stderr, "扩展加载失败:", msg)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(engine.Protocols())
	return 0
}

// withinAllowedDir 判断 dir 是否落在 allow-dir 白名单内（未配置白名单时视为不限制）。
// 按真实路径比较（解析目标目录及其所有已存在父目录的符号链接）：
// /allowed/downloads -> /outside 这类符号链接目录会被解析到 /outside 后拒绝。
func withinAllowedDir(dir string, roots []string) bool {
	if len(roots) == 0 {
		return true
	}
	for _, root := range roots {
		if engine.PathWithinRoot(dir, root) {
			return true
		}
	}
	return false
}

// resolveAllowedDirs 把 --allow-dir 参数解析成绝对路径。
// 显式配置了 --allow-dir 但全部/部分条目无效时直接失败，禁止“白名单失效 → 退化为不限制”（fail-closed）。
func resolveAllowedDirs(flags []string) ([]string, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(flags))
	for _, p := range flags {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil, fmt.Errorf("--allow-dir 不能为空（显式配置白名单时禁止失效开放）")
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, fmt.Errorf("--allow-dir 路径无效 %q: %w", p, err)
		}
		out = append(out, abs)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--allow-dir 未提供有效目录（禁止失效开放）")
	}
	return out, nil
}

// cmdJSSandbox 是内部子命令：在独立进程（带内存上限）里执行 goja 沙箱。
// 用法：tts-kernel __js-sandbox <script> <url> [resolverArgs...]
func cmdJSSandbox(args []string) int {
	setSandboxMemoryLimit()
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "JS_SANDBOX_USAGE: __js-sandbox <script> <url> [args...]")
		return 2
	}
	script, rawURL := args[0], args[1]
	opts := engine.Options{ResolverArgs: args[2:]}
	out, err := engine.RunJSResolverGojaChild(rawURL, script, opts)
	if err != nil {
		msg := err.Error()
		switch {
		case errors.Is(err, engine.ErrJSSandboxUnsupported):
			fmt.Fprintln(os.Stderr, "JS_SANDBOX_UNSUPPORTED "+msg)
			return 3
		case strings.Contains(msg, "输出超过"):
			fmt.Fprintln(os.Stderr, "JS_SANDBOX_OUTPUT_LIMIT "+msg)
			return 4
		default:
			fmt.Fprintln(os.Stderr, msg)
			return 1
		}
	}
	if _, werr := os.Stdout.Write(out); werr != nil {
		return 1
	}
	return 0
}

// cmdExtensions 列出已注册的扩展与功能（JSON）。
func cmdExtensions(args []string) int {
	fs := flag.NewFlagSet("extensions", flag.ContinueOnError)
	extensionFlag := mirrorFlag{}
	fs.Var(&extensionFlag, "extension", "extension manifest JSON (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	for _, msg := range loadExtensions([]string(extensionFlag)) {
		fmt.Fprintln(os.Stderr, "扩展加载失败:", msg)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]any{"extensions": engine.ListExtensions(), "features": engine.ListFeatures()})
	return 0
}

// cmdResolve 只解析 URL（视频页/播放列表/网盘/FTP 目录树/网页递归），打印解析出的直链列表 JSON。
func cmdResolve(args []string) int {
	fs := flag.NewFlagSet("resolve", flag.ContinueOnError)
	resolver := fs.String("resolver", "", "resolver mode: auto|ytdlp|js|command|none")
	resolverPath := fs.String("resolver-path", "", "yt-dlp binary path")
	resolverScript := fs.String("resolver-script", "", "JS resolver script path (goja sandbox by default; node when jsRuntime=node)")
	resolverCommand := fs.String("resolver-command", "", "custom resolver executable")
	playlist := fs.Bool("playlist", false, "treat as playlist")
	netdisk := fs.Bool("netdisk", false, "treat as netdisk link")
	recursive := fs.Bool("recursive", false, "recursive expand")
	maxDepth := fs.Int("max-depth", 0, "max depth")
	maxFiles := fs.Int("max-files", 0, "max files")
	includeFlag := mirrorFlag{}
	fs.Var(&includeFlag, "include", "include glob")
	excludeFlag := mirrorFlag{}
	fs.Var(&excludeFlag, "exclude", "exclude glob")
	timeoutMs := fs.Int64("timeout", 120000, "resolve timeout in ms")
	ftpsInsecure := fs.Bool("ftps-insecure", false, "skip TLS verify for FTPS/FTPES")
	resolveExt := mirrorFlag{}
	fs.Var(&resolveExt, "extension", "extension manifest JSON (repeatable)")
	resolveAllowPrivate := fs.Bool("allow-private", false, "with SSRF guard enabled, allow private/loopback network targets")
	resolveBlockPrivate := fs.Bool("block-private", false, "enable SSRF guard: block private/loopback/link-local/metadata targets (default false: allowed)")
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = append(append([]string{}, args[1:]...), args[0])
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "缺少 url")
		return 2
	}
	rawURL := fs.Arg(0)
	for _, msg := range loadExtensions([]string(resolveExt)) {
		fmt.Fprintln(os.Stderr, "扩展加载失败:", msg)
	}
	eng := engine.NewWithConfig(defaultStateDir(), engine.Config{AllowPrivateNetwork: *resolveAllowPrivate, BlockPrivateNetwork: *resolveBlockPrivate}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*timeoutMs)*time.Millisecond)
	defer cancel()
	items, err := eng.ResolveOnly(ctx, rawURL, engine.Options{
		Resolver: *resolver, ResolverPath: *resolverPath, ResolverScript: *resolverScript, ResolverCommand: *resolverCommand,
		Playlist: *playlist, Netdisk: *netdisk, Recursive: *recursive, MaxDepth: *maxDepth, MaxFiles: *maxFiles,
		IncludePattern: strings.Join(includeFlag, ","), ExcludePattern: strings.Join(excludeFlag, ","),
		FTPSInsecure: *ftpsInsecure, AllowPrivateNetwork: *resolveAllowPrivate, BlockPrivateNetwork: *resolveBlockPrivate,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "解析失败:", err)
		return 1
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(items)
	return 0
}

func defaultStateDir() string {
	if currentGOOS == "android" {
		// Android 上 HOME 可能未设置或为 "/"（adb shell），此时回退到 /sdcard 下的隐藏目录。
		if home, err := os.UserHomeDir(); err == nil && home != "" && home != "/" {
			return strings.TrimRight(home, "/") + "/.dsh/tts-kernel"
		}
		return "/sdcard/.dsh/tts-kernel"
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "tts-kernel-state"
	}
	return strings.TrimRight(home, "/") + "/.dsh/tts-kernel"
}

func humanBytes(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v := float64(n)
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d %s", n, units[i])
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

var _ = time.Second

// mirrorFlag 支持重复的 --mirror。
type mirrorFlag []string

func (m *mirrorFlag) String() string     { return strings.Join(*m, ",") }
func (m *mirrorFlag) Set(v string) error { *m = append(*m, v); return nil }

// headerFlag 支持重复的 --header "Key: Value"。
type headerFlag []string

func (h *headerFlag) String() string { return strings.Join(*h, ",") }

func (h *headerFlag) Set(v string) error {
	*h = append(*h, v)
	return nil
}

func (h headerFlag) Map() map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, item := range h {
		if i := strings.Index(item, ":"); i > 0 {
			out[strings.TrimSpace(item[:i])] = strings.TrimSpace(item[i+1:])
		}
	}
	return out
}

// ---- serve：NDJSON 服务模式 ----

type rpcRequest struct {
	Op      string          `json:"op"`
	ID      string          `json:"id,omitempty"`
	URL     string          `json:"url,omitempty"`
	URLs    []string        `json:"urls,omitempty"`
	Rate    int64           `json:"rate,omitempty"`
	Dir     string          `json:"dir,omitempty"`
	Options *engine.Options `json:"options,omitempty"`
	Detail  bool            `json:"detail,omitempty"` // btstats 等详情查询
	// RID：请求关联 id（可选）。内核在对应回执里原样回显，客户端据此精确匹配回执，
	// 不再依赖「回执顺序 = 请求顺序」的 FIFO 假设；不带 rid 的旧客户端仍按顺序匹配。
	RID string `json:"rid,omitempty"`
	// 扩展注册通道（生态）：register 传 extension/feature，unregister 传 name。
	Extension *engine.Extension `json:"extension,omitempty"`
	Feature   *engine.Feature   `json:"feature,omitempty"`
	Name      string            `json:"name,omitempty"`
	// rpc-start：aria2 JSON-RPC 端点的监听地址与令牌（令牌不回显）。
	Listen string `json:"listen,omitempty"`
	Secret string `json:"secret,omitempty"`

	// 禁止把二进制内容塞进 NDJSON（下载好的文件内容、BT 种子二进制、原始哈希字节等）。
	// 这类数据应通过文件路径 / 共享内存 / 文件描述符传递，而不是 JSON/base64。
	Data          json.RawMessage `json:"data,omitempty"`
	Content       json.RawMessage `json:"content,omitempty"`
	Bytes         json.RawMessage `json:"bytes,omitempty"`
	Torrent       json.RawMessage `json:"torrent,omitempty"`
	TorrentBase64 string          `json:"torrentBase64,omitempty"`
	SHA256Bytes   json.RawMessage `json:"sha256Bytes,omitempty"`
}

func cmdServe(args []string) int {
	armParentDeathSignal()
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	stateDir := fs.String("state", defaultStateDir(), "state dir")
	maxConcurrent := fs.Int("max-concurrent", 0, "max concurrent tasks")
	globalRate := fs.Int64("global-rate", 0, "global rate limit")
	hostLimit := fs.Int("host-limit", 32, "per-host connection limit")
	resume := fs.Bool("resume", false, "resume paused tasks on start")
	servePrefixes := mirrorFlag{}
	fs.Var(&servePrefixes, "mirror-prefix", "mirror prefix for autoMirror (repeatable)")
	serveOverseas := mirrorFlag{}
	fs.Var(&serveOverseas, "overseas-host", "host suffix routed via proxy when autoProxy (repeatable)")
	dir := fs.String("dir", defaultDownloadDir(), "default download dir for tasks without options.dir")
	serveExtensions := mirrorFlag{}
	fs.Var(&serveExtensions, "extension", "extension manifest JSON (repeatable)")
	serveAllowDirs := mirrorFlag{}
	fs.Var(&serveAllowDirs, "allow-dir", "restrict download dirs to these roots (repeatable; empty = unrestricted)")
	serveAllowPrivate := fs.Bool("allow-private", false, "with SSRF guard enabled, allow private/loopback network targets")
	serveBlockPrivate := fs.Bool("block-private", false, "enable SSRF guard: block private/loopback/link-local/metadata targets (default false: allowed)")
	scheduleWindows := fs.String("schedule-windows", "", "time-window schedule JSON array (local time): [{start,end,days,rate,pause}]")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	for _, msg := range loadExtensions([]string(serveExtensions)) {
		fmt.Fprintln(os.Stderr, "扩展加载失败:", msg)
	}
	for _, msg := range engine.LoadInstalledExtensions(*stateDir) {
		fmt.Fprintln(os.Stderr, "已安装扩展加载失败:", msg)
	}
	serveAllowedRoots, serveRootsErr := resolveAllowedDirs([]string(serveAllowDirs))
	if serveRootsErr != nil {
		fmt.Fprintln(os.Stderr, "allow-dir 配置无效:", serveRootsErr)
		return 2
	}
	dirFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "dir" {
			dirFlagSet = true
		}
	})
	serveDir := *dir
	serveDirSource := "flag"
	if !dirFlagSet {
		serveDirSource = downloadDirSource(currentGOOS)
	}

	// 长操作（add/resolve/remove）并发上限：避免大量请求同时展开/解析打爆 goroutine 与内存
	longOpSem := make(chan struct{}, 8)
	acquireLong := func() bool {
		select {
		case longOpSem <- struct{}{}:
			return true
		default:
			return false
		}
	}
	var outMu sync.Mutex
	write := func(v any) {
		outMu.Lock()
		defer outMu.Unlock()
		raw, err := json.Marshal(v)
		if err != nil {
			return
		}
		fmt.Println(string(raw))
	}
	// makeReply 为单个请求生成回执函数：把该请求的关联 id（rid）回显到回执里。
	// 用 per-request 闭包而不是全局变量，这样 add/resolve 可以并发处理而不会串 rid。
	makeReply := func(rid string) func(map[string]any) {
		return func(v map[string]any) {
			if rid != "" {
				v["rid"] = rid
			}
			write(v)
		}
	}

	var rpcHubPtr atomic.Pointer[rpcHub]
	eng := engine.NewWithConfig(*stateDir, engine.Config{
		MaxConcurrent: *maxConcurrent, GlobalRate: *globalRate, HostLimit: *hostLimit,
		MirrorPrefixes: []string(servePrefixes), OverseasHosts: []string(serveOverseas),
		DefaultDir:          serveDir,
		AllowPrivateNetwork: *serveAllowPrivate, BlockPrivateNetwork: *serveBlockPrivate,
		AllowedDirRoots: serveAllowedRoots,
	}, func(ev engine.Event) {
		if h := rpcHubPtr.Load(); h != nil {
			h.handleEvent(ev)
		}
		write(ev)
	})
	if strings.TrimSpace(*scheduleWindows) != "" {
		if err := eng.SetSetting("scheduleWindows", strings.TrimSpace(*scheduleWindows)); err != nil {
			fmt.Fprintln(os.Stderr, "schedule-windows 配置无效:", err)
			return 2
		}
	}
	hub := newRPCHub(eng, *stateDir)
	rpcHubPtr.Store(hub)
	defer hub.stopAll()

	if *resume {
		eng.ResumeAll()
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rawReq map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &rawReq); err != nil {
			write(map[string]any{"ev": "error", "message": "invalid json: " + err.Error()})
			continue
		}
		// 关联 id：即使后续校验失败也要回显，客户端才能把回执对到自己的请求上
		rid := ridOfRaw(rawReq)
		reply := makeReply(rid)
		if msg := validateServeRequest(rawReq); msg != "" {
			reply(map[string]any{"ev": "error", "message": msg})
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			reply(map[string]any{"ev": "error", "message": "invalid json: " + err.Error()})
			continue
		}
		if len(req.URLs) > 50 {
			reply(map[string]any{"ev": "error", "message": "too many urls (max 50)"})
			continue
		}
		if len(req.URL) > 8192 {
			reply(map[string]any{"ev": "error", "message": "url too long (max 8192)"})
			continue
		}
		{
			tooLong := false
			for _, u := range req.URLs {
				if len(u) > 8192 {
					tooLong = true
					break
				}
			}
			if tooLong {
				reply(map[string]any{"ev": "error", "message": "url too long (max 8192)"})
				continue
			}
		}
		switch req.Op {
		case "version":
			reply(map[string]any{
				"ev": "version", "version": kernelVersion, "api": ndjsonAPI, "protocol": "ndjson",
				"minPlugin": "0.6.0",
			})
		case "add":
			if !acquireLong() {
				reply(map[string]any{"ev": "error", "message": "内核繁忙：并发操作过多，请稍后重试"})
				continue
			}
			// 长操作放到 goroutine：内核不再串行阻塞，add 期间 list/pause/cancel/remove 仍可立即处理。
			go func(req rpcRequest, reply func(map[string]any)) {
				defer func() { <-longOpSem }()
				opts := engine.Options{}
				if req.Options != nil {
					opts = *req.Options
				}
				urls := append([]string{}, req.URLs...)
				if req.URL != "" {
					urls = append(urls, req.URL)
				}
				if len(urls) == 0 {
					reply(map[string]any{"ev": "error", "message": "missing url"})
					return
				}
				if strings.TrimSpace(opts.Dir) == "" {
					opts.Dir = serveDir
				}
				if len(serveAllowedRoots) > 0 && !withinAllowedDir(opts.Dir, serveAllowedRoots) {
					reply(map[string]any{"ev": "error", "message": fmt.Sprintf("目录不在允许的 allow-dir 范围内: %s", opts.Dir)})
					return
				}
				// 协议约定：一次请求只回一行。批量部分失败时把失败信息并入同一条回执（failed/errors），
				// 不能额外再写一行 error —— 插件按 FIFO 匹配回执，多出的行会被错配给后续请求。
				// 时间预算：总预算 100s（小于插件 120s 请求超时），每个 URL 最多 90s；预算耗尽后剩余 URL 不再尝试并计入失败。
				addCtx, addCancel := context.WithTimeout(context.Background(), 100*time.Second)
				ids := make([]string, 0)
				failed := make([]string, 0)
				errs := make([]string, 0)
				for i, u := range urls {
					if addCtx.Err() != nil {
						for _, rest := range urls[i:] {
							failed = append(failed, rest)
							errs = append(errs, "总时间预算耗尽，未尝试: "+rest)
						}
						break
					}
					uCtx, uCancel := context.WithTimeout(addCtx, 90*time.Second)
					tasks, err := eng.AddAuto(uCtx, u, opts)
					uCancel()
					// 即使返回错误，也可能已经创建了部分子任务（ExpandAdd 部分成功），这些 id 要保留
					for _, t := range tasks {
						if t != nil && t.ID != "" {
							ids = append(ids, t.ID)
						}
					}
					if err != nil {
						failed = append(failed, u)
						errs = append(errs, err.Error())
					}
				}
				addCancel()
				if len(ids) == 0 {
					msg := "add failed"
					if len(errs) > 0 {
						msg = errs[0]
					}
					reply(map[string]any{"ev": "error", "message": msg, "failed": failed, "errors": errs})
				} else {
					reply(map[string]any{"ev": "added", "id": ids[0], "ids": ids, "failed": failed, "errors": errs})
				}
			}(req, reply)
		case "remove":
			// 从内核彻底移除任务记录：进行中的先取消；若该 BT 任务在后台自动做种，一并停止做种并关闭 torrent client。
			// 只删记录与运行态，不删磁盘文件（插件按 deleteFile 自行处理文件）。
			// RemoveResult 可能等待任务取消（最多 5s），放 goroutine 避免阻塞其它 op。
			if !acquireLong() {
				reply(map[string]any{"ev": "error", "message": "内核繁忙：并发操作过多，请稍后重试"})
				continue
			}
			go func(req rpcRequest, reply func(map[string]any)) {
				defer func() { <-longOpSem }()
				if req.ID == "" {
					reply(map[string]any{"ev": "error", "message": "remove 需要 id"})
					return
				}
				if err := eng.RemoveResult(req.ID); err != nil {
					reply(map[string]any{"ev": "error", "message": err.Error()})
				} else {
					reply(map[string]any{"ev": "ok", "op": "remove", "id": req.ID})
				}
			}(req, reply)
		case "retry":
			if err := eng.Retry(req.ID); err != nil {
				reply(map[string]any{"ev": "error", "message": err.Error()})
			} else {
				reply(map[string]any{"ev": "ok", "op": "retry", "id": req.ID})
			}
		case "pause":
			if err := eng.Pause(req.ID); err != nil {
				reply(map[string]any{"ev": "error", "message": err.Error()})
			} else {
				reply(map[string]any{"ev": "ok", "op": "pause", "id": req.ID})
			}
		case "resume":
			if err := eng.Resume(req.ID); err != nil {
				reply(map[string]any{"ev": "error", "message": err.Error()})
			} else {
				reply(map[string]any{"ev": "ok", "op": "resume", "id": req.ID})
			}
		case "cancel":
			if err := eng.Cancel(req.ID); err != nil {
				reply(map[string]any{"ev": "error", "message": err.Error()})
			} else {
				reply(map[string]any{"ev": "ok", "op": "cancel", "id": req.ID})
			}
		case "list":
			reply(map[string]any{"ev": "list", "tasks": eng.ListViews()})
		case "limit":
			eng.SetGlobalRate(req.Rate)
			reply(map[string]any{"ev": "ok", "op": "limit", "rate": req.Rate})
		case "resolve":
			if !acquireLong() {
				reply(map[string]any{"ev": "error", "message": "内核繁忙：并发操作过多，请稍后重试"})
				continue
			}
			// 只解析（不下载）：返回解析出的直链/播放列表/目录树列表（长操作，放 goroutine 不阻塞其它 op）
			go func(req rpcRequest, reply func(map[string]any)) {
				defer func() { <-longOpSem }()
				opts := engine.Options{}
				if req.Options != nil {
					opts = *req.Options
				}
				rawURL := req.URL
				if rawURL == "" && len(req.URLs) > 0 {
					rawURL = req.URLs[0]
				}
				if rawURL == "" {
					reply(map[string]any{"ev": "error", "message": "resolve 需要 url"})
					return
				}
				resCtx, cancelRes := context.WithTimeout(context.Background(), 120*time.Second)
				items, err := eng.ResolveOnly(resCtx, rawURL, opts)
				cancelRes()
				if err != nil {
					reply(map[string]any{"ev": "error", "message": err.Error()})
				} else {
					reply(map[string]any{"ev": "resolved", "url": rawURL, "count": len(items), "items": items, "sharePage": engine.LooksLikeSharePage(rawURL)})
				}
			}(req, reply)
		case "btstats":
			// 查询 BT 任务的 tracker/peer/分片统计（id 为空返回全部 BT 任务摘要）
			ids := []string{}
			if req.ID != "" {
				ids = append(ids, req.ID)
			} else {
				for _, v := range eng.ListViews() {
					if v.Protocol == "torrent" || v.Protocol == "magnet" {
						ids = append(ids, v.ID)
					}
				}
			}
			stats := make([]*engine.BTTaskInfo, 0, len(ids))
			for _, id := range ids {
				if info, err := eng.BTStats(id, req.Detail); err == nil && info != nil {
					info.ID = id
					stats = append(stats, info)
				}
			}
			reply(map[string]any{"ev": "btstats", "stats": stats})
		case "rpc-start":
			if info, err := hub.start(req.Listen, req.Secret); err != nil {
				reply(map[string]any{"ev": "error", "message": err.Error()})
			} else {
				reply(map[string]any{"ev": "rpc", "ok": true, "action": "start", "server": info, "servers": hub.status()})
			}
		case "rpc-status":
			reply(map[string]any{"ev": "rpc", "ok": true, "action": "status", "servers": hub.status()})
		case "rpc-stop":
			if err := hub.stop(req.Listen); err != nil {
				reply(map[string]any{"ev": "error", "message": err.Error()})
			} else {
				reply(map[string]any{"ev": "rpc", "ok": true, "action": "stop", "servers": hub.status()})
			}
		case "extensions":
			reply(map[string]any{"ev": "extensions", "extensions": engine.ListExtensions(), "features": engine.ListFeatures()})
		case "register":
			if req.Extension != nil {
				if err := engine.RegisterExtension(*req.Extension); err != nil {
					reply(map[string]any{"ev": "error", "message": err.Error()})
				} else {
					reply(map[string]any{"ev": "ok", "op": "register", "extension": req.Extension})
				}
			} else if req.Feature != nil {
				if err := engine.RegisterFeature(*req.Feature); err != nil {
					reply(map[string]any{"ev": "error", "message": err.Error()})
				} else {
					reply(map[string]any{"ev": "ok", "op": "register", "feature": req.Feature})
				}
			} else {
				reply(map[string]any{"ev": "error", "message": "register 需要 extension 或 feature 对象"})
			}
		case "unregister":
			if strings.TrimSpace(req.Name) == "" {
				reply(map[string]any{"ev": "error", "message": "unregister 需要 name"})
			} else if engine.UnregisterExtension(req.Name) {
				reply(map[string]any{"ev": "ok", "op": "unregister", "name": req.Name})
			} else {
				reply(map[string]any{"ev": "error", "message": "没有这个扩展: " + req.Name})
			}
		case "getdir":
			reply(map[string]any{"ev": "dir", "dir": serveDir, "source": serveDirSource})
		case "setdir":
			newDir := strings.TrimSpace(req.Dir)
			if newDir == "" {
				// 重置为默认目录同样受白名单约束：先校验再修改 saved 配置与运行状态（不允许绕过白名单重置）
				candidate := defaultDownloadDir()
				if candAbs, aerr := filepath.Abs(candidate); aerr == nil {
					if len(serveAllowedRoots) > 0 && !withinAllowedDir(candAbs, serveAllowedRoots) {
						reply(map[string]any{"ev": "error", "message": fmt.Sprintf("默认目录不在允许的 allow-dir 范围内，未重置: %s", candAbs)})
						break
					}
				}
				if err := clearSavedDir(); err != nil {
					reply(map[string]any{"ev": "error", "message": "清除下载目录设置失败: " + err.Error()})
					break
				}
				serveDir = candidate
				serveDirSource = downloadDirSource(currentGOOS)
				eng.SetDefaultDir(serveDir)
				reply(map[string]any{"ev": "ok", "op": "setdir", "dir": serveDir, "source": serveDirSource})
				break
			}
			// 先做白名单真实路径校验（不创建目录），通过后再 prepareDownloadDir 建目录——
			// 避免“目录在白名单外被拒绝，但磁盘上已经多出了新建目录”的副作用。
			candAbs, err := filepath.Abs(expandTilde(newDir))
			if err != nil {
				reply(map[string]any{"ev": "error", "message": "设置下载目录失败: " + err.Error()})
				break
			}
			if len(serveAllowedRoots) > 0 && !withinAllowedDir(candAbs, serveAllowedRoots) {
				reply(map[string]any{"ev": "error", "message": fmt.Sprintf("目录不在允许的 allow-dir 范围内: %s", candAbs)})
				break
			}
			abs, err := prepareDownloadDir(newDir)
			if err != nil {
				reply(map[string]any{"ev": "error", "message": "设置下载目录失败: " + err.Error()})
				break
			}
			if err := saveSavedDir(abs); err != nil {
				reply(map[string]any{"ev": "error", "message": "保存下载目录设置失败: " + err.Error()})
				break
			}
			serveDir = abs
			serveDirSource = "setdir"
			eng.SetDefaultDir(serveDir)
			reply(map[string]any{"ev": "ok", "op": "setdir", "dir": serveDir, "source": serveDirSource})
		case "shutdown":
			reply(map[string]any{"ev": "ok", "op": "shutdown"})
			return 0
		default:
			reply(map[string]any{"ev": "error", "message": "unknown op: " + req.Op})
		}
	}
	if err := scanner.Err(); err != nil {
		write(map[string]any{"ev": "error", "message": "stdin: " + err.Error()})
		return 1
	}
	return 0
}

// NDJSON 是控制面协议：只接受这些顶层字段；不承载二进制负载（下载文件内容 / 种子二进制 / 原始哈希字节）。
var serveAllowedFields = map[string]bool{"op": true, "id": true, "url": true, "urls": true, "rate": true, "dir": true, "options": true, "detail": true, "rid": true, "extension": true, "feature": true, "name": true, "listen": true, "secret": true}

var serveBinaryFields = map[string]bool{
	"data": true, "content": true, "bytes": true, "torrent": true, "torrentBase64": true, "sha256Bytes": true,
}

// engine.Options 的 JSON 字段白名单（未知字段拒绝，避免夹带二进制/意外字段）。
var optionsAllowedFields = map[string]bool{
	"connections": true, "minSegmentSize": true, "speedLimit": true, "sha256": true, "retries": true,
	"dir": true, "name": true, "headers": true, "proxy": true, "userAgent": true, "priority": true,
	"cookies": true, "saveCookies": true,
	"verifyResume": true, "mirrors": true, "checksum": true, "timeoutMs": true, "cleanupOnFailure": true,
	"autoMirror": true, "btPeers": true, "btListenPort": true, "autoProxy": true, "btFiles": true,
	"btSeed": true, "btSeedTimeMs": true, "btSeedRatio": true, "btUpload": true, "ed2kServers": true, "ed2kDhtNodes": true,
	"http2": true, "ed2kServerMetURL": true, "ed2kNodesDatURL": true, "maxBandwidth": true, "httpMode": true,
	"h3Connections": true, "h3CongestionControl": true, "h3MaxStreamWindow": true, "h3MaxConnWindow": true,
	"stripeMirrors": true, "subtitles": true,
	"tlsCAFile": true, "tlsClientCert": true, "tlsClientKey": true, "tlsInsecureSkipVerify": true,
	"netrc": true, "netrcFile": true, "digestAuth": true, "ntlmAuth": true, "startAt": true, "audioLang": true,
	"sshHostKey": true, "sshKnownHosts": true, "sshInsecureIgnoreHostKey": true,
	"resolver": true, "resolverPath": true, "resolverScript": true, "resolverCommand": true, "resolverArgs": true,
	"jsRuntime": true, "nodePath": true,
	"playlist": true, "netdisk": true, "recursive": true, "maxDepth": true, "maxFiles": true,
	"includePattern": true, "excludePattern": true, "relDir": true, "ftpsInsecure": true,
	"trackers": true, "trackerSubscriptions": true, "autoSeed": true, "seedOnly": true, "seedName": true,
	"autoExtract": true, "extractDir": true, "extractDelete": true, "category": true, "autoClassify": true,
	"postScript": true, "webhooks": true, "githubMirror": true, "githubMirrorAuto": true, "muxMode": true,
	"allowPrivateNetwork": true, "blockPrivateNetwork": true, "allowHTML": true,
}

// ridOfRaw 从原始请求里取关联 id（rid）；缺失或类型不对返回空串。
func ridOfRaw(raw map[string]json.RawMessage) string {
	v, ok := raw["rid"]
	if !ok || len(v) == 0 || string(v) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(v, &s) != nil {
		return ""
	}
	if len(s) > 128 {
		return ""
	}
	return s
}

// validateServeRequest 校验 NDJSON 顶层字段与 options 字段；返回空串表示通过。
func validateServeRequest(raw map[string]json.RawMessage) string {
	for k := range raw {
		if serveBinaryFields[k] {
			return "NDJSON 只传控制信息：不支持内联二进制（data/content/bytes/torrent/torrentBase64/sha256Bytes）；请传本地文件路径（如 .torrent/.meta4 的绝对路径或 file:// URL），大块数据请用共享内存或文件描述符传递"
		}
	}
	for k := range raw {
		if !serveAllowedFields[k] {
			return fmt.Sprintf("unknown field %q：NDJSON 只接受 op/id/url/urls/rate/options/detail/rid；二进制数据请走文件路径 / 共享内存 / 文件描述符", k)
		}
	}
	if optRaw, ok := raw["options"]; ok && len(optRaw) > 0 && string(optRaw) != "null" {
		var opts map[string]json.RawMessage
		if err := json.Unmarshal(optRaw, &opts); err != nil {
			return "options 必须是对象"
		}
		for k := range opts {
			if !optionsAllowedFields[k] {
				return fmt.Sprintf("unknown option %q", k)
			}
		}
	}
	return ""
}

// cmdRPC 启动 aria2 JSON-RPC 兼容层（独立 HTTP 服务；与 NDJSON serve 互不干扰）。
// 安全约定：插件始终走 NDJSON over stdio；本层为兼容 aria2 客户端生态提供。默认只监听回环；
// 非回环监听必须在启动阶段提供 secret（aria2 --rpc-secret 风格），否则拒绝启动（fail-closed）。
func cmdRPC(args []string) int {
	fs := flag.NewFlagSet("rpc", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:6800", "aria2 JSON-RPC listen address (HTTP)")
	secret := fs.String("secret", "", "RPC secret (aria2 --rpc-secret style: token:<secret>)")
	stateDir := fs.String("state", defaultStateDir(), "state dir")
	maxConcurrent := fs.Int("max-concurrent", 0, "max concurrent tasks")
	globalRate := fs.Int64("global-rate", 0, "global rate limit")
	hostLimit := fs.Int("host-limit", 32, "per-host connection limit")
	resume := fs.Bool("resume", false, "resume paused tasks on start")
	saveSession := fs.String("save-session", "", "aria2 --save-session: file written by aria2.saveSession")
	inputFile := fs.String("input-file", "", "aria2 --input-file: load tasks from this file at startup")
	rpcAllowPrivate := fs.Bool("allow-private", false, "with SSRF guard enabled, allow private/loopback network targets")
	rpcBlockPrivate := fs.Bool("block-private", false, "enable SSRF guard: block private/loopback/link-local/metadata targets (default false: allowed)")
	rpcPrefixes := mirrorFlag{}
	fs.Var(&rpcPrefixes, "mirror-prefix", "mirror prefix for autoMirror (repeatable)")
	rpcOverseas := mirrorFlag{}
	fs.Var(&rpcOverseas, "overseas-host", "host suffix routed via proxy when autoProxy (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	listenVal := strings.TrimSpace(*listen)
	if listenVal == "" {
		listenVal = "127.0.0.1:6800"
	}
	secretVal := strings.TrimSpace(*secret)
	if !rpcListenIsLoopback(listenVal) && secretVal == "" {
		fmt.Fprintf(os.Stderr, "rpc: 非回环监听 %s 必须提供 --secret（aria2 --rpc-secret 风格；空 secret 只允许回环监听）\n", listenVal)
		return 2
	}
	*listen = listenVal
	*secret = secretVal

	var srv *aria2.Server
	eng := engine.NewWithConfig(*stateDir, engine.Config{
		MaxConcurrent: *maxConcurrent, GlobalRate: *globalRate, HostLimit: *hostLimit,
		MirrorPrefixes: []string(rpcPrefixes), OverseasHosts: []string(rpcOverseas),
		AllowPrivateNetwork: *rpcAllowPrivate, BlockPrivateNetwork: *rpcBlockPrivate,
	}, func(ev engine.Event) {
		if srv != nil {
			srv.HandleEvent(ev)
		}
	})
	srv = aria2.NewServer(eng, aria2.Config{Listen: *listen, Secret: *secret, StateDir: *stateDir, SaveSession: *saveSession})
	if strings.TrimSpace(*inputFile) != "" {
		n, lerr := aria2.LoadInputFile(eng, *inputFile)
		if lerr != nil {
			fmt.Fprintf(os.Stderr, "rpc: input-file: %v（已导入 %d 条）\n", lerr, n)
		} else {
			fmt.Fprintf(os.Stderr, "rpc: input-file: 已导入 %d 条任务\n", n)
		}
	}
	if *resume {
		eng.ResumeAll()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(os.Stderr, "tts-kernel rpc: aria2 JSON-RPC listening on http://%s/jsonrpc\n", *listen)
	if err := srv.ListenAndServe(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "rpc:", err)
		return 1
	}
	return 0
}

func cmdDetect(args []string) int {
	fs := flag.NewFlagSet("detect", flag.ContinueOnError)
	proxy := fs.String("proxy", "", "proxy url (http/https/socks5/socks5h)")
	headers := headerFlag{}
	fs.Var(&headers, "header", "custom header k:v")
	ua := fs.String("user-agent", "", "user agent")
	stateDir := fs.String("state", defaultStateDir(), "state dir")
	detectAllowPrivate := fs.Bool("allow-private", false, "with SSRF guard enabled, allow private/loopback network targets")
	detectBlockPrivate := fs.Bool("block-private", false, "enable SSRF guard: block private/loopback/link-local/metadata targets (default false: allowed)")
	detectHTTPMode := fs.String("http-mode", "", "HTTP protocol: auto|h1|h2|h3 (h3 prefers QUIC, falls back to h1/h2)")
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = append(append([]string{}, args[1:]...), args[0])
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "缺少 url")
		return 2
	}
	rawURL := fs.Arg(0)
	proto := engine.DetectProtocol(rawURL)
	out := map[string]any{"url": rawURL, "protocol": string(proto)}
	implemented := false
	for _, p := range engine.Protocols() {
		if p.Protocol == proto {
			implemented = p.Implemented
			out["note"] = p.Note
		}
	}
	out["implemented"] = implemented
	if !implemented {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
		return 0
	}
	eng := engine.NewWithConfig(*stateDir, engine.Config{AllowPrivateNetwork: *detectAllowPrivate, BlockPrivateNetwork: *detectBlockPrivate}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	opts := engine.Options{Proxy: *proxy, Headers: headers.Map(), UserAgent: *ua, HTTPMode: *detectHTTPMode, AllowPrivateNetwork: *detectAllowPrivate, BlockPrivateNetwork: *detectBlockPrivate}
	// ProbeURL 需要 task 的 Options/client，这里直接用 HTTP 探测路径（等价于 add 前的预检）。
	info, err := eng.ProbeURLWithOptions(ctx, rawURL, opts)
	if err != nil {
		out["error"] = err.Error()
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
		return 1
	}
	out["total"] = info.Total
	out["supportsRange"] = info.SupportsRange
	out["httpProto"] = info.HTTPProto
	out["etag"] = info.ETag
	out["lastModified"] = info.LastModified
	out["fileName"] = info.FileName
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
	return 0
}

// parseStartAtFlag 解析 --start-at：Unix 毫秒 / Unix 秒 / RFC3339 / 时长（如 10m、1h、30s）。
func parseStartAtFlag(v string) int64 {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
		if n < 100000000000 { // 秒级时间戳（< 1e11 视为秒）
			return n * 1000
		}
		return n
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t.UnixMilli()
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return time.Now().Add(d).UnixMilli()
	}
	return 0
}

func httpModeFlag(http1, http2, http3 bool) string {
	if http3 {
		return "h3"
	}
	if http2 {
		return "h2"
	}
	if http1 {
		return "h1"
	}
	return ""
}

func parseIndexList(s string) []int {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []int
	for _, part := range strings.Split(s, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil && n >= 0 {
			out = append(out, n)
		}
	}
	return out
}

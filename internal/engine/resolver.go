package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// ResolvedItem 是解析器（yt-dlp / JS / 自定义命令）输出的一个可下载条目。
type ResolvedItem struct {
	URL     string            `json:"url"`
	Name    string            `json:"name,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Mirrors []string          `json:"mirrors,omitempty"`
	// RelDir 仅在递归/目录树解析时有值：建议落到的相对子目录（已清洗，不含 ..）。
	// 下载时由调用方并入任务目录（ExpandAdd 内部处理）；只解析时供上层展示/复用。
	RelDir string `json:"relDir,omitempty"`
}

const (
	resolverMaxStdout = 8 << 20 // 子进程 stdout 上限 8MB
	resolverMaxStderr = 4 << 10 // stderr 进错误信息最多保留 4KB
	resolverDefTimout = 60 * time.Second
	resolverMaxTimout = 120 * time.Second
	resolverMaxItems  = 2000 // 单次解析返回条目硬上限（防脚本失控刷屏）
)

// allowedResolvedSchemes 是允许从解析结果进入下载任务的协议白名单。
// 明确禁止 file:// / jar:// / data: 等可能读取本地文件或触发非预期行为的 scheme。
var allowedResolvedSchemes = map[string]bool{
	"http": true, "https": true, "ftp": true, "ftps": true, "sftp": true,
}

// validateResolvedURL 校验外部解析产物的 URL：必须是白名单协议且带合法主机名。
func validateResolvedURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("解析结果包含空 URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("解析 URL 无效 %q: %w", trimmed, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if !allowedResolvedSchemes[scheme] {
		return fmt.Errorf("不允许的 URL 协议 %q（仅允许 http/https/ftp/ftps/sftp）：%s", u.Scheme, trimmed)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("URL 缺少主机名：%s", trimmed)
	}
	return nil
}

// sanitizeHeaderMap 只保留合法 HTTP 请求头名、且值不含 CR/LF 的键值对。
func sanitizeHeaderMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		k = strings.TrimSpace(k)
		lk := strings.ToLower(k)
		switch lk {
		case "content-length", "host", "connection", "transfer-encoding", "range":
			continue // 防协议头被外部解析器篡改
		}
		if !validHeaderName(k) || strings.ContainsAny(v, "\r\n") {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			continue
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
			continue
		default:
			return false
		}
	}
	return true
}

// looksLikeSharePage 判断 URL 是否像视频页 / 网盘分享页（而非普通文件直链）。
func looksLikeSharePage(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	p := strings.ToLower(u.Path)
	type rule struct {
		domain string
		substr string // 路径需包含的特征片段；空表示仅匹配域名即可
	}
	rules := []rule{
		{"youtube.com", "/watch"}, {"youtube.com", "/playlist"}, {"youtube.com", "/shorts/"},
		{"youtu.be", "/"}, {"bilibili.com", "/video/"}, {"b23.tv", "/"},
		{"vimeo.com", "/"}, {"twitch.tv", "/videos/"}, {"twitch.tv", "/clip/"},
		{"douyin.com", "/video/"}, {"douyin.com", "/user/"}, {"iesdouyin.com", "/"},
		{"weibo.com", "/tv/show"}, {"weibo.com", "/status/"},
		{"quark.cn", "/s/"}, {"pan.quark.cn", "/s/"},
		{"pan.baidu.com", "/s/"}, {"pan.baidu.com", "/share/"},
		{"123pan.com", "/s/"}, {"123865.com", "/s/"}, {"123912.com", "/s/"}, {"123684.com", "/s/"},
		{"aliyundrive.com", "/s/"}, {"alipan.com", "/s/"}, {"www.aliyundrive.com", "/s/"},
		{"lanzou", "/b/"}, {"lanzou", "/i/"},
		{"tiktok.com", "/video/"}, {"x.com", "/status/"}, {"twitter.com", "/status/"},
		{"acfun.cn", "/v/"}, {"ixigua.com", "/"}, {"youku.com", "/video/"}, {"iqiyi.com", "/v_"},
	}
	for _, r := range rules {
		h := strings.TrimPrefix(host, "www.")
		if host == r.domain || strings.HasSuffix(host, "."+r.domain) ||
			(strings.HasPrefix(r.domain, "lanzou") && strings.HasPrefix(h, "lanzou") && strings.Contains(h, ".com")) {
			if r.substr == "" || strings.Contains(p, r.substr) || (r.domain == "youtu.be" && p != "") {
				return true
			}
		}
	}
	// 常见网盘分享 query 参数兜底（如 ?shareid=xxx&uk=xxx 的分享页）
	return false
}

// LooksLikeSharePage 是 looksLikeSharePage 的导出包装（供 CLI / NDJSON resolve 返回提示用）。
func LooksLikeSharePage(rawURL string) bool { return looksLikeSharePage(rawURL) }

// shouldAutoResolve 根据 Resolver 模式判断是否需要走解析器。
// 返回值 auto 表示「自动模式下由规则命中」，便于未安装 yt-dlp 时优雅回退直链。
func shouldAutoResolve(rawURL string, opts Options) (needed bool, auto bool) {
	mode := strings.ToLower(strings.TrimSpace(opts.Resolver))
	switch mode {
	case "none":
		return false, false
	case "ytdlp", "js", "command":
		return true, false
	case "", "auto":
		if opts.Playlist || opts.Netdisk || looksLikeSharePage(rawURL) {
			return true, true
		}
		return false, false
	default:
		return false, false
	}
}

// resolverTimeout 计算解析子进程超时：默认 60s，支持 opts.TimeoutMs 覆盖，硬上限 120s。
func resolverTimeout(opts Options) time.Duration {
	d := resolverDefTimout
	if opts.TimeoutMs > 0 {
		d = time.Duration(opts.TimeoutMs) * time.Millisecond
	}
	if d > resolverMaxTimout {
		d = resolverMaxTimout
	}
	if d <= 0 {
		d = resolverDefTimout
	}
	return d
}

// runResolverCommandSplit 与 runResolverCommand 类似，但同时返回 stderr（用于识别沙箱子进程的错误标记）。
func runResolverCommandSplit(ctx context.Context, bin string, args []string, extraEnv []string, timeout time.Duration) ([]byte, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Stdin = nil
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", fmt.Errorf("创建解析器 stdout 管道失败: %w", err)
	}
	var stderrBuf limitedBuffer
	stderrBuf.max = resolverMaxStderr
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		return nil, "", fmt.Errorf("启动解析器 %q 失败: %w", bin, err)
	}
	data, readErr := io.ReadAll(io.LimitReader(stdoutPipe, resolverMaxStdout+1))
	if int64(len(data)) > resolverMaxStdout {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, stderrBuf.suffix(), fmt.Errorf("解析器输出超过 %dMB 上限，已终止", resolverMaxStdout>>20)
	}
	waitErr := cmd.Wait()
	stderrText := stderrBuf.suffix()
	if readErr != nil {
		return nil, stderrText, fmt.Errorf("读取解析器输出失败: %w", readErr)
	}
	if cctx.Err() != nil {
		if ctx.Err() != nil {
			return nil, stderrText, fmt.Errorf("解析器被取消: %w", ctx.Err())
		}
		return nil, stderrText, fmt.Errorf("解析器执行超时（%s）已终止%s", timeout, stderrText)
	}
	if waitErr != nil {
		return nil, stderrText, fmt.Errorf("解析器退出异常: %v%s", waitErr, stderrText)
	}
	return data, stderrText, nil
}

// runResolverCommand 运行外部解析程序（严禁 shell 拼接）。
// 安全约束：Stdin=nil、CommandContext 超时/取消、stdout 限制 8MB、stderr 只保留最后 4KB。
func runResolverCommand(ctx context.Context, bin string, args []string, extraEnv []string, timeout time.Duration) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Stdin = nil // 禁止子进程读取 stdin
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 resolver stdout 管道失败: %w", err)
	}
	var stderrBuf limitedBuffer
	stderrBuf.max = resolverMaxStderr
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动解析器 %q 失败: %w", bin, err)
	}
	// 最多多读 1 字节以检测超限
	data, readErr := io.ReadAll(io.LimitReader(stdoutPipe, resolverMaxStdout+1))
	if int64(len(data)) > resolverMaxStdout {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("解析器输出超过 %dMB 上限，已终止", resolverMaxStdout>>20)
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, fmt.Errorf("读取解析器输出失败: %w", readErr)
	}
	if cctx.Err() != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("解析器被取消: %w", ctx.Err())
		}
		return nil, fmt.Errorf("解析器执行超时（%s）已终止%s", timeout, stderrBuf.suffix())
	}
	if waitErr != nil {
		return nil, fmt.Errorf("解析器退出异常: %v%s", waitErr, stderrBuf.suffix())
	}
	return data, nil
}

type limitedBuffer struct {
	buf []byte
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(b.buf)+len(p) > b.max {
		keep := b.max - len(b.buf)
		if keep > 0 {
			b.buf = append(b.buf, p[:keep]...)
		}
	} else {
		b.buf = append(b.buf, p...)
	}
	return n, nil
}

func (b *limitedBuffer) suffix() string {
	if len(b.buf) == 0 {
		return ""
	}
	s := strings.TrimSpace(string(b.buf))
	if s == "" {
		return ""
	}
	return "（stderr: " + s + "）"
}

// ---- yt-dlp ----

// resolveYTDLPDirect 调用 yt-dlp --dump-json 解析视频页/播放列表。
func resolveYTDLPDirect(ctx context.Context, rawURL string, opts Options, auto bool) ([]ResolvedItem, error) {
	bin := strings.TrimSpace(opts.ResolverPath)
	if bin == "" {
		bin = "yt-dlp"
	}
	lookBin, err := exec.LookPath(bin)
	if err != nil {
		if auto {
			// auto 模式未安装 yt-dlp：回退普通下载（调用方处理）
			return nil, errYTDLPNotInstalled
		}
		return nil, fmt.Errorf("未找到 yt-dlp（查找 %q）：请先安装 yt-dlp（例如 `pip install -U yt-dlp` 或 `brew install yt-dlp`），或在 Options.ResolverPath 指定 yt-dlp 可执行文件完整路径", bin)
	}
	args := []string{"--dump-json", "--no-warnings", "--no-progress"}
	if opts.Playlist {
		args = append(args, "--yes-playlist")
	} else {
		args = append(args, "--no-playlist")
	}
	args = append(args, opts.ResolverArgs...)
	if strings.HasPrefix(rawURL, "-") {
		return nil, fmt.Errorf("非法 URL：不能以 - 开头（防止选项注入）")
	}
	args = append(args, "--", rawURL)
	out, err := runResolverCommand(ctx, lookBin, args, []string{"TTS_RESOLVER_URL=" + rawURL}, resolverTimeout(opts))
	if err != nil {
		return nil, err
	}
	return parseYTDLPOutput(out)
}

var errYTDLPNotInstalled = errors.New("yt-dlp not installed (auto mode fallback)")

func parseYTDLPOutput(out []byte) ([]ResolvedItem, error) {
	var entries []map[string]any
	// 优先逐行解析（--dump-json 每条目一行）
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var e map[string]any
		if err := json.Unmarshal(line, &e); err != nil {
			entries = nil
			break
		}
		entries = append(entries, e)
	}
	if entries == nil {
		// 兼容整体为 JSON 数组或单对象（多行格式化 JSON）的情况
		trimmed := bytes.TrimSpace(out)
		if len(trimmed) == 0 {
			return nil, errors.New("yt-dlp 未输出任何内容")
		}
		if trimmed[0] == '[' {
			if err := json.Unmarshal(trimmed, &entries); err != nil {
				return nil, fmt.Errorf("yt-dlp 输出不是有效 JSON: %w", err)
			}
		} else {
			var single map[string]any
			if err := json.Unmarshal(trimmed, &single); err != nil {
				return nil, fmt.Errorf("yt-dlp 输出不是有效 JSON: %w", err)
			}
			entries = []map[string]any{single}
		}
	}
	var items []ResolvedItem
	collectYTDLPEntries(entries, &items, 0)
	if len(items) == 0 {
		return nil, errors.New("yt-dlp 解析结果中没有可用的 http(s) 直链或媒体流地址")
	}
	return items, nil
}

func collectYTDLPEntries(entries []map[string]any, out *[]ResolvedItem, depth int) {
	if depth > 5 {
		return
	}
	for _, e := range entries {
		if len(*out) >= resolverMaxItems {
			return
		}
		// flat playlist：_type=playlist/url 条目里嵌套 entries 时递归展开
		if rawSubs, ok := e["entries"].([]any); ok && len(rawSubs) > 0 {
			var subs []map[string]any
			for _, s := range rawSubs {
				if m, ok := s.(map[string]any); ok {
					subs = append(subs, m)
				}
			}
			if len(subs) > 0 {
				collectYTDLPEntries(subs, out, depth+1)
			}
			continue
		}
		item, ok := ytdlpEntryToItem(e)
		if ok {
			*out = append(*out, item)
		}
	}
}

func ytdlpEntryToItem(e map[string]any) (ResolvedItem, bool) {
	getStr := func(k string) string {
		if s, ok := e[k].(string); ok {
			return strings.TrimSpace(s)
		}
		return ""
	}
	webpageURL := getStr("webpage_url")
	uStr := ""
	// 1) requested_downloads 中选好的直链
	if rd, ok := e["requested_downloads"].([]any); ok {
		for _, r := range rd {
			if m, ok := r.(map[string]any); ok {
				if s, ok := m["url"].(string); ok && strings.TrimSpace(s) != "" {
					uStr = strings.TrimSpace(s)
					break
				}
			}
		}
	}
	// 2) 顶层 url（若本身就是 webpage_url 且没有明确媒体扩展名，继续从 formats 里挑）
	if uStr == "" {
		if cand := getStr("url"); cand != "" && !(webpageURL != "" && cand == webpageURL && isWebPageLike(cand)) {
			uStr = cand
		}
	}
	// 3) formats 里最后一个带直链的格式（yt-dlp 一般已按画质排序，末尾最优）
	if uStr == "" || (uStr == webpageURL && isWebPageLike(uStr)) {
		if fmts, ok := e["formats"].([]any); ok {
			for i := len(fmts) - 1; i >= 0; i-- {
				m, ok := fmts[i].(map[string]any)
				if !ok {
					continue
				}
				fu, _ := m["url"].(string)
				fu = strings.TrimSpace(fu)
				if fu == "" || fu == webpageURL {
					continue
				}
				if isWebPageLike(fu) {
					continue
				}
				uStr = fu
				break
			}
		}
	}
	if uStr == "" || (uStr == webpageURL && isWebPageLike(uStr)) {
		// 若是直接给 m3u8/mpd 媒体的条目，url 本身带媒体扩展名时允许返回
		if cand := getStr("url"); cand != "" && !isWebPageLike(cand) {
			uStr = cand
		} else {
			uStr = ""
		}
	}
	if validateResolvedURL(uStr) != nil || isWebPageOnlyEntry(uStr, getStr("ext")) {
		return ResolvedItem{}, false
	}
	u := mustParseURL(uStr)
	_ = u

	name := getStr("title")
	if fn, ok := e["filename"].(string); ok && strings.TrimSpace(fn) != "" && name == "" {
		name = strings.TrimSpace(fn)
	}
	if rd, ok := e["requested_downloads"].([]any); ok && name == "" {
		for _, r := range rd {
			if m, ok := r.(map[string]any); ok {
				if fn, ok := m["filename"].(string); ok && fn != "" {
					name = strings.TrimSpace(fn)
					break
				}
			}
		}
	}
	ext := strings.TrimPrefix(strings.ToLower(getStr("ext")), ".")
	if name != "" && ext != "" && ext != "unknown" {
		low := strings.ToLower(name)
		if !strings.HasSuffix(low, "."+ext) && filepath.Ext(name) == "" {
			name += "." + ext
		}
	}
	name = sanitizeName(name)

	headers := map[string]string{}
	if hm, ok := e["http_headers"].(map[string]any); ok {
		for k, v := range hm {
			if s, ok := v.(string); ok {
				headers[k] = s
			}
		}
	}
	item := ResolvedItem{
		URL:     uStr,
		Name:    name,
		Headers: sanitizeHeaderMap(headers),
	}
	return item, true
}

func mustParseURL(s string) *url.URL {
	u, _ := url.Parse(s)
	return u
}

func isWebPageLike(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return true
	}
	ext := strings.ToLower(path.Ext(u.Path))
	switch ext {
	case ".m3u8", ".mpd", ".mp4", ".mkv", ".webm", ".flv", ".mp3", ".m4a", ".aac", ".ts", ".mov", ".zip", ".bin":
		return false
	}
	// 视频页常见路径
	return looksLikeSharePage(raw)
}

func isWebPageOnlyEntry(raw, ext string) bool {
	switch strings.ToLower(ext) {
	case "m3u8", "mpd", "mp4", "m4a", "webm", "mp3", "mkv":
		return false
	}
	return false
}

// ---- JS / Command JSON 解析 ----

// resolveWithJS 运行 JS 解析脚本。默认优先用内置 goja 沙箱（不依赖外部 Node.js），
// 沙箱无法支持的脚本（用到 require/fetch/setTimeout 等 Node API）在 node 可用时回退到外部 node；
// node 也不可用时返回 ErrNeedNode（错误文本以 NEED_NODE: 开头），由上层提示用户下载 Node.js 环境。
func resolveWithJS(ctx context.Context, rawURL string, opts Options) ([]ResolvedItem, error) {
	script := strings.TrimSpace(opts.ResolverScript)
	if script == "" {
		return nil, errors.New("resolver 为 js 但未指定 ResolverScript（JS 解析脚本路径）")
	}
	absScript, err := filepath.Abs(script)
	if err != nil {
		return nil, fmt.Errorf("解析脚本路径失败: %w", err)
	}
	if st, serr := os.Stat(absScript); serr != nil || st.IsDir() {
		return nil, fmt.Errorf("JS 解析脚本不存在或不可读：%s", absScript)
	}
	mode := strings.ToLower(strings.TrimSpace(opts.JSRuntime))
	switch mode {
	case "goja":
		out, gerr := runJSResolverGoja(ctx, rawURL, absScript, opts)
		if gerr != nil {
			if errors.Is(gerr, errJSSandboxUnsupported) {
				return nil, fmt.Errorf("%w: 内置 goja 沙箱不支持该脚本使用的 Node API（%v）；请改用 jsRuntime=node，或让脚本只用 console.log / process.argv / process.env.TTS_RESOLVER_URL", ErrNeedNode, gerr)
			}
			return nil, gerr
		}
		return parseResolverJSON(out)
	case "node":
		out, nerr := runJSResolverNode(ctx, rawURL, absScript, opts)
		if nerr != nil {
			if errors.Is(nerr, errNodeNotInstalled) {
				return nil, fmt.Errorf("%w: %v", ErrNeedNode, nerr)
			}
			return nil, nerr
		}
		return parseResolverJSON(out)
	case "": // 默认：只用内置 goja 沙箱（脚本不能自己触发回退到完整 Node，避免沙箱逃逸）
		out, gerr := runJSResolverGoja(ctx, rawURL, absScript, opts)
		if gerr != nil {
			if errors.Is(gerr, errJSSandboxUnsupported) {
				return nil, fmt.Errorf("%w: 内置 goja 沙箱不支持该脚本使用的 Node API（%v）；如需完整 Node 兼容请显式设置 jsRuntime=node（或 auto，允许沙箱不支持时回退外部 node）", ErrNeedNode, gerr)
			}
			return nil, gerr
		}
		return parseResolverJSON(out)
	case "auto": // 显式选择：goja 优先，脚本用到 Node API 时回退外部 node
		out, gerr := runJSResolverGoja(ctx, rawURL, absScript, opts)
		if gerr == nil {
			return parseResolverJSON(out)
		}
		if !errors.Is(gerr, errJSSandboxUnsupported) {
			return nil, gerr
		}
		// 沙箱不支持：尝试外部 node（如果装了）
		out2, nerr := runJSResolverNode(ctx, rawURL, absScript, opts)
		if nerr == nil {
			return parseResolverJSON(out2)
		}
		if errors.Is(nerr, errNodeNotInstalled) {
			return nil, fmt.Errorf("%w: 该脚本使用了内置 goja 沙箱不支持的 Node API（%v），且未找到 Node.js 环境；请安装 Node.js 或下载 Node.js 环境后重试（也可改用 jsRuntime=goja 的沙箱脚本）", ErrNeedNode, gerr)
		}
		return nil, nerr
	default:
		return nil, fmt.Errorf("jsRuntime 取值不合法：%q（可选 auto / goja / node）", opts.JSRuntime)
	}
}

// errNodeNotInstalled 表示需要外部 node 但当前环境没有。
var errNodeNotInstalled = errors.New("未找到 node 可执行文件（请先安装 Node.js）")

// runJSResolverNode 用外部 node 运行 JS 解析脚本（兼容完整 Node API）。
// 约定：node <script.js> <url>，同时通过环境变量 TTS_RESOLVER_URL 传入 URL。
func runJSResolverNode(ctx context.Context, rawURL string, absScript string, opts Options) ([]byte, error) {
	nodeBin := strings.TrimSpace(opts.NodePath)
	if nodeBin == "" {
		found, err := exec.LookPath("node")
		if err != nil {
			return nil, errNodeNotInstalled
		}
		nodeBin = found
	} else {
		if st, err := os.Stat(nodeBin); err != nil || st.IsDir() {
			return nil, fmt.Errorf("%w：配置的 nodePath 不可用：%s", errNodeNotInstalled, nodeBin)
		}
	}
	args := []string{absScript, rawURL}
	args = append(args, opts.ResolverArgs...)
	return runResolverCommand(ctx, nodeBin, args, []string{"TTS_RESOLVER_URL=" + rawURL}, resolverTimeout(opts))
}

func resolveWithCommand(ctx context.Context, rawURL string, opts Options) ([]ResolvedItem, error) {
	fields := strings.Fields(opts.ResolverCommand)
	if len(fields) == 0 {
		return nil, errors.New("resolver 为 command 但未指定 ResolverCommand")
	}
	// 支持 "env KEY=VAL ... <bin> [args...]" 前缀（纯 exec 参数解析，绝不走 sh -c）
	var extraEnv []string
	for len(fields) > 0 && fields[0] == "env" {
		fields = fields[1:]
		for len(fields) > 0 && strings.Contains(fields[0], "=") {
			kv := strings.SplitN(fields[0], "=", 2)
			if validHeaderName(kv[0]) {
				extraEnv = append(extraEnv, fields[0])
			}
			fields = fields[1:]
		}
	}
	if len(fields) == 0 {
		return nil, errors.New("ResolverCommand 缺少可执行文件")
	}
	bin := fields[0]
	// 禁止用户传入 sh -c 之类的 shell 包装（本函数本身也不调用 shell）
	if isShellBinary(bin) {
		return nil, fmt.Errorf("ResolverCommand 不允许直接调用 shell（%s），请指定可执行文件或脚本路径", bin)
	}
	args := append([]string{}, fields[1:]...)
	args = append(args, opts.ResolverArgs...)
	args = append(args, rawURL) // URL 作为最后一个参数传入
	extraEnv = append(extraEnv, "TTS_RESOLVER_URL="+rawURL)
	out, err := runResolverCommand(ctx, bin, args, extraEnv, resolverTimeout(opts))
	if err != nil {
		return nil, err
	}
	return parseResolverJSON(out)
}

func isShellBinary(bin string) bool {
	base := strings.ToLower(filepath.Base(bin))
	switch base {
	case "sh", "bash", "dash", "zsh", "ash", "ksh", "fish", "sh.exe", "cmd", "cmd.exe", "powershell", "powershell.exe", "pwsh":
		return true
	}
	return false
}

// parseResolverJSON 解析 JS/Command 解析器输出的 JSON：
// 支持单个对象 {"url":...}、播放列表对象 {"title":...,"entries":[...]}、或直接数组 [{"url":...}]。
func parseResolverJSON(out []byte) ([]ResolvedItem, error) {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return nil, errors.New("解析器输出为空（期望 JSON 对象或数组）")
	}
	var rawItems []map[string]any
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &rawItems); err != nil {
			return nil, fmt.Errorf("解析器输出不是有效 JSON 数组: %w", err)
		}
	} else {
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil, fmt.Errorf("解析器输出不是有效 JSON 对象: %w", err)
		}
		rawItems = []map[string]any{obj}
	}
	var items []ResolvedItem
	var rejected int
	var collect func(list []map[string]any, depth int)
	collect = func(list []map[string]any, depth int) {
		if depth > 5 {
			return
		}
		for _, m := range list {
			if len(items) >= resolverMaxItems {
				return
			}
			if subs, ok := m["entries"].([]any); ok {
				var subMaps []map[string]any
				for _, s := range subs {
					if sm, ok := s.(map[string]any); ok {
						subMaps = append(subMaps, sm)
					}
				}
				if len(subMaps) > 0 {
					collect(subMaps, depth+1)
					continue
				}
			}
			rawU, _ := m["url"].(string)
			if validateResolvedURL(rawU) != nil {
				if strings.TrimSpace(rawU) != "" {
					rejected++
				}
				continue
			}
			it := ResolvedItem{URL: strings.TrimSpace(rawU)}
			if name, ok := m["name"].(string); ok {
				it.Name = sanitizeName(name)
			}
			if it.Name == "" {
				if t, ok := m["title"].(string); ok {
					it.Name = sanitizeName(t)
				}
			}
			if hm, ok := m["headers"].(map[string]any); ok {
				hdrs := map[string]string{}
				for k, v := range hm {
					if s, ok := v.(string); ok {
						hdrs[k] = s
					}
				}
				it.Headers = sanitizeHeaderMap(hdrs)
			}
			if ms, ok := m["mirrors"].([]any); ok {
				for _, mv := range ms {
					if s, ok := mv.(string); ok && validateResolvedURL(s) == nil {
						it.Mirrors = append(it.Mirrors, strings.TrimSpace(s))
					}
				}
			}
			items = append(items, it)
		}
	}
	collect(rawItems, 0)
	if len(items) == 0 {
		if rejected > 0 {
			return nil, fmt.Errorf("解析器输出没有合法条目：已拒绝 %d 个非 http/https/ftp/ftps/sftp 协议的 URL（拒绝本地文件或危险协议）", rejected)
		}
		return nil, errors.New("解析器输出中没有有效的下载条目")
	}
	return items, nil
}

// ResolveOnly 只执行解析并返回解析出的条目列表，不创建下载任务。
func (e *Engine) ResolveOnly(ctx context.Context, rawURL string, opts Options) ([]ResolvedItem, error) {
	mode := strings.ToLower(strings.TrimSpace(opts.Resolver))
	explicitResolver := mode == "ytdlp" || mode == "js" || mode == "command"

	// 扩展解析器（resolver: "ext:<name>"）与扩展协议 scheme（生态注册通道）
	if mode == "ext" || strings.HasPrefix(mode, "ext:") {
		return resolveViaExtension(ctx, rawURL, opts, strings.TrimSpace(strings.TrimPrefix(mode, "ext:")))
	}
	if mode == "" || mode == "auto" {
		if items, handled, err := resolveViaExtensionScheme(ctx, rawURL, opts); handled {
			return items, err
		}
	}

	// 递归 / 目录树：与 ExpandAdd 用同一套展开规则，保证「只解析」与「解析并下载」结果一致。
	// （显式指定 resolver 时仍走解析器，保持与 ExpandAdd 的优先级一致。）
	if !explicitResolver {
		if items, handled, err := resolveRecursiveOnly(ctx, rawURL, opts, e); handled {
			return items, err
		}
	}

	needed, _ := shouldAutoResolve(rawURL, opts)
	if !needed {
		return nil, nil
	}
	var items []ResolvedItem
	var err error
	switch mode {
	case "ytdlp":
		items, err = resolveYTDLPDirect(ctx, rawURL, opts, false)
	case "js":
		items, err = resolveWithJS(ctx, rawURL, opts)
	case "command":
		items, err = resolveWithCommand(ctx, rawURL, opts)
	default: // auto / 空
		items, err = resolveYTDLPDirect(ctx, rawURL, opts, true)
		if errors.Is(err, errYTDLPNotInstalled) {
			// 用户显式要求按播放列表/网盘解析却没装 yt-dlp：直接报错，
			// 不能静默回退成「下载页面 HTML」让用户以为下到了视频。
			if opts.Playlist || opts.Netdisk {
				return nil, errors.New("需要 yt-dlp 才能解析播放列表/网盘链接：请安装 yt-dlp（或配置 resolverPath），或改用 resolver=js/command 自定义解析")
			}
			// 自动识别到分享页但未装 yt-dlp：静默回退为不解析，由调用方直接 Add 原 URL
			return nil, nil
		}
	}
	if err != nil {
		return nil, err
	}
	// 二次统一过滤 scheme 白名单（防御纵深）
	out := items[:0]
	for _, it := range items {
		if validateResolvedURL(it.URL) == nil {
			out = append(out, it)
		}
	}
	if len(out) == 0 && len(items) > 0 {
		return nil, errors.New("解析结果全部为不允许的 URL 协议（仅允许 http/https/ftp/ftps/sftp）")
	}
	return out, nil
}

// AddResolved 先按 opts.Resolver 解析 rawURL，再把解析出的每个条目作为独立子任务下载。
// 未命中解析规则（或 Resolver == "none"）时直接 Add 原 URL。
func (e *Engine) AddResolved(ctx context.Context, rawURL string, opts Options) ([]*Task, error) {
	opts = e.applyDefaultOptions(opts)
	items, err := e.ResolveOnly(ctx, rawURL, opts)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		o := opts
		o.Resolver = "none"
		// 标记分享页：若最终探测结果是 HTML，下载时明确报错而不是把网页当文件下
		if looksLikeSharePage(rawURL) {
			o.sharePageHint = true
		}
		t, aerr := e.Add(rawURL, o)
		if aerr != nil {
			return nil, aerr
		}
		return []*Task{t}, nil
	}
	tasks := make([]*Task, 0, len(items))
	for i, item := range items {
		if err := validateResolvedURL(item.URL); err != nil {
			continue
		}
		o := opts
		o.Resolver = "none" // 防止子任务二次进入解析器
		o.Recursive = false
		o.RelDir = ""
		// 合并请求头（条目级覆盖同名键）
		merged := make(map[string]string, len(opts.Headers)+len(item.Headers))
		for k, v := range opts.Headers {
			merged[k] = v
		}
		for k, v := range item.Headers {
			merged[k] = v
		}
		o.Headers = sanitizeHeaderMap(merged)
		// 名称：单条且用户显式指定 opts.Name 时优先；多条时始终用各条目名或 URL 推断名，避免重名冲突
		if len(items) == 1 && strings.TrimSpace(opts.Name) != "" {
			o.Name = sanitizeName(opts.Name)
		} else if item.Name != "" {
			o.Name = sanitizeName(item.Name)
		} else {
			o.Name = nameFromURL(item.URL)
		}
		// 合并镜像（仅保留合法协议 URL）；解析出的链接若本身是 GitHub 下载地址，也套用镜像前缀
		mirrors := append([]string{}, opts.Mirrors...)
		mirrors = append(mirrors, githubMirrorsForURL(item.URL, opts)...)
		for _, m := range item.Mirrors {
			if validateResolvedURL(m) == nil {
				mirrors = append(mirrors, m)
			}
		}
		o.Mirrors = dedupeResolverStrings(mirrors)
		_ = i
		t, aerr := e.Add(item.URL, o)
		if aerr != nil {
			return tasks, aerr
		}
		tasks = append(tasks, t)
	}
	return tasks, nil
}

func dedupeResolverStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

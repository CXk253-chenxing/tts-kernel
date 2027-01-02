package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const userAgent = "tts-kernel/0.1 (+https://github.com/CXk253-chenxing/dsh-chunk-download)"

var httpClient = &http.Client{
	Transport: &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   64,
		MaxConnsPerHost:       0,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		// 默认 4KiB 读缓冲会让每个 256KiB 的 body.Read 触发几十次 read 系统调用；
		// 与分片读缓冲对齐后一次 read 基本能填满，回环/高带宽链路减少 syscall 开销。
		// 每连接多占 256KiB（默认 16 连接约 4MiB）。
		ReadBufferSize: 256 * 1024,
	},
}

const (
	stealThresholdSeconds = 3.0
	stealMinChunk         = int64(512 << 10)
	stealMinElapsed       = 2 * time.Second
)

// http2ProbeMinSize：小于该大小的文件跳过 H1/H2 小样本测速。测速本身要发两次额外请求
// （各一次 TLS 握手 + 样本字节），对小文件来说占比很高；而单连接冷启动样本也无法预测
// 多连接并发下载时的协议表现。大文件才值得测速。测试可临时调小。
var http2ProbeMinSize = int64(32 << 20)

// http2ProbeTTL：同一 host 的测速结论缓存时长（批量/顺序下载同一站点时不再重复测速）。
const http2ProbeTTL = 30 * time.Minute

// h2Pref 是某个 host 的 H1/H2 测速结论。
type h2Pref struct {
	useH2 bool
	at    time.Time
}

// DefaultOverseasHosts 是 AutoProxy 模式下默认走代理的境外常见域名后缀。
var DefaultOverseasHosts = []string{
	"github.com", "githubusercontent.com", "githubassets.com", "ghproxy.com",
	"google.com", "googleapis.com", "gstatic.com", "googlevideo.com", "youtube.com",
	"npmjs.org", "npmjs.com", "yarnpkg.com", "pypi.org", "pythonhosted.org",
	"crates.io", "rustup.rs", "docker.io", "docker.com",
	"golang.org", "proxy.golang.org", "sum.golang.org", "goproxy.io",
	"cloudflare.com", "cdnjs.cloudflare.com", "jsdelivr.net", "unpkg.com",
	"huggingface.co", "cdn-lfs.huggingface.co", "openai.com", "anthropic.com",
	"sourceforge.net", "gitlab.com", "bitbucket.org", "stackoverflow.com",
	"wikipedia.org", "telegram.org", "discord.com", "mega.nz",
}

func hostMatchesAny(host string, suffixes []string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	for _, s := range suffixes {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			continue
		}
		if h == s || strings.HasSuffix(h, "."+s) {
			return true
		}
	}
	return false
}

// clientFor 为任务构造 HTTP 客户端（支持代理、SSRF 防护）；无代理时也会克隆 transport 并挂安全拨号/重定向检查。
// AutoProxy=true 时：境外域名走代理、境内/其它直连（按 Config.OverseasHosts，未配置用默认列表）。
func (e *Engine) clientFor(opts Options) *http.Client {
	// HTTPMode: "h2" 强制 HTTP/2，"h3" 优先 HTTP/3（失败回退 h1/h2），其它（h1 / 空 / auto）走 HTTP/1.1。
	// 空/auto 时 download() 会先做一次 H1/H2 小样本测速再决定（见 pickHTTP2）；auto 不包含 h3。
	mode := strings.ToLower(strings.TrimSpace(opts.HTTPMode))
	useH2 := opts.HTTP2
	switch mode {
	case "h2":
		useH2 = true
	case "h1", "auto":
		useH2 = false
	}
	// HTTP/3 仅显式 h3 且未配置代理时启用：quic-go 的 http3.Transport 不支持 HTTP 代理，
	// 配了代理（含 autoProxy）就整体走 h1/h2，避免请求绕过代理直连 QUIC。
	useH3 := mode == "h3" && opts.Proxy == ""
	h3Count := h3ConnectionCount(opts)
	h3Tune := h3TuningFromOptions(opts)
	h3TLS, h3TLSErr := buildTLSConfig(h3TLSConfig, opts)
	if h3TLSErr != nil {
		// Add() 已校验过 TLS 文件；这里兜底回退默认配置，不让 clientFor 返回 nil。
		h3TLS = nil
	}
	if useH3 && h3TLS != nil {
		// h3 需要 TLS 1.3；在任务级 TLS 配置上补 MinVersion（保留 CA/客户端证书/insecure）。
		c := h3TLS.Clone()
		if c.MinVersion < tls.VersionTLS13 {
			c.MinVersion = tls.VersionTLS13
		}
		if c.ClientSessionCache == nil {
			c.ClientSessionCache = tls.NewLRUClientSessionCache(64)
		}
		h3Tune.tlsConfig = c
	}
	allowPrivate := allowPrivateNetwork(e, opts)
	// 回环源任务允许回环（及其子请求/重定向回到回环），公网源任务重定向/子请求到回环仍会被 SSRF 拦截。
	allowLoopback := allowPrivate || originLoopback(opts.originHost)
	// 跨任务复用 Transport/Client：批量/顺序小文件不再每个任务都新建连接池和 TLS 会话，
	// 可复用已有连接与 TLS session ticket。缓存键覆盖所有影响安全策略/路由的选项。
	cacheKey := fmt.Sprintf("h2=%v|h3=%v|h3n=%d|h3cc=%s|h3sw=%d|h3cw=%d|priv=%v|loop=%v|proxy=%s|auto=%v|tls=%s|tlsCert=%s|tlsInsecure=%v|netrc=%v|netrcFile=%s|digest=%v|ntlm=%v",
		useH2, useH3, h3Count, h3Tune.congestion, h3Tune.maxStreamWindow, h3Tune.maxConnWindow,
		allowPrivate, allowLoopback, opts.Proxy, opts.AutoProxy,
		opts.TLSCAFile, opts.TLSClientCert, opts.TLSInsecureSkipVerify, opts.Netrc, opts.NetrcFile, opts.DigestAuth, opts.NTLMAuth)
	if opts.AutoProxy {
		cacheKey += "|overseas=" + strings.Join(e.overseasHosts, ",")
	}
	e.clientMu.Lock()
	if e.clients != nil {
		if cached := e.clients[cacheKey]; cached != nil {
			e.clientMu.Unlock()
			return cached
		}
	}
	e.clientMu.Unlock()

	var base *http.Transport
	if useH2 {
		base = httpClient.Transport.(*http.Transport)
	} else {
		base = http1Transport
	}
	proxyHost := ""
	var proxyURL *url.URL
	if opts.Proxy != "" {
		if u, err := url.Parse(opts.Proxy); err == nil && u.Hostname() != "" {
			proxyURL = u
			proxyHost = strings.ToLower(u.Hostname())
		}
	}

	tr := base.Clone()
	if taskTLS, terr := buildTLSConfig(tr.TLSClientConfig, opts); terr == nil && taskTLS != nil {
		tr.TLSClientConfig = taskTLS
	}
	if proxyURL != nil {
		if opts.AutoProxy {
			hosts := e.overseasHosts
			if len(hosts) == 0 {
				hosts = DefaultOverseasHosts
			}
			tr.Proxy = func(req *http.Request) (*url.URL, error) {
				if req == nil || req.URL == nil {
					return nil, nil
				}
				host := strings.ToLower(req.URL.Hostname())
				if host == proxyHost || hostMatchesAny(host, []string{"localhost", "127.0.0.1"}) {
					return nil, nil
				}
				if hostMatchesAny(host, hosts) {
					return proxyURL, nil
				}
				return nil, nil
			}
		} else {
			tr.Proxy = http.ProxyURL(proxyURL)
		}
	}
	// SSRF 防护启用（allowPrivate=false）时才挂安全拨号与逐请求校验：关闭防护（默认）时
	// 不额外包一层 Proxy 钩子/DNS 预解析，避免每次请求（含重定向）都付出无谓的开销。
	if !allowPrivate {
		tr.DialContext = safeDialContext(allowPrivate, allowLoopback, proxyHost)
		// 代理目标在 Proxy 函数里做 SSRF 校验（DialContext 只能看到代理服务器地址）。
		checkProxyTarget := func(req *http.Request) error {
			if req == nil || req.URL == nil {
				return nil
			}
			return checkSSRFURL(req.Context(), req.URL, allowPrivate, allowLoopback)
		}
		if tr.Proxy != nil {
			origProxy := tr.Proxy
			tr.Proxy = func(req *http.Request) (*url.URL, error) {
				if err := checkProxyTarget(req); err != nil {
					return nil, err
				}
				return origProxy(req)
			}
		} else {
			// 即使没有代理也挂一个 Proxy 函数：用于在拨号前对每个请求（含重定向目标）做 SSRF 校验；
			// 真正拨号仍由 safeDialContext 检查解析后的 IP（防 DNS 重绑定）。
			tr.Proxy = func(req *http.Request) (*url.URL, error) {
				if err := checkProxyTarget(req); err != nil {
					return nil, err
				}
				return nil, nil
			}
		}
	}
	var rt http.RoundTripper = tr
	if useH3 {
		rt = newH3Pool(tr, allowPrivate, allowLoopback, h3Count, h3Tune)
	}
	rt = &decompressTransport{next: rt}
	var netrcEntries map[string]netrcEntry
	if opts.Netrc || opts.NetrcFile != "" {
		np := opts.NetrcFile
		if np == "" {
			np = defaultNetrcPath()
		}
		if entries, nerr := parseNetrc(np); nerr == nil && len(entries) > 0 {
			netrcEntries = entries
			// NTLM 模式下由 ntlmTransport 统一注入凭据（Negotiator 需要 BasicAuth 作为凭据载体），
			// 不能让 netrcTransport 在每次握手请求上抢着加 Basic 头。
			if !opts.NTLMAuth {
				rt = &netrcTransport{next: rt, entries: entries}
			}
		}
	}
	if opts.DigestAuth {
		rt = &digestTransport{next: rt, netrc: netrcEntries, enabled: true}
	}
	if opts.NTLMAuth {
		rt = &ntlmTransport{next: rt, entries: netrcEntries}
	}
	client := withRedirectPolicy(&http.Client{Transport: rt})
	e.clientMu.Lock()
	if e.clients == nil {
		e.clients = map[string]*http.Client{}
	}
	if existing := e.clients[cacheKey]; existing != nil {
		e.clientMu.Unlock()
		return existing
	}
	e.clients[cacheKey] = client
	e.clientMu.Unlock()
	return client
}

// IsSensitiveHeader 供外部接口（MCP 等）判断/脱敏请求头名。
func IsSensitiveHeader(name string) bool { return sensitiveHeader(strings.ToLower(name)) }

// sensitiveHeader 返回该请求头是否属于「不应发给第三方主机」的敏感头。
func sensitiveHeader(lk string) bool {
	// 统一规则：头名里出现凭据类关键词就视为敏感（覆盖各厂商自定义头，不依赖固定清单）
	for _, kw := range []string{
		"auth", "token", "secret", "password", "passwd", "cookie", "session",
		"credential", "signature", "api-key", "apikey", "private-key", "x-ssh-key",
		"referer",
	} {
		if strings.Contains(lk, kw) {
			return true
		}
	}
	// 常见「key」类头（x-api-key / x-goog-api-key / x-functions-key / ocp-apim-subscription-key 等）
	if strings.HasSuffix(lk, "-key") || lk == "key" {
		return true
	}
	// 云厂商签名/凭据前缀（x-goog-* / x-amz-*）
	if strings.HasPrefix(lk, "x-goog-") || strings.HasPrefix(lk, "x-amz-") {
		return true
	}
	return false
}

// applyHeaders 把任务级请求头/UA 应用到请求上；Range / If-Range / Accept-Encoding 由内核控制。
// 子请求（HLS 分片/密钥、DASH 分片、Metalink 镜像等）指向与任务主 URL 不同的 host 时，
// 不发送敏感头（Cookie/Authorization/Proxy-Authorization/X-SSH-Key 等），避免凭据外泄。
func applyHeaders(req *http.Request, opts Options) {
	ua := opts.UserAgent
	if ua == "" {
		ua = userAgent
	}
	req.Header.Set("User-Agent", ua)
	sameHost := opts.originHost == "" || req.URL == nil || strings.EqualFold(req.URL.Host, opts.originHost)
	// https → http 降级：即使是同 host，也不应把凭据发到明文连接上
	downgrade := opts.originScheme == "https" && req.URL != nil && strings.EqualFold(req.URL.Scheme, "http")
	for k, v := range opts.Headers {
		lk := strings.ToLower(k)
		if lk == "range" || lk == "if-range" || lk == "accept-encoding" {
			continue
		}
		if (!sameHost || downgrade) && sensitiveHeader(lk) {
			continue
		}
		req.Header.Set(k, v)
	}
}

// withRedirectPolicy 给 HTTP 客户端加统一重定向策略：最多 10 跳；跨 host 重定向时剥离敏感头。
func withRedirectPolicy(c *http.Client) *http.Client {
	clone := *c
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		if len(via) > 0 {
			crossHost := !strings.EqualFold(req.URL.Host, via[0].URL.Host)
			// https → http 降级（即使同 host）也剥离敏感头，避免凭据走明文
			downgrade := strings.EqualFold(via[0].URL.Scheme, "https") && strings.EqualFold(req.URL.Scheme, "http")
			if crossHost || downgrade {
				// 剥离所有敏感头（不依赖固定清单，避免新增凭据头漏网）
				for k := range req.Header {
					if sensitiveHeader(strings.ToLower(k)) {
						req.Header.Del(k)
					}
				}
			}
		}
		return nil
	}
	return &clone
}

// http1Transport 与默认 transport 相同，但禁用 HTTP/2（用于对照/兼容某些 CDN）。
var http1Transport = func() *http.Transport {
	tr := httpClient.Transport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	} else {
		tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	}
	tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
	return tr
}()

type probeInfo struct {
	Total           int64
	FinalURL        string // 跟随重定向后的最终 URL（用于判断重定向后的协议是否为 HTTPS）
	HTTPProto       string // 探测响应实际使用的协议："h1"/"h2"/"h3"
	SupportsRange   bool
	ETag            string
	LastModified    string
	FileName        string
	ContentType     string
	ContentEncoding string
	IsHTML          bool
}

type httpStatusError struct {
	status     int
	retryAfter time.Duration
	msg        string
}

func (e *httpStatusError) Error() string {
	if e.msg != "" {
		return e.msg
	}
	return fmt.Sprintf("http status %d", e.status)
}

func retryable(format string, args ...any) error {
	return &retryableError{fmt.Errorf(format, args...)}
}

type retryableError struct{ err error }

func (e *retryableError) Error() string { return e.err.Error() }
func (e *retryableError) Unwrap() error { return e.err }

func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	var re *retryableError
	if errors.As(err, &re) {
		return true
	}
	var se *httpStatusError
	if errors.As(err, &se) {
		return se.status == 408 || se.status == 429 || se.status >= 500
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	// 网络类错误默认重试；context 取消不重试
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

func retryAfterOf(err error) time.Duration {
	var se *httpStatusError
	if errors.As(err, &se) {
		return se.retryAfter
	}
	return 0
}

func backoff(attempt int) time.Duration {
	d := 300 * time.Millisecond << attempt
	if d > 8*time.Second {
		d = 8 * time.Second
	}
	return d
}

// ---- probe ----

func (e *Engine) probe(ctx context.Context, rawURL string, opts Options, client *http.Client) (*probeInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("Accept-Encoding", "identity")
	applyHeaders(req, opts)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	info := &probeInfo{
		ETag:            resp.Header.Get("ETag"),
		FinalURL:        "",
		LastModified:    resp.Header.Get("Last-Modified"),
		FileName:        filenameFromDisposition(resp.Header.Get("Content-Disposition")),
		ContentType:     strings.TrimSpace(resp.Header.Get("Content-Type")),
		ContentEncoding: strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))),
	}
	if resp.Request != nil && resp.Request.URL != nil {
		info.FinalURL = resp.Request.URL.String()
	}
	switch resp.ProtoMajor {
	case 3:
		info.HTTPProto = "h3"
	case 2:
		info.HTTPProto = "h2"
	default:
		info.HTTPProto = "h1"
	}
	switch {
	case resp.StatusCode == http.StatusPartialContent:
		_, _, total, perr := ParseContentRange(resp.Header.Get("Content-Range"))
		if perr != nil {
			return nil, perr
		}
		info.SupportsRange = true
		info.Total = total
		if isCompressedEncoding(info.ContentEncoding) {
			// Range 与任意传输压缩（gzip/br/zstd）同时出现时无法按段解压：强制走单流，整体解压
			info.SupportsRange = false
		}
	case resp.StatusCode == http.StatusOK:
		info.SupportsRange = false
		info.Total = resp.ContentLength
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		// 可能是空文件，走单流
		info.SupportsRange = false
		info.Total = 0
	default:
		return nil, &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
		// 读少量前缀用于 HTML 判定（不会读完大文件；后续会关闭 body）
		prefix, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		prefix = decodeHTMLPrefix(prefix, info.ContentEncoding)
		info.IsHTML = isHTMLResponse(info.ContentType, prefix)
		if !info.IsHTML && isHTMLContentType(info.ContentType) {
			// Range 只拿到 1 字节（如 206 bytes 0-0）时无法嗅探 HTML 结构：再发一个无 Range 的请求读前 512 字节，
			// 避免“Content-Type: text/html 且支持 Range 的分享页”绕过检测；被标成 text/html 的普通文件（如 .txt）仍不误伤。
			if p2, enc2, ok := e.sniffHTMLPrefix(ctx, rawURL, opts, client); ok {
				info.IsHTML = isHTMLResponse(info.ContentType, decodeHTMLPrefix(p2, enc2))
			} else if resp.StatusCode == http.StatusPartialContent {
				// 二次嗅探失败且原始响应是 Range 206：按 Content-Type 信任（通常是 HTML 页面）
				info.IsHTML = true
			}
		}
	}
	return info, nil
}

// isHTMLContentType 判断 Content-Type 是否声明为 HTML。
func isHTMLContentType(contentType string) bool {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	return ct == "text/html" || ct == "application/xhtml+xml" || ct == "application/xhtml"
}

// sniffHTMLPrefix 无 Range 地 GET 一次，读前 512 字节用于判断 HTML（失败返回 ok=false）。
func (e *Engine) sniffHTMLPrefix(ctx context.Context, rawURL string, opts Options, client *http.Client) ([]byte, string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", false
	}
	req.Header.Set("Accept-Encoding", "identity")
	applyHeaders(req, opts)
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, "", false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 512))
	if err != nil {
		return nil, "", false
	}
	return data, strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))), true
}

func isHTMLResponse(contentType string, prefix []byte) bool {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	p := bytes.ToLower(bytes.TrimSpace(prefix))
	if len(p) > 512 {
		p = p[:512]
	}
	p = bytes.TrimPrefix(p, []byte{0xef, 0xbb, 0xbf})
	p = bytes.TrimSpace(p)
	// 先按内容特征判断：即使服务器把 HTML 标成 application/octet-stream 也能识别
	if bytes.HasPrefix(p, []byte("<!doctype html")) || bytes.HasPrefix(p, []byte("<html")) ||
		bytes.HasPrefix(p, []byte("<head")) || bytes.HasPrefix(p, []byte("<body")) ||
		bytes.HasPrefix(p, []byte("<title")) || bytes.HasPrefix(p, []byte("<meta")) ||
		bytes.Contains(p, []byte("<a ")) || bytes.Contains(p, []byte("<a>")) ||
		bytes.Contains(p, []byte("<div")) || bytes.Contains(p, []byte("<form")) {
		return true
	}
	// 没有可嗅探内容（例如 Range 只返回 1 字节）时退回看 Content-Type；
	// 有内容但不是 HTML 结构时，不因服务器错误的 Content-Type 误伤真实文件（如 .txt 被标成 text/html）。
	if len(p) == 0 {
		return isHTMLContentType(ct)
	}
	return false
}

// urlHasHTMLExtension 判断 URL 路径是否显式是网页文件。
func urlHasHTMLExtension(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".html", ".htm", ".xhtml", ".shtml":
		return true
	}
	return false
}

// checkHTMLResponse 防止把分享页/错误页 HTML 当作下载文件（除非明确允许或 URL 本身就是 .html）。
func (e *Engine) checkHTMLResponse(taskURL, primaryURL string, opts Options, info *probeInfo) error {
	if info == nil || !info.IsHTML || opts.AllowHTML || e.allowHTMLEnabled() || urlHasHTMLExtension(primaryURL) || urlHasHTMLExtension(taskURL) {
		return nil
	}
	if opts.sharePageHint || looksLikeSharePage(taskURL) || looksLikeSharePage(primaryURL) {
		return fmt.Errorf("这是分享页面返回的 HTML，不是可下载文件：需要 yt-dlp 或解析脚本才能解析直链（请安装 yt-dlp，或设置 resolver=js/command 并提供解析脚本）；已拒绝把网页当文件下载")
	}
	return fmt.Errorf("URL 返回 HTML 页面（Content-Type=%s）而不是文件；已拒绝把网页当文件下载（如确实需要下载网页，请使用 .html/.htm 链接或设置 allowHTML=true）", info.ContentType)
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// filenameFromDisposition 解析 Content-Disposition 的文件名：
//   - 支持 RFC 5987 的 filename*=charset'lang'percent-encoded（UTF-8 / ISO-8859-1 等）；
//   - 支持 filename="..." 中的 MIME encoded-word（=?UTF-8?B?...?= / =?UTF-8?Q?...?=）；
//   - 普通 filename="..." 原样取用并清洗。
func filenameFromDisposition(v string) string {
	if v == "" {
		return ""
	}
	parts := splitHeaderParams(v)
	// filename* 优先（RFC 5987/6266）
	for _, part := range parts {
		low := strings.ToLower(part)
		if !strings.HasPrefix(low, "filename*=") {
			continue
		}
		val := strings.TrimSpace(part[len("filename*="):])
		val = strings.Trim(val, `"`)
		if name := decodeRFC5987(val); name != "" {
			return sanitizeName(name)
		}
	}
	for _, part := range parts {
		low := strings.ToLower(part)
		if !strings.HasPrefix(low, "filename=") {
			continue
		}
		val := strings.TrimSpace(part[len("filename="):])
		val = strings.Trim(val, `"`)
		if strings.Contains(val, "=?") {
			val = decodeMIMEWord(val)
		}
		return sanitizeName(val)
	}
	return ""
}

// splitHeaderParams 按分号拆分 header 参数，忽略引号内的分号。
func splitHeaderParams(v string) []string {
	var out []string
	var b strings.Builder
	inQuote := false
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c == '"' {
			inQuote = !inQuote
			b.WriteByte(c)
			continue
		}
		if c == ';' && !inQuote {
			out = append(out, strings.TrimSpace(b.String()))
			b.Reset()
			continue
		}
		b.WriteByte(c)
	}
	if strings.TrimSpace(b.String()) != "" {
		out = append(out, strings.TrimSpace(b.String()))
	}
	return out
}

// decodeRFC5987 解析 charset'lang'percent-encoded 形式的文件名。
func decodeRFC5987(val string) string {
	val = strings.TrimSpace(val)
	charset := "utf-8"
	if i := strings.Index(val, "'"); i >= 0 {
		charset = strings.ToLower(strings.TrimSpace(val[:i]))
		rest := val[i+1:]
		if j := strings.Index(rest, "'"); j >= 0 {
			val = rest[j+1:]
		} else {
			val = rest
		}
	}
	decoded, err := url.PathUnescape(val)
	if err != nil {
		decoded = val
	}
	return decodeCharsetBytes([]byte(decoded), charset)
}

// decodeCharsetBytes 把按指定字符集编码的字节转成 UTF-8（只覆盖常见字符集，未知按 UTF-8）。
func decodeCharsetBytes(raw []byte, charset string) string {
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "", "utf-8", "utf8":
		return string(raw)
	case "iso-8859-1", "iso8859-1", "latin1", "latin-1":
		var b strings.Builder
		for _, c := range raw {
			b.WriteRune(rune(c))
		}
		return b.String()
	case "windows-1252", "cp1252":
		var b strings.Builder
		for _, c := range raw {
			b.WriteRune(cp1252Rune(c))
		}
		return b.String()
	case "us-ascii", "ascii":
		return string(raw)
	default:
		return string(raw)
	}
}

// cp1252Rune 处理 windows-1252 0x80-0x9F 与 latin1 的差异（其它字节等同 latin1）。
func cp1252Rune(c byte) rune {
	if c >= 0x80 && c <= 0x9F {
		table := [32]rune{
			0x20AC, 0x0081, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
			0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0x008D, 0x017D, 0x008F,
			0x0090, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
			0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0x009D, 0x017E, 0x0178,
		}
		return table[c-0x80]
	}
	return rune(c)
}

// decodeMIMEWord 解码 MIME encoded-word（=?UTF-8?B?...?= 等）。
func decodeMIMEWord(s string) string {
	dec := &mime.WordDecoder{
		CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
			raw, err := io.ReadAll(input)
			if err != nil {
				return nil, err
			}
			return strings.NewReader(decodeCharsetBytes(raw, charset)), nil
		},
	}
	if out, err := dec.DecodeHeader(s); err == nil {
		return out
	}
	return s
}

var windowsReservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// sanitizeName 把任意字符串清洗成跨平台安全的纯文件名：
//   - 去掉路径（/ 与 \ 都按分隔符处理）；
//   - 去掉控制字符与 Windows 非法字符 <>:"|?*（替换为 _）；
//   - 去掉末尾的点/空格（Windows 会归一化）；
//   - Windows 保留设备名（CON/PRN/AUX/NUL/COM1-9/LPT1-9）加前缀 _；
//   - 空、.、.. 返回 ""。
func sanitizeName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSpace(name)
	if name == "." || name == "/" || name == ".." || name == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`<>:"|?*`, r) {
			b.WriteRune('_')
			continue
		}
		b.WriteRune(r)
	}
	name = strings.TrimSpace(strings.TrimRight(b.String(), ". "))
	if name == "" || name == "." || name == ".." {
		return ""
	}
	// 单文件名上限（ext4/APFS/NTFS 均为 255 字节）：URL/解析器给出的超长名直接写盘会 ENAMETOOLONG，
	// 这里按 rune 截断主干并保留扩展名。
	name = capFileName(name)
	if name == "" || name == "." || name == ".." {
		return ""
	}
	base := strings.ToUpper(name)
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	if windowsReservedNames[base] {
		name = "_" + name
	}
	return name
}

// maxFileNameLen 是常见文件系统（ext4 / APFS / NTFS）的单文件名上限（字节）。
const maxFileNameLen = 255

// truncateRunes 把 s 截到最多 budget 字节（按 rune 边界，不切碎 UTF-8）。
func truncateRunes(s string, budget int) string {
	if budget < 0 {
		budget = 0
	}
	for len(s) > budget {
		_, size := utf8.DecodeLastRuneInString(s)
		if size <= 0 {
			size = 1
		}
		s = s[:len(s)-size]
	}
	return s
}

// capFileName 把文件名限制在 255 字节内：保留扩展名，按 rune 截断主干（不切碎 UTF-8）。
func capFileName(name string) string {
	if len(name) <= maxFileNameLen {
		return name
	}
	ext := filepath.Ext(name)
	if len(ext) > 32 {
		// 异常长的「扩展名」不保留，避免主干被挤没
		ext = ""
	}
	stem := strings.TrimSuffix(name, ext)
	budget := maxFileNameLen - len(ext)
	if budget < 1 {
		ext = ""
		budget = maxFileNameLen
	}
	stem = strings.TrimRight(truncateRunes(stem, budget), ". ")
	if stem == "" {
		return ""
	}
	return stem + ext
}

// uniqueNameWithSuffix 在 base 后面追加 " (n)" 形式的去重后缀，并保证结果不超过 255 字节：
// 先给后缀留出空间再截断主干（否则截断会把后缀挤掉，退化回同名）。
func uniqueNameWithSuffix(base string, n int) string {
	if n <= 0 {
		return capFileName(base)
	}
	suffix := fmt.Sprintf(" (%d)", n)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	budget := maxFileNameLen - len(ext) - len(suffix)
	if budget < 1 {
		// 扩展名 + 后缀就超限：放弃扩展名
		ext = ""
		stem = base
		budget = maxFileNameLen - len(suffix)
	}
	if budget < 1 {
		return ""
	}
	stem = strings.TrimRight(truncateRunes(stem, budget), ". ")
	if stem == "" {
		return ""
	}
	return stem + suffix + ext
}

// checkNoSymlink 拒绝通过符号链接写入（防止 part/final 指向 dir 之外）。
func checkNoSymlink(paths ...string) error {
	for _, p := range paths {
		if p == "" {
			continue
		}
		fi, err := os.Lstat(p)
		if err != nil {
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write through symlink: %s", p)
		}
	}
	return nil
}

func nameFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err == nil {
		if n := sanitizeName(filepath.Base(u.Path)); n != "" && n != "." && n != "/" {
			return n
		}
	}
	return "download.bin"
}

// ---- main download flow ----

func (e *Engine) download(ctx context.Context, ts *taskState) error {
	runStart := time.Now()
	probeStart := runStart
	probeDone := false
	markProbeDone := func() {
		if probeDone {
			return
		}
		probeDone = true
		ms := time.Since(probeStart).Milliseconds()
		ts.mu.Lock()
		ts.task.ProbeMs = ms
		ts.mu.Unlock()
	}
	ts.mu.Lock()
	t := ts.task
	opts := t.Options
	ts.task.ProbeMs = 0
	ts.task.DownloadMs = 0
	ts.task.AppliedHTTPMode = ""
	ts.mu.Unlock()
	// 写盘前再次按真实路径校验下载目录（防任务创建后目录被换成指向白名单外的符号链接）。
	if err := e.CheckAllowedDir(t.Dir); err != nil {
		return err
	}
	if u, err := url.Parse(t.URL); err == nil {
		opts.originHost = u.Host // 敏感头只发给任务主 URL 的 host
		opts.originScheme = strings.ToLower(u.Scheme)
		ts.mu.Lock()
		ts.task.Options.originHost = opts.originHost
		ts.task.Options.originScheme = opts.originScheme
		ts.mu.Unlock()
	}

	switch proto := DetectProtocol(t.URL); proto {
	case ProtocolFTP, ProtocolFTPS, ProtocolSFTP, ProtocolHLS, ProtocolDASH, ProtocolTorrent, ProtocolMagnet, ProtocolED2K:
		// 非 HTTP 协议没有 download() 的候选源探测/H1/H2 测速阶段（ProbeMs 记为 0）；
		// 其下载耗时直接按本次运行整体耗时记录（内部 Stat/playlist 探测通常仅几十毫秒）。
		probeDone = true
		var derr error
		switch proto {
		case ProtocolFTP, ProtocolFTPS:
			derr = e.downloadFTP(ctx, ts, opts)
		case ProtocolSFTP:
			derr = e.downloadSFTP(ctx, ts, opts)
		case ProtocolHLS:
			derr = e.downloadHLS(ctx, ts, opts)
		case ProtocolDASH:
			derr = e.downloadDASH(ctx, ts, opts)
		case ProtocolTorrent, ProtocolMagnet:
			derr = e.downloadTorrent(ctx, ts, opts)
		case ProtocolED2K:
			derr = e.downloadED2K(ctx, ts, opts)
		}
		if derr == nil {
			ts.mu.Lock()
			ts.task.DownloadMs = time.Since(runStart).Milliseconds()
			ts.mu.Unlock()
		}
		return derr
	}

	defer markProbeDone() // HTTP 探测若中途失败提前 return，也记录本次探测已花费的时间，不留旧值
	client, finishCookies, err := e.clientWithCookies(opts)
	if err != nil {
		return err
	}
	defer finishCookies()
	ts.mu.Lock()
	ts.client = client
	ts.mu.Unlock()
	proto := DetectProtocol(t.URL)
	ts.mu.Lock()
	ts.task.Protocol = string(proto)
	ts.mu.Unlock()
	// 主源与所有镜像并发探测：之前逐个 probe，20 个 Metalink 镜像 / 3 个 GitHub 加速
	// 候选会串行累加 RTT，下载迟迟不开始。这里并发探测（最多 8 个），再按延迟排序；
	// 主源仍优先，主源失败时按候选原顺序选第一个可用的。
	rawCandidates := make([]string, 0, len(opts.Mirrors)+len(e.mirrorPrefixes))
	rawCandidates = append(rawCandidates, opts.Mirrors...)
	if opts.AutoMirror {
		for _, prefix := range e.mirrorPrefixes {
			rawCandidates = append(rawCandidates, strings.TrimRight(prefix, "/")+"/"+t.URL)
		}
	}
	candidateURLs := make([]string, 0, len(rawCandidates)+1)
	candidateURLs = append(candidateURLs, t.URL)
	seen := map[string]bool{t.URL: true}
	for _, m := range rawCandidates {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		candidateURLs = append(candidateURLs, m)
	}
	type probeOutcome struct {
		url  string
		info *probeInfo
		err  error
		lat  time.Duration
	}
	outcomes := make([]probeOutcome, len(candidateURLs))
	sem := make(chan struct{}, 8)
	var probeWG sync.WaitGroup
	for i, u := range candidateURLs {
		probeWG.Add(1)
		go func(i int, u string) {
			defer probeWG.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				outcomes[i] = probeOutcome{url: u, err: ctx.Err()}
				return
			}
			defer func() { <-sem }()
			start := time.Now()
			var mi *probeInfo
			var merr error
			if i == 0 {
				// 主源走协议分派：不支持的协议（如 file://）保留原来的明确错误
				mi, merr = e.ProbeURL(ctx, u, opts, client)
			} else {
				mi, merr = e.probe(ctx, u, opts, client)
			}
			outcomes[i] = probeOutcome{url: u, info: mi, err: merr, lat: time.Since(start)}
		}(i, u)
	}
	probeWG.Wait()

	primaryURL := t.URL
	primaryIdx := 0
	var info *probeInfo
	if outcomes[0].err == nil {
		info = outcomes[0].info
	} else {
		// 主源不可用（例如 Metalink 里排第一的链接已失效）：按候选原顺序选第一个可用的
		for i := 1; i < len(outcomes); i++ {
			if outcomes[i].err == nil && outcomes[i].info != nil {
				primaryIdx = i
				primaryURL = outcomes[i].url
				info = outcomes[i].info
				break
			}
		}
		if info == nil {
			return outcomes[0].err
		}
	}

	// 多源镜像：只保留「支持 Range 且总长一致」的；按实测延迟排序，快的镜像优先
	type mirrorProbe struct {
		url string
		lat time.Duration
	}
	var validMirrors []mirrorProbe
	for i, o := range outcomes {
		if i == primaryIdx || o.err != nil || o.info == nil {
			continue
		}
		if !o.info.SupportsRange {
			continue
		}
		if info.Total > 0 && o.info.Total > 0 && o.info.Total != info.Total {
			continue
		}
		// 条带化时镜像一致性要求更严：两边都有 ETag 且不同，说明不是同一份内容
		// （缓存版本不同/被替换），绝不能参与条带化，否则拼出的文件会静默损坏。
		// 非条带化（故障切换）保持原有行为（只看 Total），避免不同 CDN 生成不同 ETag 时误剔除。
		if opts.StripeMirrors && info.ETag != "" && o.info.ETag != "" && info.ETag != o.info.ETag {
			continue
		}
		validMirrors = append(validMirrors, mirrorProbe{url: o.url, lat: o.lat})
	}
	sort.SliceStable(validMirrors, func(i, j int) bool { return validMirrors[i].lat < validMirrors[j].lat })
	mirrors := make([]string, 0, len(validMirrors))
	for _, v := range validMirrors {
		mirrors = append(mirrors, v.url)
	}
	// 分享页/错误页 HTML 不能当文件下（必须解析出直链或显式允许）
	if err := e.checkHTMLResponse(t.URL, primaryURL, opts, info); err != nil {
		return err
	}

	ts.mu.Lock()
	// 校验远端是否变化（恢复场景）
	resumed := len(ts.task.Segments) > 0 && ts.task.Total > 0
	if resumed {
		changed := false
		if info.Total > 0 && ts.task.Total > 0 && info.Total != ts.task.Total {
			changed = true
		}
		if ts.task.ETag != "" && info.ETag != "" && ts.task.ETag != info.ETag {
			changed = true
		}
		if ts.task.LastModified != "" && info.LastModified != "" && ts.task.LastModified != info.LastModified {
			changed = true
		}
		if changed {
			ts.task.Segments = nil
			ts.done = 0
			resumed = false
		}
	}
	if resumed {
		// .part 不存在或被截断：旧的分片进度不可信（例如取消时删掉了 .part 再重试），必须整体重下。
		partPath := filepath.Join(ts.task.Dir, ts.task.Name+".part")
		if fi, serr := os.Stat(partPath); serr != nil || !fi.Mode().IsRegular() || (ts.task.Total > 0 && fi.Size() < ts.task.Total) {
			ts.task.Segments = nil
			ts.done = 0
			resumed = false
		}
	}
	if ts.task.Name == "" {
		ts.task.Name = info.FileName
		if ts.task.Name == "" {
			ts.task.Name = nameFromURL(ts.task.URL)
		}
	}
	if !resumed {
		ts.task.Segments = nil
		ts.done = 0
		ts.task.Name = e.reserveName(ts)
	}
	ts.task.Total = info.Total
	ts.task.ETag = info.ETag
	ts.task.LastModified = info.LastModified
	ts.task.SupportsRange = info.SupportsRange
	ts.task.URL = primaryURL
	ts.task.Mirrors = mirrors
	if strings.EqualFold(strings.TrimSpace(opts.HTTPMode), "h3") && info.HTTPProto != "" {
		// h3 是“优先 QUIC、失败回退”：记录本次探测实际使用的协议（h3/h2/h1），
		// 便于通过 appliedHttpMode 看出是否真的走成了 HTTP/3。
		ts.task.AppliedHTTPMode = info.HTTPProto
	}
	if info.SupportsRange && info.Total > 0 && len(ts.task.Segments) == 0 {
		ts.task.Segments = PlanSegments(info.Total, opts.Connections, opts.MinSegmentSize)
	}
	finalPath := filepath.Join(ts.task.Dir, ts.task.Name)
	partPath := finalPath + ".part"
	if err := checkNoSymlink(partPath, finalPath); err != nil {
		ts.mu.Unlock()
		return err
	}
	ts.task.Status = StatusDownloading
	ts.mu.Unlock()

	// HTTP(S)：未显式指定协议时，用对端小样本测速在 HTTP/1.1 与 HTTP/2 之间自动选。
	// 不同 CDN 的限速策略差异极大（例如 Aliyun 对 H1 限到 ~100KB/s、npmmirror 对 H2 限速）。
	// 小文件冷缓存直接跳过测速（见 http2ProbeMinSize）；同一 host 的结论会缓存复用（http2ProbeTTL）。
	// 测速目标优先用跟随重定向后的最终 URL（http://302→https:// 时也能真正测到 HTTPS 上的 H1/H2）。
	probeURL := info.FinalURL
	if probeURL == "" {
		probeURL = ts.task.URL
	}
	if (proto == ProtocolHTTP || proto == ProtocolHTTPS) && (opts.HTTPMode == "" || strings.EqualFold(opts.HTTPMode, "auto")) && !opts.HTTP2 {
		if chosen, ok := e.chooseHTTPMode(ctx, ts, opts, ts.task.Total, probeURL); ok {
			// 只对本次运行生效：不改写 ts.task.Options.HTTPMode（持久化字段保持 ""/auto），
			// 避免自动测速结果被固化成显式 httpMode 而永久绕过后续 TTL/协议重选。
			opts.HTTPMode = chosen
			client = e.clientFor(opts)
			ts.mu.Lock()
			ts.client = client
			ts.task.AppliedHTTPMode = chosen
			ts.mu.Unlock()
		}
	}
	// 探测阶段到此结束：之后的 MkdirAll / Truncate / validateResume 属于落盘准备，单独计入非传输开销，
	// 真正传输耗时由 transferStart 起算。
	markProbeDone()

	if err := os.MkdirAll(t.Options.Dir, 0o755); err != nil {
		return err
	}
	fh, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer fh.Close()
	if ts.task.SupportsRange && ts.task.Total > 0 {
		_ = fh.Truncate(ts.task.Total)
	}
	ts.mu.Lock()
	wasResumed := len(ts.task.Segments) > 0 && ts.task.Total > 0
	ts.mu.Unlock()
	if wasResumed {
		e.validateResume(ts, fh, opts)
	}

	transferStart := time.Now()
	stopProgress := e.startProgressTicker(ts)
	defer stopProgress()

	var dlErr error
	if ts.task.SupportsRange && ts.task.Total > 0 {
		dlErr = e.downloadSegmented(ctx, ts, fh, opts)
	} else {
		dlErr = e.downloadSingle(ctx, ts, fh)
	}
	if dlErr != nil {
		return dlErr
	}
	ts.mu.Lock()
	ts.task.DownloadMs = time.Since(transferStart).Milliseconds()
	ts.mu.Unlock()

	return e.finalizeFile(ts, fh, opts, partPath, finalPath)
}

// chooseHTTPMode 决定 auto 模式下的 HTTP 协议（"h1"/"h2"）。返回 ok=false 表示本轮沿用默认 H1
// （不改写任务 HTTPMode）：
//   - 最终 URL 不是 HTTPS 时不测速（Go 的 http.Transport 默认不启用 h2c，H2 探测必然失败）；
//   - 小文件（< http2ProbeMinSize）仅在已有该 host 的缓存结论时复用，否则跳过测速；
//   - 测速两路都失败（decided=false）返回 ok=false，不把回退 H1 当成有效测速结论。
func (e *Engine) chooseHTTPMode(ctx context.Context, ts *taskState, opts Options, total int64, probeURL string) (string, bool) {
	if probeURL == "" {
		probeURL = ts.task.URL
	}
	u, uerr := url.Parse(probeURL)
	if uerr != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return "", false
	}
	key := strings.ToLower(u.Host) + "|" + opts.Proxy + "|" + fmt.Sprintf("%v", opts.AutoProxy)
	e.h2PrefMu.Lock()
	if p, ok := e.h2Prefs[key]; ok && time.Since(p.at) < http2ProbeTTL {
		e.h2PrefMu.Unlock()
		if p.useH2 {
			return "h2", true
		}
		return "h1", true
	}
	e.h2PrefMu.Unlock()
	if total < http2ProbeMinSize {
		return "", false
	}
	useH2, decided := e.pickHTTP2(ctx, ts, opts, total, probeURL)
	if !decided {
		return "", false
	}
	e.h2PrefMu.Lock()
	if e.h2Prefs == nil {
		e.h2Prefs = map[string]h2Pref{}
	}
	now := time.Now()
	if len(e.h2Prefs) >= 256 {
		for k, v := range e.h2Prefs {
			if now.Sub(v.at) >= http2ProbeTTL {
				delete(e.h2Prefs, k)
			}
		}
	}
	// 若清理过期项后仍未封顶（256 项都未过期），淘汰最旧的一项，保证 map 大小严格不超过 256。
	for len(e.h2Prefs) >= 256 {
		oldestKey := ""
		var oldestAt time.Time
		for k, v := range e.h2Prefs {
			if oldestKey == "" || v.at.Before(oldestAt) {
				oldestKey, oldestAt = k, v.at
			}
		}
		if oldestKey == "" {
			break
		}
		delete(e.h2Prefs, oldestKey)
	}
	e.h2Prefs[key] = h2Pref{useH2: useH2, at: now}
	e.h2PrefMu.Unlock()
	if useH2 {
		return "h2", true
	}
	return "h1", true
}

// pickHTTP2 用同一 URL 的最后一段小样本分别走 HTTP/1.1 与 HTTP/2 测速，决定下载用哪个协议。
// 只有 H2 明显更快（>1.1x）才选 H2；两只都失败时回退 H1。第二个返回值表示本次是否真的拿到了结论
// （至少一个协议测速成功），没有结论时调用方不应缓存。
func (e *Engine) pickHTTP2(ctx context.Context, ts *taskState, opts Options, total int64, probeURL string) (bool, bool) {
	if probeURL == "" {
		probeURL = ts.task.URL
	}
	// 大文件用 128KiB 样本保证 H1/H2 差异判断稳定（探测只在 >= http2ProbeMinSize 时进行）。
	sample := int64(128 << 10)
	if total < 64<<20 {
		sample = 64 << 10
	}
	if total/8 < sample {
		sample = total / 8
	}
	if sample < 32<<10 {
		sample = 32 << 10
	}
	if sample > total {
		sample = total
	}
	start := total - sample
	try := func(mode string) (float64, bool) {
		o := opts
		o.HTTPMode = mode
		c := e.clientFor(o)
		rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		req, rerr := http.NewRequestWithContext(rctx, http.MethodGet, probeURL, nil)
		if rerr != nil {
			return 0, false
		}
		applyHeaders(req, o)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, total-1))
		t0 := time.Now()
		resp, derr := c.Do(req)
		if derr != nil {
			return 0, false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
			return 0, false
		}
		n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, sample))
		el := time.Since(t0).Seconds()
		if int64(n) < sample*3/4 || el <= 0 {
			return 0, false
		}
		return float64(n) / el, true
	}
	var wg sync.WaitGroup
	var s1, s2 float64
	var ok1, ok2 bool
	wg.Add(2)
	go func() { defer wg.Done(); s1, ok1 = try("h1") }()
	go func() { defer wg.Done(); s2, ok2 = try("h2") }()
	wg.Wait()
	if os.Getenv("TTS_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "[pickHTTP2] h1 ok=%v %.1f B/s | h2 ok=%v %.1f B/s\n", ok1, s1, ok2, s2)
	}
	decided := ok1 || ok2
	switch {
	case ok1 && ok2:
		return s2 > s1*1.1, decided
	case ok2:
		return true, decided
	default:
		return false, decided
	}
}

// ---- segmented ----

func (e *Engine) downloadSegmented(ctx context.Context, ts *taskState, fh *os.File, opts Options) error {
	ts.mu.Lock()
	n := len(ts.task.Segments)
	url := ts.task.URL
	total := ts.task.Total
	sources := []string{url}
	for _, m := range ts.task.Mirrors {
		if m != "" && m != url {
			sources = append(sources, m)
		}
	}
	for i := range ts.task.Segments {
		ts.task.Segments[i].worker = -1
	}
	ts.mu.Unlock()
	if n == 0 {
		return nil
	}

	ctx2, cancel := context.WithCancel(ctx)
	defer cancel()

	expCh := make(chan struct{}, 1)
	ts.mu.Lock()
	ts.expand = expCh
	ts.mu.Unlock()

	var mu sync.Mutex
	var firstErr error
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		mu.Unlock()
	}

	target := opts.Connections
	if target < 1 {
		target = 1
	}
	if e.hostLimit > 0 && target > e.hostLimit {
		target = e.hostLimit
	}

	var stripe *mirrorStripe
	if opts.StripeMirrors && len(sources) > 1 {
		stripe = newMirrorStripe(sources)
	}

	var workerSeq int64
	var wg sync.WaitGroup

	worker := func() {
		defer wg.Done()
		id := int(atomic.AddInt64(&workerSeq, 1))
		for {
			if ctx2.Err() != nil {
				return
			}
			idx, ok := e.claimSegment(ts, id)
			if !ok {
				idx, ok = e.stealSegment(ts, id)
				if !ok {
					return
				}
			}
			err := e.downloadSegment(ctx2, ts, idx, sources, total, fh, opts, stripe)
			ts.mu.Lock()
			ts.task.Segments[idx].worker = -1
			ts.mu.Unlock()
			if err != nil {
				if ctx2.Err() != nil {
					return
				}
				fail(err)
				return
			}
		}
	}

	// 慢启动：min(target,4) 个起步；收到首包立即翻倍，另有 300ms 兜底翻倍；上限 target；429 后暂停扩张 10s。
	var launched int32
	spawn := func() {
		atomic.AddInt32(&launched, 1)
		wg.Add(1)
		go worker()
	}
	for i := 0; i < target; i++ {
		spawn()
	}
	stopExpand := make(chan struct{})
	go func() {
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx2.Done():
				return
			case <-stopExpand:
				return
			case <-expCh:
			case <-ticker.C:
			}
			cur := int(atomic.LoadInt32(&launched))
			if cur >= target {
				return
			}
			ts.mu.Lock()
			until := ts.expandUntil
			ts.mu.Unlock()
			if time.Now().Before(until) {
				continue
			}
			batch := cur
			if batch < 1 {
				batch = 1
			}
			if cur+batch > target {
				batch = target - cur
			}
			for i := 0; i < batch; i++ {
				spawn()
			}
		}
	}()

	wg.Wait()
	close(stopExpand)

	if err := ctx.Err(); err != nil {
		return err
	}
	mu.Lock()
	ferr := firstErr
	mu.Unlock()
	if ferr != nil {
		return ferr
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()
	for i := range ts.task.Segments {
		seg := &ts.task.Segments[i]
		if !seg.Complete && seg.Done < seg.SegmentTotal() {
			return retryable("segment %d incomplete", i)
		}
	}
	return nil
}

// claimSegment 领取一个尚未被任何 worker 认领的分片。
func (e *Engine) claimSegment(ts *taskState, id int) (int, bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for i := range ts.task.Segments {
		seg := &ts.task.Segments[i]
		if seg.Complete || seg.worker >= 0 || seg.Done >= seg.SegmentTotal() {
			continue
		}
		seg.worker = id
		seg.startedAt = time.Now()
		seg.startDone = seg.Done
		return i, true
	}
	return -1, false
}

// stealSegment 工作窃取：从「预计还要下载 > 3s」的最慢连接手里抢走一半剩余量。
func (e *Engine) stealSegment(ts *taskState, helper int) (int, bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	now := time.Now()
	best := -1
	var bestRemain int64
	for i := range ts.task.Segments {
		seg := &ts.task.Segments[i]
		if seg.Complete || seg.worker < 0 {
			continue
		}
		remain := seg.Remain()
		if remain < stealMinChunk {
			continue
		}
		elapsed := now.Sub(seg.startedAt)
		if elapsed < stealMinElapsed || seg.startedAt.IsZero() {
			continue
		}
		got := float64(seg.Done - seg.startDone)
		rate := got / elapsed.Seconds()
		est := math.Inf(1)
		if rate > 0 {
			est = float64(remain) / rate
		}
		if est > stealThresholdSeconds && remain > bestRemain {
			best = i
			bestRemain = remain
		}
	}
	if best < 0 {
		return -1, false
	}
	seg := &ts.task.Segments[best]
	oldEnd := seg.End
	steal := bestRemain / 2
	split := oldEnd - steal + 1
	seg.End = split - 1
	ts.task.Segments = append(ts.task.Segments, Segment{
		Begin: split, End: oldEnd, worker: helper, startedAt: now, startDone: 0,
	})
	return len(ts.task.Segments) - 1, true
}

// mirrorStripe 记录条带化模式下每个镜像源的最近吞吐/失败状态，用于重试时降权慢源/坏源。
// 条带化的默认起点仍按分片序号轮询（保证同一文件的字节分散到多个源），失败/慢源会被排到后面。
type mirrorStripe struct {
	mu    sync.Mutex
	stats map[string]*mirrorSourceStat
}

type mirrorSourceStat struct {
	ewma     float64 // 最近吞吐估计（字节/秒）
	fails    int
	lastFail time.Time
}

func newMirrorStripe(sources []string) *mirrorStripe {
	m := &mirrorStripe{stats: map[string]*mirrorSourceStat{}}
	for _, s := range sources {
		m.stats[s] = &mirrorSourceStat{}
	}
	return m
}

// order 返回本次分片的源顺序：起点 = index % len(sources)（条带化），
// 失败中的源（30s 内失败过且无成功记录）排到末尾；已知吞吐高的源在剩余位置优先。
func (m *mirrorStripe) order(sources []string, index int) []string {
	if m == nil || len(sources) <= 1 {
		return sources
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	out := make([]string, 0, len(sources))
	start := index % len(sources)
	for i := 0; i < len(sources); i++ {
		out = append(out, sources[(start+i)%len(sources)])
	}
	// 稳定分区：健康源在前（按已知吞吐降序），冷却中的失败源在后。
	healthy := make([]string, 0, len(out))
	cooling := make([]string, 0)
	for _, s := range out {
		st := m.stats[s]
		if st != nil && st.fails > 0 && now.Sub(st.lastFail) < 30*time.Second && st.ewma == 0 {
			cooling = append(cooling, s)
			continue
		}
		healthy = append(healthy, s)
	}
	sort.SliceStable(healthy, func(i, j int) bool {
		si, sj := m.stats[healthy[i]], m.stats[healthy[j]]
		vi, vj := 0.0, 0.0
		if si != nil {
			vi = si.ewma
		}
		if sj != nil {
			vj = sj.ewma
		}
		return vi > vj
	})
	return append(healthy, cooling...)
}

func (m *mirrorStripe) record(src string, bytes int64, dur time.Duration, err error) {
	if m == nil || src == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.stats[src]
	if st == nil {
		st = &mirrorSourceStat{}
		m.stats[src] = st
	}
	if err != nil {
		st.fails++
		st.lastFail = time.Now()
		return
	}
	st.fails = 0
	if dur > 0 && bytes > 0 {
		rate := float64(bytes) / dur.Seconds()
		if st.ewma == 0 {
			st.ewma = rate
		} else {
			st.ewma = st.ewma*0.7 + rate*0.3
		}
	}
}

func (e *Engine) downloadSegment(ctx context.Context, ts *taskState, index int, sources []string, total int64, fh *os.File, opts Options, stripe *mirrorStripe) error {
	if len(sources) == 0 {
		return fmt.Errorf("no sources")
	}
	attempts := opts.Retries + 1
	if attempts < len(sources) {
		attempts = len(sources)
	}
	order := sources
	if stripe != nil {
		order = stripe.order(sources, index)
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		src := order[attempt%len(order)]
		primary := src == sources[0]
		startDone := segmentDone(ts, index)
		startAt := time.Now()
		err := e.segmentOnce(ctx, ts, index, src, total, fh, primary)
		if stripe != nil {
			stripe.record(src, segmentDone(ts, index)-startDone, time.Since(startAt), err)
		}
		if err == nil {
			if opts.VerifyResume {
				e.recordSegmentHash(ts, index, fh)
			}
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isRetryable(err) {
			return err
		}
		wait := backoff(attempt)
		if ra := retryAfterOf(err); ra > wait {
			wait = ra
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return lastErr
}

// segmentDone 读取某分片当前已完成字节数（需持锁）。
func segmentDone(ts *taskState, index int) int64 {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if index < 0 || index >= len(ts.task.Segments) {
		return 0
	}
	return ts.task.Segments[index].Done
}

func (e *Engine) segmentOnce(ctx context.Context, ts *taskState, index int, rawURL string, total int64, fh *os.File, primary bool) error {
	ts.mu.Lock()
	seg := ts.task.Segments[index]
	etag := ts.task.ETag
	ts.mu.Unlock()
	start := seg.Begin + seg.Done
	if start > seg.End {
		ts.mu.Lock()
		ts.task.Segments[index].Complete = true
		ts.mu.Unlock()
		return nil
	}
	ts.mu.Lock()
	opts := ts.task.Options
	client := ts.client
	if client == nil {
		client = httpClient
	}
	ts.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, seg.End))
	req.Header.Set("Accept-Encoding", "identity")
	applyHeaders(req, opts)
	if primary && seg.Done > 0 && etag != "" {
		req.Header.Set("If-Range", etag)
	}
	release := e.acquireHostSlot(req.URL.Host)
	defer release()
	resp, err := client.Do(req)
	if err != nil {
		return retryable("%v", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		gotStart, gotEnd, gotTotal, perr := ParseContentRange(resp.Header.Get("Content-Range"))
		if perr != nil {
			return retryable("%v", perr)
		}
		if verr := ValidateRange(start, seg.End, gotStart, gotEnd, gotTotal, total); verr != nil {
			// 远端在续传期间变了：丢弃该段进度重来
			if seg.Done > 0 && gotStart == 0 {
				ts.mu.Lock()
				s := &ts.task.Segments[index]
				ts.done -= s.Done
				s.Done = 0
				ts.mu.Unlock()
				return retryable("remote changed, restart segment: %v", verr)
			}
			return retryable("%v", verr)
		}
		return e.readSegment(ctx, ts, index, newIdleTimeoutReader(resp.Body, DefaultIdleTimeout), start, seg.End, fh)
	case http.StatusOK:
		if seg.Done > 0 {
			// If-Range 校验失败，服务器返回了完整内容：丢弃该段进度重来
			ts.mu.Lock()
			s := &ts.task.Segments[index]
			ts.done -= s.Done
			s.Done = 0
			ts.mu.Unlock()
			return retryable("validator mismatch (200), restart segment")
		}
		return retryable("server ignored Range")
	case http.StatusRequestedRangeNotSatisfiable:
		return retryable("range not satisfiable")
	case http.StatusTooManyRequests:
		ts.mu.Lock()
		ts.expandUntil = time.Now().Add(10 * time.Second)
		ts.mu.Unlock()
		return &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	default:
		return &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
}

// segmentReadBufSize 是 HTTP 分片读缓冲大小。之前 64KiB：每块都要令牌桶检查、
// 全局锁更新进度和一次 WriteAt；回环/高带宽链路上这些开销会明显拉低吞吐。
// 256KiB 把系统调用与锁次数降到 1/4；每连接常驻 256KiB（默认 16 连接约 4MiB）。
const segmentReadBufSize = 256 * 1024

// segmentProgressBytes / segmentProgressInterval 控制进度落账频率：UI 与状态持久化
// 分别 250ms/1s 一次，没必要每个读块都抢 ts.mu。批量更新只会「少记」不会「多记」，
// 崩溃时最多重下少量已写数据（覆盖写入），不会破坏续传正确性。
const (
	segmentProgressBytes    = 1 << 20
	segmentProgressInterval = 100 * time.Millisecond
)

func (e *Engine) readSegment(ctx context.Context, ts *taskState, index int, body io.Reader, pos, end int64, fh *os.File) error {
	buf := make([]byte, segmentReadBufSize)
	notified := false
	var pending int64
	pendingAt := time.Now()

	// flushLocked 把暂存的已写字节记到段与任务进度（调用方需持有 ts.mu）。
	// 若读取期间 End 被 stealSegment 缩小，可能已多写了一点（同一数据源，重复写无害），
	// 但进度必须按新的 SegmentTotal 截断，避免段 Done 超过段总长、ts.done 重复计数。
	flushLocked := func() {
		if pending == 0 {
			return
		}
		seg := &ts.task.Segments[index]
		if total := seg.SegmentTotal(); total >= 0 && seg.Done+pending > total {
			pending = total - seg.Done
			if pending < 0 {
				pending = 0
			}
		}
		if pending > 0 {
			seg.Done += pending
			ts.done += pending
		}
		pending = 0
	}
	flush := func() {
		ts.mu.Lock()
		flushLocked()
		ts.mu.Unlock()
		pendingAt = time.Now()
	}
	// 无论正常结束还是出错（throttle 取消/写失败/短读），已写入的字节都要落账，
	// 否则续传会从旧进度重下或状态保存不准确。
	defer flush()

	for {
		ts.mu.Lock()
		curEnd := ts.task.Segments[index].End
		ts.mu.Unlock()
		if pos-1 >= curEnd {
			ts.mu.Lock()
			flushLocked()
			ts.task.Segments[index].Complete = true
			ts.mu.Unlock()
			return nil
		}
		n, rerr := body.Read(buf)
		if n > 0 {
			// 可能已被窃取：只写到当前 End 为止
			limit := curEnd - pos + 1
			if limit <= 0 {
				ts.mu.Lock()
				flushLocked()
				ts.task.Segments[index].Complete = true
				ts.mu.Unlock()
				return nil
			}
			if int64(n) > limit {
				n = int(limit)
			}
			if err := e.throttle(ctx, ts, int64(n)); err != nil {
				return err
			}
			if _, werr := fh.WriteAt(buf[:n], pos); werr != nil {
				return werr
			}
			pos += int64(n)
			pending += int64(n)
			if !notified && ts.expand != nil {
				notified = true
				select {
				case ts.expand <- struct{}{}:
				default:
				}
			}
			if pos-1 >= curEnd {
				// 完成标记必须和最后一批进度在同一个锁里落账：否则 ticker 可能把
				// 「Complete=true 但 Done 偏小」的状态存盘，续传时被当成完整分片。
				ts.mu.Lock()
				flushLocked()
				ts.task.Segments[index].Complete = true
				ts.mu.Unlock()
				return nil
			}
			if pending >= segmentProgressBytes || time.Since(pendingAt) >= segmentProgressInterval {
				flush()
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				flush()
				ts.mu.Lock()
				ce := ts.task.Segments[index].End
				ts.mu.Unlock()
				if pos-1 == ce {
					ts.mu.Lock()
					ts.task.Segments[index].Complete = true
					ts.mu.Unlock()
					return nil
				}
				return retryable("short read: got up to %d, want %d", pos-1, ce)
			}
			return retryable("%v", rerr)
		}
	}
}

func (e *Engine) throttle(ctx context.Context, ts *taskState, n int64) error {
	if err := e.globalLim.Wait(ctx, n); err != nil {
		return err
	}
	if ts.limiter != nil {
		if err := ts.limiter.Wait(ctx, n); err != nil {
			return err
		}
	}
	return nil
}

// ---- single-stream fallback ----

func (e *Engine) downloadSingle(ctx context.Context, ts *taskState, fh *os.File) error {
	ts.mu.Lock()
	rawURL := ts.task.URL
	ts.mu.Unlock()
	ts.mu.Lock()
	opts := ts.task.Options
	client := ts.client
	if client == nil {
		client = httpClient
	}
	ts.mu.Unlock()
	ts.mu.Lock()
	ts.done = 0
	ts.mu.Unlock()
	_ = fh.Truncate(0)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept-Encoding", "identity")
	applyHeaders(req, opts)
	resp, err := client.Do(req)
	if err != nil {
		return retryable("%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	// 单流下载遇到 Content-Encoding（服务器无视 Accept-Encoding: identity）时要解压；
	// 此时 Content-Length 是压缩后长度，不能拿来做“下载完成”大小校验，进度/总大小以解压后为准。
	body := io.Reader(resp.Body)
	compressed := false
	if enc := strings.TrimSpace(resp.Header.Get("Content-Encoding")); isCompressedEncoding(enc) {
		dec, ok, derr := wrapDecompressedBody(resp.Body, enc)
		if derr != nil {
			return retryable("解压 %s 响应失败: %v", enc, derr)
		}
		if ok {
			body = dec
			compressed = true
			defer dec.Close()
		}
	}
	if compressed {
		ts.mu.Lock()
		ts.task.Total = 0
		ts.mu.Unlock()
	} else if resp.ContentLength > 0 {
		ts.mu.Lock()
		ts.task.Total = resp.ContentLength
		ts.mu.Unlock()
	}
	buf := make([]byte, segmentReadBufSize)
	pos := int64(0)
	var pending int64
	pendingAt := time.Now()
	flush := func() {
		if pending == 0 {
			return
		}
		ts.mu.Lock()
		ts.done += pending
		pending = 0
		ts.mu.Unlock()
		pendingAt = time.Now()
	}
	defer flush()
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if err := e.throttle(ctx, ts, int64(n)); err != nil {
				return err
			}
			if _, werr := fh.WriteAt(buf[:n], pos); werr != nil {
				return werr
			}
			pos += int64(n)
			pending += int64(n)
			if pending >= segmentProgressBytes || time.Since(pendingAt) >= segmentProgressInterval {
				flush()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return retryable("%v", rerr)
		}
	}
	flush()
	ts.mu.Lock()
	if ts.task.Total == 0 || compressed {
		ts.task.Total = pos
	}
	total := ts.task.Total
	ts.mu.Unlock()
	if total > 0 && pos != total {
		return retryable("incomplete: got %d want %d", pos, total)
	}
	return nil
}

// hashRange 对 fh 的 [begin, end] 区间做 SHA-256。
func hashRange(fh *os.File, begin, end int64) (string, error) {
	if end < begin {
		return "", nil
	}
	h := sha256.New()
	sr := io.NewSectionReader(fh, begin, end-begin+1)
	if _, err := io.Copy(h, sr); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// validateResume 续传前校验：part 文件完整性、分段边界、可选的逐段 hash 校验。
func (e *Engine) validateResume(ts *taskState, fh *os.File, opts Options) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.task.Segments) == 0 {
		return
	}
	if fi, err := fh.Stat(); err == nil && ts.task.Total > 0 && fi.Size() < ts.task.Total {
		// .part 被截断/丢失：旧进度不可信，整体重下
		ts.task.Segments = PlanSegments(ts.task.Total, ts.task.Options.Connections, ts.task.Options.MinSegmentSize)
		ts.done = 0
		return
	}
	var sum int64
	for i := range ts.task.Segments {
		seg := &ts.task.Segments[i]
		if seg.Done < 0 {
			seg.Done = 0
		}
		if seg.Done > seg.SegmentTotal() {
			seg.Done = seg.SegmentTotal()
		}
		if seg.Done == seg.SegmentTotal() {
			seg.Complete = true
		}
		sum += seg.Done
	}
	ts.done = sum
	if !opts.VerifyResume {
		return
	}
	for i := range ts.task.Segments {
		seg := &ts.task.Segments[i]
		if !seg.Complete || seg.Hash == "" {
			continue
		}
		got, err := hashRange(fh, seg.Begin, seg.End)
		if err != nil || !strings.EqualFold(got, seg.Hash) {
			// 段数据被破坏：只重下这一段
			ts.done -= seg.Done
			seg.Done = 0
			seg.Complete = false
			seg.Hash = ""
		}
	}
}

// recordSegmentHash 在段下载完成后记录其 SHA-256（VerifyResume 开启时）。
func (e *Engine) recordSegmentHash(ts *taskState, index int, fh *os.File) {
	ts.mu.Lock()
	seg := ts.task.Segments[index]
	ts.mu.Unlock()
	h, err := hashRange(fh, seg.Begin, seg.End)
	if err != nil {
		return
	}
	ts.mu.Lock()
	ts.task.Segments[index].Hash = h
	ts.mu.Unlock()
}

// startProgressTicker 启动进度事件与状态持久化节拍；返回停止函数（会等待 goroutine 退出）。
func (e *Engine) startProgressTicker(ts *taskState) func() {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(250 * time.Millisecond)
		save := time.NewTicker(time.Second)
		defer tick.Stop()
		defer save.Stop()
		var lastDone int64
		lastAt := time.Now()
		type speedSample struct {
			at   time.Time
			done int64
		}
		samples := make([]speedSample, 0, 16)
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				ts.mu.Lock()
				done := ts.done
				total := ts.task.Total
				ts.mu.Unlock()
				now := time.Now()
				// 用 ~2 秒滑动窗口算速度：单个 250ms tick 没收到新字节时不会把速度打成 0，
				// 避免进度条速度忽高忽低/突然清零（下载本身不受影响）。
				samples = append(samples, speedSample{at: now, done: done})
				for len(samples) > 2 && now.Sub(samples[0].at) > 2*time.Second {
					samples = samples[1:]
				}
				var speed float64
				if base := samples[0]; now.Sub(base.at).Seconds() > 0.2 {
					speed = float64(done-base.done) / now.Sub(base.at).Seconds()
				} else if d := now.Sub(lastAt).Seconds(); d > 0 {
					speed = float64(done-lastDone) / d
				}
				if speed < 0 {
					speed = 0
				}
				lastDone, lastAt = done, now
				e.emitEvent(Event{Type: "progress", ID: ts.task.ID, Total: total, Done: done, Speed: speed})
			case <-save.C:
				e.saveState(ts)
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(stop); wg.Wait() }) }
}

// finalizeFile 校验（可选）→ fsync → 关闭 → 原子改名。
func (e *Engine) finalizeFile(ts *taskState, fh *os.File, opts Options, partPath, finalPath string) error {
	// 自动分类目录（Category / AutoClassify）：在校验与改名前把目标文件归到分类子目录。
	// 注意：真正的改名必须等 fh.Close() 之后再做——Windows 不允许重命名仍被打开的文件。
	var movePartTo, movePartFinal string
	if opts.Category != "" || opts.AutoClassify {
		oldDir := filepath.Dir(finalPath)
		dir := applyCategoryToDir(oldDir, opts, filepath.Base(finalPath))
		if dir != oldDir {
			// 分类目录可能是预先存在的符号链接（如 Videos -> /outside）：拒绝写入
			if err := checkNoSymlinkChain(oldDir, filepath.Join(dir, "x")); err != nil {
				return err
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			// 分类目录在下载开始时并不知道（名字到 probe 后才有），旧预留只针对 oldDir：
			// 换目录后必须在新目录里重新预留名字，否则会和已在分类目录里的同名任务/文件撞名互相覆盖。
			e.releaseReserved(oldDir, filepath.Base(finalPath), ts.task.ID)
			ts.mu.Lock()
			ts.task.Dir = dir
			ts.mu.Unlock()
			newName := e.reserveName(ts)
			ts.mu.Lock()
			ts.task.Name = newName
			ts.mu.Unlock()
			movePartTo = filepath.Join(dir, newName+".part")
			movePartFinal = filepath.Join(dir, newName)
			if err := checkNoSymlink(movePartTo, movePartFinal); err != nil {
				return err
			}
		}
	}
	rawChecksum := strings.TrimSpace(opts.Checksum)
	if rawChecksum == "" && opts.SHA256 != "" {
		rawChecksum = "sha256:" + opts.SHA256
	}
	if rawChecksum != "" {
		spec, perr := parseChecksum(rawChecksum)
		if perr != nil {
			return perr
		}
		if verr := verifyChecksum(partPath, spec); verr != nil {
			return verr
		}
		ok := true
		ts.mu.Lock()
		ts.task.Verified = &ok
		ts.mu.Unlock()
	}
	if e.fsyncEnabled() {
		if err := fh.Sync(); err != nil {
			return err
		}
	}
	if err := fh.Close(); err != nil {
		return err
	}
	if movePartTo != "" {
		if err := os.Rename(partPath, movePartTo); err != nil {
			return err
		}
		partPath, finalPath = movePartTo, movePartFinal
	}
	return os.Rename(partPath, finalPath)
}

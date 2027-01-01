package engine

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

// h3HandshakeIdleTimeout：QUIC 握手阶段收不到对端包的最长等待。超时即回退 TCP，
// 避免 UDP 被阻断的网络在每个分片上反复等默认 5s 以上。变量形式便于测试缩短。
var h3HandshakeIdleTimeout = 5 * time.Second

// h3HostFailureTTL：某 host 的 HTTP/3 连接/请求失败后，在这段时间内直接走
// HTTP/1.1/HTTP/2 回退，不再每个请求都先试一次 QUIC；过期后再尝试。
var h3HostFailureTTL = 5 * time.Minute

// h3TLSConfig 仅供测试注入（例如信任自签名证书）；生产为 nil，使用系统根证书与默认校验。
var h3TLSConfig *tls.Config

// h3Transport 是“优先 HTTP/3、失败回退 HTTP/1.1/HTTP/2”的 RoundTripper。
//
// 启用条件（由 clientFor 决定）：httpMode=h3 且未配置代理。运行时还会检查：
//   - 仅 https（QUIC 必须 TLS 1.3；http:// 直接走回退）；
//   - 仅无 body 的 GET/HEAD 可在 h3 失败后重试回退（下载器只发 GET）；
//   - 请求上下文已取消/超时不回退；
//   - 某 host 失败后 h3HostFailureTTL 内跳过 h3，避免 UDP 被封时每个请求都等握手超时。
//
// 安全：与 HTTP/1.1/2 共用同一套 SSRF 策略。每次请求先做 checkSSRFURL；拨号时解析域名
// 并只连接通过校验的 IP（防 DNS 重绑定），SNI 仍为原始 host（由 http3.Transport 设置）。
type h3Transport struct {
	allowPrivate  bool
	allowLoopback bool
	fallback      http.RoundTripper

	initOnce sync.Once
	initErr  error
	quicTr   *quic.Transport
	h3       *http3.Transport

	mu     sync.Mutex
	failed map[string]time.Time
	now    func() time.Time
}

func newH3Transport(fallback http.RoundTripper, allowPrivate, allowLoopback bool) *h3Transport {
	return &h3Transport{
		allowPrivate:  allowPrivate,
		allowLoopback: allowLoopback,
		fallback:      fallback,
		failed:        map[string]time.Time{},
		now:           time.Now,
	}
}

func (t *h3Transport) init() {
	udpConn, err := net.ListenUDP("udp", nil)
	if err != nil {
		t.initErr = fmt.Errorf("http3: 创建 UDP socket 失败: %w", err)
		return
	}
	t.quicTr = &quic.Transport{Conn: udpConn}
	tlsConf := h3TLSConfig
	if tlsConf == nil {
		// 跨任务复用 client 时保留 TLS session ticket，重连可做会话恢复/0-RTT（弱网更省 RTT）。
		tlsConf = &tls.Config{MinVersion: tls.VersionTLS13, ClientSessionCache: tls.NewLRUClientSessionCache(64)}
	}
	t.h3 = &http3.Transport{
		TLSClientConfig: tlsConf,
		QUICConfig: &quic.Config{
			HandshakeIdleTimeout: h3HandshakeIdleTimeout,
		},
		Dial: func(ctx context.Context, addr string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
			return t.dial(ctx, addr, tlsCfg, cfg)
		},
	}
}

func (t *h3Transport) timeNow() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

func (t *h3Transport) hostFailed(host string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	at, ok := t.failed[host]
	if !ok {
		return false
	}
	if t.timeNow().Sub(at) >= h3HostFailureTTL {
		delete(t.failed, host)
		return false
	}
	return true
}

func (t *h3Transport) markFailed(host string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failed == nil {
		t.failed = map[string]time.Time{}
	}
	if len(t.failed) >= 256 {
		now := t.timeNow()
		for h, at := range t.failed {
			if now.Sub(at) >= h3HostFailureTTL {
				delete(t.failed, h)
			}
		}
		for len(t.failed) >= 256 {
			var oldest string
			var oldestAt time.Time
			for h, at := range t.failed {
				if oldest == "" || at.Before(oldestAt) {
					oldest, oldestAt = h, at
				}
			}
			if oldest == "" {
				break
			}
			delete(t.failed, oldest)
		}
	}
	t.failed[host] = t.timeNow()
}

func (t *h3Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("http3: 请求缺少 URL")
	}
	// 逐请求 SSRF 检查（覆盖重定向目标）；关闭防护时不额外解析。
	if !t.allowPrivate {
		if err := checkSSRFURL(req.Context(), req.URL, false, t.allowLoopback); err != nil {
			return nil, err
		}
	}
	// HTTP/3 只能跑在 HTTPS 上；http:// 以及没有 host 的 URL 直接走回退。
	if !strings.EqualFold(req.URL.Scheme, "https") || req.URL.Host == "" {
		return t.fallback.RoundTrip(req)
	}
	hostKey := strings.ToLower(req.URL.Host)
	if t.hostFailed(hostKey) {
		return t.fallback.RoundTrip(req)
	}
	t.initOnce.Do(t.init)
	if t.initErr != nil {
		// 本机无法创建 UDP socket（或 QUIC 不可用）：回退，不标记 host。
		return t.fallback.RoundTrip(req)
	}
	resp, err := t.h3.RoundTrip(req)
	if err == nil {
		return resp, nil
	}
	if req.Context().Err() != nil {
		return nil, err
	}
	t.markFailed(hostKey)
	// 只有无 body 的 GET/HEAD 才能安全地在另一条连接上重试；下载器只用 GET。
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return nil, err
	}
	if req.Body != nil && req.Body != http.NoBody {
		return nil, err
	}
	resp, ferr := t.fallback.RoundTrip(req)
	if ferr != nil {
		return nil, fmt.Errorf("http3: %v（回退 h1/h2 仍失败: %w）", err, ferr)
	}
	return resp, nil
}

func (t *h3Transport) dial(ctx context.Context, addr string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("http3: 非法地址 %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return nil, fmt.Errorf("http3: 非法端口 %q", portStr)
	}
	if t.quicTr == nil {
		return nil, fmt.Errorf("http3: transport 未初始化")
	}
	if t.allowPrivate {
		// SSRF 防护关闭/显式允许内网：按系统解析结果直接拨号。
		uaddr, err := net.ResolveUDPAddr("udp", addr)
		if err != nil {
			return nil, err
		}
		return t.quicTr.DialEarly(ctx, uaddr, tlsCfg, cfg)
	}
	var ips []net.IP
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		if isBlockedPrivateIP(ip, t.allowLoopback) {
			return nil, fmt.Errorf("SSRF 防护：拒绝连接内网/回环地址 %s（可设置 allowPrivateNetwork=true 显式允许）", ip.String())
		}
		ips = []net.IP{ip}
	} else {
		ips, err = ssrfAllowedIPs(ctx, host, false, t.allowLoopback)
		if err != nil {
			return nil, err
		}
	}
	var lastErr error
	for _, ip := range ips {
		uaddr := &net.UDPAddr{IP: ip, Port: port}
		conn, derr := t.quicTr.DialEarly(ctx, uaddr, tlsCfg, cfg)
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("http3: 主机 %s 没有可用 IP", host)
	}
	return nil, lastErr
}

// Close 关闭 QUIC transport（客户端缓存不会主动调用；测试/进程退出可显式清理）。
func (t *h3Transport) Close() error {
	var errs []error
	if t.h3 != nil {
		if err := t.h3.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if t.quicTr != nil {
		if err := t.quicTr.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	if len(errs) == 1 {
		return errs[0]
	}
	return fmt.Errorf("http3: close: %v", errs)
}

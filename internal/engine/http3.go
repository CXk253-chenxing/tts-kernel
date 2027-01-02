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
	"sync/atomic"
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

const (
	defaultH3Connections = 4
	maxH3Connections     = 16
)

// h3Tuning 是 HTTP/3 的拥塞控制/流控调优参数，全部默认关闭：
//   - congestion 为空 = quic-go 默认 NewReno；可选 "newreno" / "prague"（Prague 实验性，需 ECN）
//   - maxStreamWindow / maxConnWindow 为 0 = quic-go 默认（6MiB / 15MiB）
//
// 注意：下载方向发送方是服务端，客户端拥塞控制主要影响 ACK/上传；客户端可调的主要是
// 接收窗口（服务端能同时在途的数据量）。服务端是否支持 BBR 等由 CDN 决定，客户端改不了。
type h3Tuning struct {
	congestion      string
	maxStreamWindow int64
	maxConnWindow   int64
	tlsConfig       *tls.Config // 任务级 TLS（CA/客户端证书/insecure）；nil=默认
}

func h3TuningFromOptions(opts Options) h3Tuning {
	return h3Tuning{
		congestion:      strings.ToLower(strings.TrimSpace(opts.H3CongestionControl)),
		maxStreamWindow: opts.H3MaxStreamWindow,
		maxConnWindow:   opts.H3MaxConnWindow,
	}
}

func (t h3Tuning) quicConfig() *quic.Config {
	cfg := &quic.Config{HandshakeIdleTimeout: h3HandshakeIdleTimeout}
	switch t.congestion {
	case "prague":
		cfg.CongestionControl = quic.CongestionControlPrague
	case "newreno", "":
		cfg.CongestionControl = quic.CongestionControlNewReno
	default:
		// 未知值不改变默认行为（NewReno）；插件/CLI 侧会做枚举校验。
		cfg.CongestionControl = quic.CongestionControlNewReno
	}
	if t.maxStreamWindow > 0 {
		cfg.MaxStreamReceiveWindow = uint64(t.maxStreamWindow)
	}
	if t.maxConnWindow > 0 {
		cfg.MaxConnectionReceiveWindow = uint64(t.maxConnWindow)
	}
	return cfg
}

// h3ConnectionCount 返回 HTTP/3 每 host 并行 QUIC 连接数：
//   - 未设置（0）：自动 min(4, Connections)；
//   - 1：关闭多连接（保持旧行为）；
//   - 2..16：显式条数。
func h3ConnectionCount(opts Options) int {
	n := opts.H3Connections
	if n <= 0 {
		n = defaultH3Connections
		if opts.Connections > 0 && opts.Connections < n {
			n = opts.Connections
		}
	}
	if n < 1 {
		n = 1
	}
	if n > maxH3Connections {
		n = maxH3Connections
	}
	return n
}

// h3HostHealth 是 host 级 h3 失败缓存；同一个 h3Pool 里的所有连接共享，
// 避免“服务端不支持 h3”时每条连接都各自等一次握手超时。
type h3HostHealth struct {
	mu     sync.Mutex
	failed map[string]time.Time
	now    func() time.Time
	ttl    time.Duration
}

func newH3HostHealth() *h3HostHealth {
	return &h3HostHealth{failed: map[string]time.Time{}, now: time.Now, ttl: h3HostFailureTTL}
}

func (h *h3HostHealth) timeNow() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

func (h *h3HostHealth) hostFailed(host string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	at, ok := h.failed[host]
	if !ok {
		return false
	}
	if h.timeNow().Sub(at) >= h.ttl {
		delete(h.failed, host)
		return false
	}
	return true
}

func (h *h3HostHealth) markFailed(host string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failed == nil {
		h.failed = map[string]time.Time{}
	}
	if len(h.failed) >= 256 {
		now := h.timeNow()
		for k, at := range h.failed {
			if now.Sub(at) >= h.ttl {
				delete(h.failed, k)
			}
		}
		for len(h.failed) >= 256 {
			var oldest string
			var oldestAt time.Time
			for k, at := range h.failed {
				if oldest == "" || at.Before(oldestAt) {
					oldest, oldestAt = k, at
				}
			}
			if oldest == "" {
				break
			}
			delete(h.failed, oldest)
		}
	}
	h.failed[host] = h.timeNow()
}

// h3Transport 是单条 QUIC 连接的“优先 HTTP/3、失败回退 HTTP/1.1/HTTP/2”的 RoundTripper。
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
	health        *h3HostHealth

	// 通常由 h3Pool 注入共享的 quic.Transport / TLS 配置 / QUIC 配置；
	// 直接构造（测试）时 init 自己创建 UDP socket。
	quicTr     *quic.Transport
	ownsQuic   bool
	tlsConfig  *tls.Config
	quicConfig *quic.Config

	initOnce sync.Once
	initErr  error
	h3       *http3.Transport
}

func newH3Transport(fallback http.RoundTripper, allowPrivate, allowLoopback bool) *h3Transport {
	return &h3Transport{
		allowPrivate:  allowPrivate,
		allowLoopback: allowLoopback,
		fallback:      fallback,
		health:        newH3HostHealth(),
	}
}

func newH3TransportShared(fallback http.RoundTripper, allowPrivate, allowLoopback bool, health *h3HostHealth, quicTr *quic.Transport, tlsConfig *tls.Config, quicConfig *quic.Config) *h3Transport {
	return &h3Transport{
		allowPrivate:  allowPrivate,
		allowLoopback: allowLoopback,
		fallback:      fallback,
		health:        health,
		quicTr:        quicTr,
		tlsConfig:     tlsConfig,
		quicConfig:    quicConfig,
	}
}

func (t *h3Transport) init() {
	if t.quicTr == nil {
		udpConn, err := net.ListenUDP("udp", nil)
		if err != nil {
			t.initErr = fmt.Errorf("http3: 创建 UDP socket 失败: %w", err)
			return
		}
		t.quicTr = &quic.Transport{Conn: udpConn}
		t.ownsQuic = true
	}
	tlsConf := t.tlsConfig
	if tlsConf == nil {
		tlsConf = h3TLSConfig
	}
	if tlsConf == nil {
		// 跨任务复用 client 时保留 TLS session ticket，重连可做会话恢复/0-RTT（弱网更省 RTT）。
		tlsConf = &tls.Config{MinVersion: tls.VersionTLS13, ClientSessionCache: tls.NewLRUClientSessionCache(64)}
	}
	cfg := t.quicConfig
	if cfg == nil {
		cfg = (h3Tuning{}).quicConfig()
	}
	t.h3 = &http3.Transport{
		TLSClientConfig: tlsConf,
		QUICConfig:      cfg,
		Dial: func(ctx context.Context, addr string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
			return t.dial(ctx, addr, tlsCfg, cfg)
		},
	}
}

func (t *h3Transport) hostFailed(host string) bool { return t.health.hostFailed(host) }
func (t *h3Transport) markFailed(host string)      { t.health.markFailed(host) }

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

// Close 关闭本 transport 持有的 http3.Transport；直接构造时同时关闭自己创建的 QUIC transport。
func (t *h3Transport) Close() error {
	var errs []error
	if t.h3 != nil {
		if err := t.h3.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if t.ownsQuic && t.quicTr != nil {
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

// h3Pool 在同一个 host 上并行维护 N 条 QUIC 连接（N 个 http3.Transport），
// 每条连接有独立的 cwnd/丢包恢复/连接级流控窗口；请求按轮询分发。
// 所有连接共享一个 UDP socket/QUIC transport、TLS session cache 与 host 失败缓存。
type h3Pool struct {
	allowPrivate  bool
	allowLoopback bool
	fallback      http.RoundTripper
	n             int
	tuning        h3Tuning
	health        *h3HostHealth

	initOnce   sync.Once
	initErr    error
	quicTr     *quic.Transport
	transports []*h3Transport
	next       atomic.Uint64
}

func newH3Pool(fallback http.RoundTripper, allowPrivate, allowLoopback bool, n int, tuning h3Tuning) *h3Pool {
	if n < 1 {
		n = 1
	}
	if n > maxH3Connections {
		n = maxH3Connections
	}
	return &h3Pool{
		allowPrivate:  allowPrivate,
		allowLoopback: allowLoopback,
		fallback:      fallback,
		n:             n,
		tuning:        tuning,
		health:        newH3HostHealth(),
	}
}

func (p *h3Pool) init() {
	udpConn, err := net.ListenUDP("udp", nil)
	if err != nil {
		p.initErr = fmt.Errorf("http3: 创建 UDP socket 失败: %w", err)
		return
	}
	p.quicTr = &quic.Transport{Conn: udpConn}
	tlsConf := p.tuning.tlsConfig
	if tlsConf == nil {
		tlsConf = h3TLSConfig
	}
	if tlsConf == nil {
		tlsConf = &tls.Config{MinVersion: tls.VersionTLS13, ClientSessionCache: tls.NewLRUClientSessionCache(64)}
	}
	p.transports = make([]*h3Transport, 0, p.n)
	for i := 0; i < p.n; i++ {
		p.transports = append(p.transports, newH3TransportShared(
			p.fallback, p.allowPrivate, p.allowLoopback, p.health,
			p.quicTr, tlsConf, p.tuning.quicConfig(),
		))
	}
}

func (p *h3Pool) RoundTrip(req *http.Request) (*http.Response, error) {
	p.initOnce.Do(p.init)
	if p.initErr != nil {
		return p.fallback.RoundTrip(req)
	}
	i := int(p.next.Add(1)-1) % len(p.transports)
	return p.transports[i].RoundTrip(req)
}

func (p *h3Pool) Close() error {
	var errs []error
	for _, t := range p.transports {
		if err := t.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if p.quicTr != nil {
		if err := p.quicTr.Close(); err != nil {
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

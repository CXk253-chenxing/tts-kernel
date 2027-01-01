package engine

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

// withH3InsecureTLS 在测试中信任本地自签名证书（生产环境 h3TLSConfig 为 nil，使用系统根证书）。
func withH3InsecureTLS(t *testing.T) {
	t.Helper()
	old := h3TLSConfig
	h3TLSConfig = &tls.Config{InsecureSkipVerify: true}
	t.Cleanup(func() { h3TLSConfig = old })
}

// startH3TestServer 启动本地 HTTP/3（QUIC）服务器，返回 https URL。
// 证书复用 httptest.NewTLSServer 的自签名证书，客户端测试通过 h3TLSConfig 跳过校验。
func startH3TestServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	tlsSrv := httptest.NewTLSServer(http.NotFoundHandler())
	cert := tlsSrv.TLS.Certificates[0]
	tlsSrv.Close()

	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Skipf("UDP 不可用: %v", err)
	}
	srv := &http3.Server{Handler: handler, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
	go func() { _ = srv.Serve(pc) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = pc.Close()
	})
	return "https://" + pc.LocalAddr().String()
}

// startH3TestServerConnCount 与 startH3TestServer 相同，但统计实际建立的 QUIC 连接数。
func startH3TestServerConnCount(t *testing.T, handler http.Handler) (string, *atomic.Int64) {
	t.Helper()
	tlsSrv := httptest.NewTLSServer(http.NotFoundHandler())
	cert := tlsSrv.TLS.Certificates[0]
	tlsSrv.Close()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Skipf("UDP 不可用: %v", err)
	}
	var conns atomic.Int64
	srv := &http3.Server{
		Handler:   handler,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}},
		ConnContext: func(ctx context.Context, c *quic.Conn) context.Context {
			conns.Add(1)
			return ctx
		},
	}
	go func() { _ = srv.Serve(pc) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = pc.Close()
	})
	return "https://" + pc.LocalAddr().String(), &conns
}

func h3RangeHandler(payload []byte, sawH3 *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 3 && sawH3 != nil {
			sawH3.Store(true)
		}
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		var start, end int
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			start, end = 0, len(payload)-1
		}
		if end >= len(payload) || end < start {
			end = len(payload) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	})
}

// HTTP/3 显式模式：HTTPS + 支持 h3 的服务端应真正走 QUIC 完成分片下载。
func TestHTTP3Download(t *testing.T) {
	withH3InsecureTLS(t)
	payload := makePayload(1 << 20)
	var sawH3 atomic.Bool
	url := startH3TestServer(t, h3RangeHandler(payload, &sawH3))

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 探测摘要应报告实际协议 h3。
	summary, err := eng.ProbeSummary(ctx, url+"/f.bin", Options{HTTPMode: "h3"})
	if err != nil {
		t.Fatalf("ProbeSummary: %v", err)
	}
	if summary.HTTPProto != "h3" {
		t.Fatalf("probe httpProto=%q want h3", summary.HTTPProto)
	}

	dir := t.TempDir()
	task, err := eng.Add(url+"/f.bin", Options{
		Dir: dir, Name: "f.bin", Connections: 4, MinSegmentSize: 128 << 10, HTTPMode: "h3",
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if done.AppliedHTTPMode != "h3" {
		t.Fatalf("appliedHttpMode=%q want h3", done.AppliedHTTPMode)
	}
	if !sawH3.Load() {
		t.Fatal("服务端未收到 HTTP/3 请求")
	}
	got, err := os.ReadFile(filepath.Join(dir, "f.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("payload mismatch")
	}
}

// h3 失败回退：服务端只支持 TCP HTTP/1.1 时，h3 握手失败后应回退 h1 并完成下载。
func TestHTTP3FallsBackToH1(t *testing.T) {
	withH3InsecureTLS(t)
	oldTimeout := h3HandshakeIdleTimeout
	h3HandshakeIdleTimeout = 400 * time.Millisecond
	t.Cleanup(func() { h3HandshakeIdleTimeout = oldTimeout })

	payload := makePayload(512 << 10)
	srv := httptest.NewTLSServer(h3RangeHandler(payload, nil))
	defer srv.Close()
	// 引擎默认校验 TLS 证书；测试里替换 fallback 使用的 TLS 配置（与现有 m5 测试相同做法）。
	oldTLS := http1Transport.TLSClientConfig
	http1Transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}}
	t.Cleanup(func() { http1Transport.TLSClientConfig = oldTLS })

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, err := eng.Add(srv.URL+"/f.bin", Options{
		Dir: dir, Name: "f.bin", Connections: 2, MinSegmentSize: 256 << 10, HTTPMode: "h3",
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	start := time.Now()
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if done.AppliedHTTPMode != "h1" && done.AppliedHTTPMode != "h2" {
		t.Fatalf("appliedHttpMode=%q want h1/h2 fallback", done.AppliedHTTPMode)
	}
	if done.AppliedHTTPMode == "h3" {
		t.Fatalf("fallback 不应标记 h3")
	}
	if time.Since(start) > 15*time.Second {
		t.Fatalf("回退耗时过长: %v", time.Since(start))
	}
	got, err := os.ReadFile(filepath.Join(dir, "f.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("payload mismatch")
	}
}

// 条件：h3 只用于 HTTPS；http:// 直接回退 h1，不尝试 QUIC。
func TestHTTP3HTTPURLFallsBackToH1(t *testing.T) {
	payload := makePayload(256 << 10)
	srv := httptest.NewServer(h3RangeHandler(payload, nil))
	defer srv.Close()

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, err := eng.Add(srv.URL+"/f.bin", Options{
		Dir: dir, Name: "f.bin", Connections: 2, MinSegmentSize: 128 << 10, HTTPMode: "h3",
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if done.AppliedHTTPMode != "h1" {
		t.Fatalf("http:// 回退应记录 h1，got %q", done.AppliedHTTPMode)
	}
}

// 条件：配置了代理时 h3 整体禁用（quic-go 不支持 HTTP 代理），clientFor 返回 h1/h2 传输。
func TestHTTP3DisabledWithProxy(t *testing.T) {
	eng := New(t.TempDir(), nil)
	h3Client := eng.clientFor(Options{HTTPMode: "h3"})
	pool, ok := h3Client.Transport.(*h3Pool)
	if !ok {
		// decompressTransport 包在 h3Pool 外面
		if dt, isDT := h3Client.Transport.(*decompressTransport); isDT {
			pool, ok = dt.next.(*h3Pool)
		}
	}
	if !ok || pool == nil {
		t.Fatalf("h3 模式应使用 h3Pool（可能包在 decompressTransport 内），got %T", h3Client.Transport)
	}
	if h3Client == eng.clientFor(Options{}) {
		t.Fatal("h3 与默认 h1 client 不应复用")
	}
	proxyClient := eng.clientFor(Options{HTTPMode: "h3", Proxy: "http://127.0.0.1:8888"})
	var rt http.RoundTripper = proxyClient.Transport
	for i := 0; i < 3; i++ {
		if dt, isDT := rt.(*decompressTransport); isDT {
			rt = dt.next
		}
	}
	if _, isPool := rt.(*h3Pool); isPool {
		t.Fatal("配置代理时不应启用 h3Pool")
	}
}

// 安全：h3 同样受 SSRF 防护约束（逐请求检查 + 拨号时只连允许的 IP）。
func TestHTTP3SSRFGuard(t *testing.T) {
	tr := newH3Transport(http1Transport, false, false)
	req, err := http.NewRequest(http.MethodGet, "https://127.0.0.1:4443/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("SSRF 防护应拒绝回环 h3 请求，got %v", err)
	}
	// 直接验证拨号侧的 IP 校验（即使绕过 URL 检查，也不能连到回环）。
	tr.initOnce.Do(tr.init)
	if tr.initErr != nil {
		t.Skipf("UDP 不可用: %v", tr.initErr)
	}
	defer tr.Close()
	if _, err := tr.dial(context.Background(), "127.0.0.1:443", &tls.Config{ServerName: "127.0.0.1"}, nil); err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("h3 dial 应拒绝回环 IP，got %v", err)
	}
}

// 条件：某 host 的 h3 失败后 TTL 内直接跳过 h3；TTL 过期后重新尝试。
func TestHTTP3HostFailureCache(t *testing.T) {
	tr := newH3Transport(http1Transport, true, true)
	now := time.Unix(1_700_000_000, 0)
	tr.health.now = func() time.Time { return now }
	host := "example.com:443"
	if tr.hostFailed(host) {
		t.Fatal("初始不应标记失败")
	}
	tr.markFailed(host)
	if !tr.hostFailed(host) {
		t.Fatal("标记后 TTL 内应跳过 h3")
	}
	now = now.Add(h3HostFailureTTL - time.Second)
	if !tr.hostFailed(host) {
		t.Fatal("TTL 未到仍应跳过")
	}
	now = now.Add(2 * time.Second)
	if tr.hostFailed(host) {
		t.Fatal("TTL 过期后应重新尝试 h3")
	}
}

func TestH3ConnectionCount(t *testing.T) {
	cases := []struct {
		opts Options
		want int
	}{
		{Options{}, 4},
		{Options{Connections: 2}, 2},
		{Options{Connections: 16}, 4},
		{Options{H3Connections: 1}, 1},
		{Options{H3Connections: 8}, 8},
		{Options{H3Connections: 99}, 16},
		{Options{H3Connections: -1, Connections: 1}, 1},
	}
	for _, tc := range cases {
		if got := h3ConnectionCount(tc.opts); got != tc.want {
			t.Errorf("h3ConnectionCount(%+v) = %d, want %d", tc.opts, got, tc.want)
		}
	}
}

func TestH3TuningConfig(t *testing.T) {
	def := h3TuningFromOptions(Options{}).quicConfig()
	if def.CongestionControl != quic.CongestionControlNewReno {
		t.Fatalf("默认拥塞控制应为 NewReno，got %v", def.CongestionControl)
	}
	if def.MaxStreamReceiveWindow != 0 || def.MaxConnectionReceiveWindow != 0 {
		t.Fatalf("默认流控窗口应交给 quic-go 默认值，got %d/%d", def.MaxStreamReceiveWindow, def.MaxConnectionReceiveWindow)
	}
	tuned := h3TuningFromOptions(Options{
		H3CongestionControl: "prague",
		H3MaxStreamWindow:   8 << 20,
		H3MaxConnWindow:     64 << 20,
	}).quicConfig()
	if tuned.CongestionControl != quic.CongestionControlPrague {
		t.Fatalf("prague 未生效：%v", tuned.CongestionControl)
	}
	if tuned.MaxStreamReceiveWindow != 8<<20 || tuned.MaxConnectionReceiveWindow != 64<<20 {
		t.Fatalf("流控窗口未生效：%d/%d", tuned.MaxStreamReceiveWindow, tuned.MaxConnectionReceiveWindow)
	}
	unknown := h3TuningFromOptions(Options{H3CongestionControl: "bbr"}).quicConfig()
	if unknown.CongestionControl != quic.CongestionControlNewReno {
		t.Fatalf("未知拥塞控制应回退 NewReno，got %v", unknown.CongestionControl)
	}
}

// 多连接：H3Connections=3 时应实际建立多条 QUIC 连接（不是只在一个 connection 上多开 stream）。
func TestHTTP3PoolOpensMultipleQUICConnections(t *testing.T) {
	withH3InsecureTLS(t)
	payload := makePayload(2 << 20)
	url, conns := startH3TestServerConnCount(t, h3RangeHandler(payload, nil))
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, err := eng.Add(url+"/f.bin", Options{
		Dir: dir, Name: "f.bin", Connections: 4, MinSegmentSize: 64 << 10,
		HTTPMode: "h3", H3Connections: 3,
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if done.AppliedHTTPMode != "h3" {
		t.Fatalf("appliedHttpMode=%q want h3", done.AppliedHTTPMode)
	}
	if n := conns.Load(); n < 2 {
		t.Fatalf("期望至少 2 条 QUIC 连接，实际 %d", n)
	}
	got, err := os.ReadFile(filepath.Join(dir, "f.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("payload mismatch")
	}
}

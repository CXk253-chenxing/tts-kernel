package aria2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tts-kernel/internal/engine"
)

// 非回环监听 + 空 secret 必须在启动阶段拒绝（fail-closed），不能把无鉴权的下载控制面暴露出去。
func TestServeRejectsNonLoopbackWithoutSecret(t *testing.T) {
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	srv := NewServer(eng, Config{Listen: "0.0.0.0:0", Secret: "", StateDir: t.TempDir()})
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Skipf("无法监听 0.0.0.0: %v", err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = srv.Serve(ctx, ln)
	if err == nil || !strings.Contains(err.Error(), "secret") {
		t.Fatalf("非回环监听 + 空 secret 应启动失败并提示 secret，got %v", err)
	}
	// 回环监听 + 空 secret 仍可正常启动
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv2 := NewServer(eng, Config{Listen: ln2.Addr().String(), Secret: "", StateDir: t.TempDir()})
	ctx2, cancel2 := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv2.Serve(ctx2, ln2) }()
	time.Sleep(150 * time.Millisecond)
	cancel2()
	select {
	case e := <-done:
		if e != nil {
			t.Fatalf("回环监听 + 空 secret 不应启动失败：%v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("回环监听 Serve 未退出")
	}
}

// 伪造回环 Host 不能再绕过鉴权：配置了 secret 的端点即使 Host 是 127.0.0.1，没有 token 也拒绝。
func TestForgedLoopbackHostDoesNotBypassAuth(t *testing.T) {
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	srv := NewServer(eng, Config{Secret: "s3cret", StateDir: t.TempDir()})
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()

	body := `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion"}`
	req, err := http.NewRequest(http.MethodPost, httpSrv.URL+"/jsonrpc", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "127.0.0.1" // 伪造回环 Host
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if e, ok := out["error"].(map[string]any); !ok || !strings.Contains(fmt.Sprint(e["message"]), "Unauthorized") {
		t.Fatalf("伪造回环 Host 不应绕过 token 校验，got %v", out)
	}
}

// 无 Host 头的 HTTP/1.0 请求：回环监听 + 空 secret 时正常处理（Host 不再是访问控制依据）。
func TestHTTP10WithoutHostAllowedOnLoopback(t *testing.T) {
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	srv := NewServer(eng, Config{Secret: "", StateDir: t.TempDir()})
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()
	addr := httpSrv.Listener.Addr().String()

	body := `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion"}`
	raw := fmt.Sprintf("POST /jsonrpc HTTP/1.0\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(conn)
	text := string(data)
	if strings.Contains(text, "forbidden") {
		t.Fatalf("无 Host 的 HTTP/1.0 请求不应被 Host 检查拒绝：%s", text)
	}
	if !strings.Contains(text, `"result"`) {
		t.Fatalf("应返回 JSON-RPC 结果：%s", text)
	}
}

// 无 Host 的 HTTP/1.0 请求 + 配置了 secret：没有 token 仍然被拒（鉴权不依赖 Host）。
func TestHTTP10WithoutHostStillRequiresToken(t *testing.T) {
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	srv := NewServer(eng, Config{Secret: "s3cret", StateDir: t.TempDir()})
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()
	addr := httpSrv.Listener.Addr().String()

	body := `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion"}`
	raw := fmt.Sprintf("POST /jsonrpc HTTP/1.0\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(conn)
	if !strings.Contains(string(data), "Unauthorized") {
		t.Fatalf("无 Host 且无 token 应返回 Unauthorized：%s", string(data))
	}
}

// 未设 secret 的回环监听：非回环 Host（模拟浏览器 DNS rebinding）和 Sec-Fetch-Site: cross-site 必须拒绝，
// 防止无 Origin 的 GET/JSONP（<script src>）跨域执行并读取 addUri 等调用结果。
func TestSecretlessLoopbackRejectsDNSRebindingHost(t *testing.T) {
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	srv := NewServer(eng, Config{Secret: "", StateDir: t.TempDir()})
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()

	// 1) GET + JSONP，无 Origin，Host 为 evil.example（模拟 DNS rebinding 把 evil.example 指向 127.0.0.1）
	req, _ := http.NewRequest(http.MethodGet, httpSrv.URL+"/jsonrpc?method=aria2.getVersion&jsoncallback=leak", nil)
	req.Host = "evil.example"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || strings.Contains(string(body), "leak(") {
		t.Fatalf("无 secret 时非回环 Host 的 JSONP 请求应返回 403，got status=%d body=%s", resp.StatusCode, string(body))
	}

	// 2) GET 无 Origin + 非回环 Host 调 addUri 也必须 403 且不创建任务
	before := len(eng.ListViews())
	req2, _ := http.NewRequest(http.MethodGet, httpSrv.URL+"/jsonrpc?method=aria2.addUri&params=%5B%5B%22http%3A%2F%2F127.0.0.1%3A1%2Fa%22%5D%5D", nil)
	req2.Host = "evil.example"
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden || len(eng.ListViews()) != before {
		t.Fatalf("DNS rebinding addUri 应被 403 拦截且不建任务：status=%d tasks=%d", resp2.StatusCode, len(eng.ListViews()))
	}

	// 3) Sec-Fetch-Site: cross-site 即使有 secret 也拒绝
	srvSec := NewServer(eng, Config{Secret: "s3cret", StateDir: t.TempDir()})
	httpSrvSec := httptest.NewServer(srvSec.Handler())
	defer httpSrvSec.Close()
	req3, _ := http.NewRequest(http.MethodPost, httpSrvSec.URL+"/jsonrpc", strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion"}`))
	req3.Header.Set("Sec-Fetch-Site", "cross-site")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp3.Body)
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site 请求应 403，got %d", resp3.StatusCode)
	}
}

// JSONP 回调名校验：非法回调一律 403，畸形查询串不得因 url.ParseQuery 静默丢段而放行。
func TestJSONPCallbackQueryValidation(t *testing.T) {
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	srv := NewServer(eng, Config{Secret: "", StateDir: t.TempDir()})
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()

	cases := []struct {
		query      string
		wantStatus int
		wantCT     string // 期望 Content-Type 前缀；空表示不检查
		wantBody   string // 期望响应体包含；空表示不检查
	}{
		{"method=aria2.getVersion&jsoncallback=alert(1)", http.StatusForbidden, "", ""},
		{"method=aria2.getVersion&jsoncallback=alert(1)%3B", http.StatusForbidden, "", ""},
		// 裸分号：Go url.ParseQuery 会整段丢弃该参数，此前会被当作没有 jsoncallback 而返回 200。
		{"method=aria2.getVersion&jsoncallback=alert(1);", http.StatusForbidden, "", ""},
		{"method=aria2.getVersion&jsoncallback=alert(1);x=1", http.StatusForbidden, "", ""},
		{"method=aria2.getVersion&jsoncallback=leak;", http.StatusForbidden, "", ""},
		{"method=aria2.getVersion&jsoncallback=leak", http.StatusOK, "application/javascript", "leak({"},
		{"method=aria2.getVersion", http.StatusOK, "application/json", `"result"`},
		// 与 jsoncallback 无关的畸形查询：400，不派发
		{"method=aria2.getVersion&x=a;b", http.StatusBadRequest, "", ""},
		{"method=aria2.getVersion&jsoncallback=leak&x=a;b", http.StatusBadRequest, "", ""},
		// 空值等同未提供：只返回普通 JSON，不产生 JSONP 包装
		{"method=aria2.getVersion&jsoncallback=", http.StatusOK, "application/json", `"result"`},
	}
	for _, tc := range cases {
		resp, err := http.Get(httpSrv.URL + "/jsonrpc?" + tc.query)
		if err != nil {
			t.Fatalf("GET %q: %v", tc.query, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.wantStatus {
			t.Fatalf("GET ?%s: status=%d want=%d body=%s", tc.query, resp.StatusCode, tc.wantStatus, body)
		}
		if tc.wantCT != "" && !strings.HasPrefix(resp.Header.Get("Content-Type"), tc.wantCT) {
			t.Fatalf("GET ?%s: Content-Type=%q want prefix %q", tc.query, resp.Header.Get("Content-Type"), tc.wantCT)
		}
		if tc.wantBody != "" && !strings.Contains(string(body), tc.wantBody) {
			t.Fatalf("GET ?%s: body=%s want contains %q", tc.query, body, tc.wantBody)
		}
		// 任何被拒请求都不得带出 JSONP 包装（防止 XSS）
		if tc.wantStatus != http.StatusOK && (strings.Contains(string(body), "alert(") || strings.Contains(string(body), "leak(")) {
			t.Fatalf("GET ?%s: rejected response leaked JSONP body: %s", tc.query, body)
		}
	}
}

// token 必须精确匹配 "token:"+secret：前缀缺失、多出后缀、空 secret 参数均拒绝。
func TestRPCSecretTokenExactMatch(t *testing.T) {
	_, httpSrv := newTestServer(t, "s3cret")
	base := httpSrv.URL
	for _, bad := range []string{"token:s3cre", "token:s3cretX", "s3cret", "token:", "token:s3cret "} {
		if _, err := call(t, base, "aria2.getVersion", bad); err == nil || !strings.Contains(err.Error(), "Unauthorized") {
			t.Fatalf("token %q: expected Unauthorized, got %v", bad, err)
		}
	}
	if _, err := call(t, base, "aria2.getVersion", "token:s3cret"); err != nil {
		t.Fatalf("valid token failed: %v", err)
	}
}

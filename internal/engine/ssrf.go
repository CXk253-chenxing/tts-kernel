package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// 环境变量：显式允许访问内网/回环（测试、局域网下载等场景）。
const envAllowPrivateNetwork = "TTS_ALLOW_PRIVATE_NETWORK"

// allowPrivateNetwork 判断当前任务是否允许访问内网地址（RFC1918 / 链路本地 / 元数据等）。
func allowPrivateNetwork(e *Engine, opts Options) bool {
	if opts.AllowPrivateNetwork || os.Getenv(envAllowPrivateNetwork) == "1" || os.Getenv(envAllowPrivateNetwork) == "true" {
		return true
	}
	return e != nil && e.allowPrivateNetwork
}

// hostIsLoopback 粗略判断 host（可带端口/方括号）是否为本机回环。
func hostIsLoopback(hostport string) bool {
	h := strings.TrimSpace(hostport)
	if h == "" {
		return false
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	h = strings.Trim(h, "[]")
	if strings.EqualFold(h, "localhost") || strings.HasSuffix(strings.ToLower(h), ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// isBlockedPrivateIP 判断 IP 是否属于不允许访问的私网/特殊地址。
// allowLoopback=true 时放行 127.0.0.0/8 与 ::1（用于本地回环任务；公网任务重定向到回环仍会被拒）。
func isBlockedPrivateIP(ip net.IP, allowLoopback bool) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() {
		return !allowLoopback
	}
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		// CGNAT 100.64.0.0/10
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return true
		}
		// 0.0.0.0/8
		if v4[0] == 0 {
			return true
		}
		// 169.254.169.254 已被 link-local 覆盖；额外拦截常见的云元数据段
		if v4[0] == 169 && v4[1] == 254 {
			return true
		}
	}
	return false
}

// checkSSRFURL 在真正发起请求前检查目标 URL 是否指向内网/回环/元数据地址。
// allowPrivate=true 时不做私网限制；allowLoopback 由客户端决定（回环源的子请求/重定向规则）。
func checkSSRFURL(ctx context.Context, u *url.URL, allowPrivate, allowLoopback bool) error {
	if u == nil {
		return errors.New("SSRF 防护：空 URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("SSRF 防护：URL 缺少主机名")
	}
	if allowPrivate {
		// 允许内网时仍拦截最常见的云元数据地址（除非显式配置了 allowPrivate；这里保持一致：全部放行）
		return nil
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		if allowLoopback {
			return nil
		}
		return fmt.Errorf("SSRF 防护：拒绝访问回环地址 %s（可设置 allowPrivateNetwork=true 显式允许）", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedPrivateIP(ip, allowLoopback) {
			return fmt.Errorf("SSRF 防护：拒绝访问内网/回环地址 %s（可设置 allowPrivateNetwork=true 显式允许）", ip.String())
		}
		return nil
	}
	// 域名：解析后检查全部地址（防 DNS 指向内网 / 混合记录）
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
	if err != nil {
		return nil // 解析失败交给实际拨号错误处理
	}
	for _, a := range addrs {
		if isBlockedPrivateIP(a.IP, allowLoopback) {
			return fmt.Errorf("SSRF 防护：域名 %s 解析到内网/回环地址 %s，已拒绝（可设置 allowPrivateNetwork=true 显式允许）", host, a.IP.String())
		}
	}
	return nil
}

// originLoopback 判断任务主 URL 的 originHost 是否回环（回环任务的镜像/分片允许回环）。
func originLoopback(originHost string) bool {
	return hostIsLoopback(originHost)
}

// ssrfRoundTripper 在每次 HTTP 请求（含重定向目标、HLS/DASH 分片、Metalink 镜像等）前做 SSRF 检查。
type ssrfRoundTripper struct {
	base          http.RoundTripper
	allowPrivate  bool
	allowLoopback bool
}

func (t *ssrfRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("SSRF 防护：空请求")
	}
	if err := checkSSRFURL(req.Context(), req.URL, t.allowPrivate, t.allowLoopback); err != nil {
		return nil, err
	}
	return t.base.RoundTrip(req)
}

// safeDialContext 返回带 SSRF 校验的 DialContext：解析域名后只拨号到允许的 IP，
// 避免 DNS 重绑定把“先解析为公网、后拨号到内网”绕过去。
func safeDialContext(allowPrivate, allowLoopback bool, proxyHost string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		// 连接代理服务器本身时不做内网拦截（代理地址由用户显式配置）
		if proxyHost != "" && strings.EqualFold(host, proxyHost) {
			return dialer.DialContext(ctx, network, addr)
		}
		if allowPrivate {
			return dialer.DialContext(ctx, network, addr)
		}
		if ip := net.ParseIP(host); ip != nil {
			if isBlockedPrivateIP(ip, allowLoopback) {
				return nil, fmt.Errorf("SSRF 防护：拒绝连接内网/回环地址 %s（可设置 allowPrivateNetwork=true 显式允许）", ip.String())
			}
			return dialer.DialContext(ctx, network, addr)
		}
		lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		addrs, err := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
		if err != nil {
			return nil, err
		}
		var chosen net.IP
		for _, a := range addrs {
			if isBlockedPrivateIP(a.IP, allowLoopback) {
				return nil, fmt.Errorf("SSRF 防护：域名 %s 解析到内网/回环地址 %s，拒绝连接（可设置 allowPrivateNetwork=true 显式允许）", host, a.IP.String())
			}
			if chosen == nil {
				chosen = a.IP
			}
		}
		if chosen == nil {
			return nil, fmt.Errorf("无法解析主机 %s", host)
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(chosen.String(), port))
	}
}

package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
)

// 环境变量：显式允许访问内网/回环（测试、局域网下载等场景）。
const envAllowPrivateNetwork = "TTS_ALLOW_PRIVATE_NETWORK"

// 环境变量：启用 SSRF 防护（阻止内网/回环/链路本地/云元数据）。默认关闭。
const envBlockPrivateNetwork = "TTS_BLOCK_PRIVATE_NETWORK"

func envTruthy(name string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// allowPrivateNetwork 判断当前任务是否允许访问内网地址（RFC1918 / 链路本地 / 元数据等）。
// SSRF 防护默认关闭（默认允许内网/回环，避免把局域网 NAS、split-DNS 域名、解析器返回的内网地址
// 等正常下载误拒）；需要严格防护时显式启用 blockPrivateNetwork（设置 / 选项 / TTS_BLOCK_PRIVATE_NETWORK=1），
// 启用后仍可用 allowPrivateNetwork（设置 / 选项 / TTS_ALLOW_PRIVATE_NETWORK=1）按任务或全局放行。
func allowPrivateNetwork(e *Engine, opts Options) bool {
	if opts.AllowPrivateNetwork || envTruthy(envAllowPrivateNetwork) || e.allowPrivateNetworkEnabled() {
		return true
	}
	if opts.BlockPrivateNetwork || envTruthy(envBlockPrivateNetwork) {
		return false
	}
	return !e.blockPrivateNetworkEnabled()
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

// filterAllowedIPs 把 DNS 解析结果分成「可拨号的 IP」与「被阻止的 IP（取第一个）」。
// 混合解析（既有公网又有内网记录）时只拨号公网 IP；全部被阻止时调用方拒绝。
func filterAllowedIPs(addrs []net.IPAddr, allowLoopback bool) (allowed []net.IP, blocked net.IP) {
	for _, a := range addrs {
		if isBlockedPrivateIP(a.IP, allowLoopback) {
			if blocked == nil {
				blocked = a.IP
			}
			continue
		}
		allowed = append(allowed, a.IP)
	}
	return allowed, blocked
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
	// 混合解析（既有公网又有内网记录，例如 split-DNS）时只放行公网 IP（拨号侧会过滤掉被阻止的 IP），
	// 只有全部解析结果都被阻止才拒绝，避免正常域名因为一条内网 A 记录被整体误拒。
	allowedIPs, blockedIP := filterAllowedIPs(addrs, allowLoopback)
	if len(allowedIPs) == 0 && blockedIP != nil {
		return fmt.Errorf("SSRF 防护：域名 %s 解析到内网/回环地址 %s，已拒绝（可设置 allowPrivateNetwork=true 显式允许）", host, blockedIP.String())
	}
	return nil
}

// originLoopback 判断任务主 URL 的 originHost 是否回环（回环任务的镜像/分片允许回环）。
func originLoopback(originHost string) bool {
	return hostIsLoopback(originHost)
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
		// 过滤被阻止的 IP（混合解析时仍可拨号到公网 IP）；逐个尝试直到连上（首个不可达时换下一个）。
		allowed, blockedIP := filterAllowedIPs(addrs, allowLoopback)
		if len(allowed) == 0 {
			if blockedIP != nil {
				return nil, fmt.Errorf("SSRF 防护：域名 %s 解析到内网/回环地址 %s，拒绝连接（可设置 allowPrivateNetwork=true 显式允许）", host, blockedIP.String())
			}
			return nil, fmt.Errorf("无法解析主机 %s", host)
		}
		var lastErr error
		for _, ip := range allowed {
			conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
			if ctx.Err() != nil {
				break
			}
		}
		return nil, lastErr
	}
}

// optionsAllowPrivateNetwork 在没有 *Engine 的独立路径（如 FTP 目录树解析）上按 Options + 环境变量
// 判断 SSRF 放行，语义与 allowPrivateNetwork 一致：默认关闭 SSRF 防护（允许私网）。
func optionsAllowPrivateNetwork(opts Options) bool {
	if opts.AllowPrivateNetwork || envTruthy(envAllowPrivateNetwork) {
		return true
	}
	if opts.BlockPrivateNetwork || envTruthy(envBlockPrivateNetwork) {
		return false
	}
	return true
}

// ssrfAllowedIPs 在 SSRF 防护启用（allowPrivate=false）时解析并过滤目标主机，返回可拨号的 IP 列表；
// allowPrivate=true 时返回 nil（不额外解析，调用方按原逻辑拨号）。FTP/FTPS/SFTP 等非 HTTP 协议用它
// 获得与 HTTP 一致的私网/回环/元数据拦截。
func ssrfAllowedIPs(ctx context.Context, host string, allowPrivate, allowLoopback bool) ([]net.IP, error) {
	if allowPrivate {
		return nil, nil
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return nil, fmt.Errorf("SSRF 防护：缺少主机名")
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedPrivateIP(ip, allowLoopback) {
			return nil, fmt.Errorf("SSRF 防护：拒绝连接内网/回环地址 %s（可设置 allowPrivateNetwork=true 显式允许）", ip.String())
		}
		return []net.IP{ip}, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
	if err != nil {
		return nil, err
	}
	allowed, blocked := filterAllowedIPs(addrs, allowLoopback)
	if len(allowed) == 0 {
		if blocked != nil {
			return nil, fmt.Errorf("SSRF 防护：域名 %s 解析到内网/回环地址 %s，已拒绝（可设置 allowPrivateNetwork=true 显式允许）", host, blocked)
		}
		return nil, fmt.Errorf("无法解析主机 %s", host)
	}
	return allowed, nil
}

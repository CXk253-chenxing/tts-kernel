package engine

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// buildTLSConfig 在 base 上叠加任务级 TLS 选项（自定义 CA / 客户端证书 / 显式跳过校验）。
// 未设置任何选项时返回 base（不额外分配）。跳过校验必须显式 opt-in，并在调用方文档中提示风险。
func buildTLSConfig(base *tls.Config, opts Options) (*tls.Config, error) {
	if opts.TLSCAFile == "" && opts.TLSClientCert == "" && opts.TLSClientKey == "" && !opts.TLSInsecureSkipVerify {
		return base, nil
	}
	var cfg *tls.Config
	if base != nil {
		cfg = base.Clone()
	} else {
		cfg = &tls.Config{}
	}
	if opts.TLSCAFile != "" {
		pem, err := os.ReadFile(opts.TLSCAFile)
		if err != nil {
			return nil, fmt.Errorf("读取 TLS CA 文件失败: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("TLS CA 文件 %s 不含有效 PEM 证书", opts.TLSCAFile)
		}
		cfg.RootCAs = pool
	}
	if opts.TLSClientCert != "" || opts.TLSClientKey != "" {
		if opts.TLSClientCert == "" || opts.TLSClientKey == "" {
			return nil, fmt.Errorf("TLS 客户端证书与私钥必须同时提供")
		}
		cert, err := tls.LoadX509KeyPair(opts.TLSClientCert, opts.TLSClientKey)
		if err != nil {
			return nil, fmt.Errorf("加载 TLS 客户端证书失败: %w", err)
		}
		cfg.Certificates = append(append([]tls.Certificate(nil), cfg.Certificates...), cert)
	}
	if opts.TLSInsecureSkipVerify {
		cfg.InsecureSkipVerify = true
	}
	return cfg, nil
}

// validateTLSOptions 在创建任务时提前校验 TLS 文件，避免等到下载阶段才失败。
func validateTLSOptions(opts Options) error {
	if opts.TLSCAFile != "" {
		pem, err := os.ReadFile(opts.TLSCAFile)
		if err != nil {
			return fmt.Errorf("读取 TLS CA 文件失败: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return fmt.Errorf("TLS CA 文件 %s 不含有效 PEM 证书", opts.TLSCAFile)
		}
	}
	if opts.TLSClientCert != "" || opts.TLSClientKey != "" {
		if opts.TLSClientCert == "" || opts.TLSClientKey == "" {
			return fmt.Errorf("TLS 客户端证书与私钥必须同时提供")
		}
		if _, err := tls.LoadX509KeyPair(opts.TLSClientCert, opts.TLSClientKey); err != nil {
			return fmt.Errorf("加载 TLS 客户端证书失败: %w", err)
		}
	}
	return nil
}

// netrcEntry 是 ~/.netrc 里的一条机器凭据。
type netrcEntry struct {
	login    string
	password string
}

// parseNetrc 解析 netrc 文件（machine/default + login/password，忽略 account/macdef 等）。
func parseNetrc(path string) (map[string]netrcEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]netrcEntry{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var cur string
	var e netrcEntry
	flush := func() {
		if cur != "" && (e.login != "" || e.password != "") {
			out[cur] = e
		}
		e = netrcEntry{}
	}
	tokens := []string{}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		tokens = append(tokens, strings.Fields(line)...)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	for i := 0; i < len(tokens); i++ {
		switch strings.ToLower(tokens[i]) {
		case "machine":
			flush()
			if i+1 < len(tokens) {
				cur = strings.ToLower(tokens[i+1])
				i++
			}
		case "default":
			flush()
			cur = "*"
		case "login":
			if i+1 < len(tokens) {
				e.login = tokens[i+1]
				i++
			}
		case "password":
			if i+1 < len(tokens) {
				e.password = tokens[i+1]
				i++
			}
		case "account", "macdef":
			if i+1 < len(tokens) {
				i++
			}
		}
	}
	flush()
	return out, nil
}

// defaultNetrcPath 返回 $NETRC / ~/.netrc。
func defaultNetrcPath() string {
	if p := strings.TrimSpace(os.Getenv("NETRC")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".netrc")
}

// netrcTransport 按目标 host 从 netrc 注入 Basic Authorization（仅当请求未自带 Authorization）。
type netrcTransport struct {
	next    http.RoundTripper
	entries map[string]netrcEntry
}

func (t *netrcTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return t.next.RoundTrip(req)
	}
	if req.Header.Get("Authorization") == "" && len(t.entries) > 0 {
		host := strings.ToLower(req.URL.Hostname())
		e, ok := t.entries[host]
		if !ok {
			e, ok = t.entries["*"]
		}
		if ok && (e.login != "" || e.password != "") {
			clone := req.Clone(req.Context())
			clone.SetBasicAuth(e.login, e.password)
			req = clone
		}
	}
	return t.next.RoundTrip(req)
}

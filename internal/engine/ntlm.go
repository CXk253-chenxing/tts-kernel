package engine

import (
	"net/http"
	"strings"

	"github.com/Azure/go-ntlmssp"
)

// ntlmTransport 在服务器要求 NTLM/Negotiate 认证时自动完成 NTLMv2 握手
// （依赖 github.com/Azure/go-ntlmssp）。凭据来自 URL userinfo 或 netrc；
// 请求已显式带 Authorization 时不做处理。仅支持 NTLMv2（不支持 NTLMv1/KeyExch）。
type ntlmTransport struct {
	next    http.RoundTripper
	entries map[string]netrcEntry
}

func (t *ntlmTransport) credentials(req *http.Request) (user, pass string, ok bool) {
	if req.URL != nil && req.URL.User != nil {
		user = req.URL.User.Username()
		pass, _ = req.URL.User.Password()
		if user != "" {
			return user, pass, true
		}
	}
	if len(t.entries) > 0 && req.URL != nil {
		host := strings.ToLower(req.URL.Hostname())
		if e, found := t.entries[host]; found && (e.login != "" || e.password != "") {
			return e.login, e.password, true
		}
		if e, found := t.entries["*"]; found && (e.login != "" || e.password != "") {
			return e.login, e.password, true
		}
	}
	return "", "", false
}

func (t *ntlmTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return t.next.RoundTrip(req)
	}
	if req.Header.Get("Authorization") != "" {
		return t.next.RoundTrip(req)
	}
	user, pass, ok := t.credentials(req)
	if !ok {
		return t.next.RoundTrip(req)
	}
	clone := req.Clone(req.Context())
	// 凭据通过 BasicAuth 交给 ntlmssp.Negotiator；清掉 URL userinfo，避免底层 Transport
	// 在匿名试探/Type1 请求上又自动补 Basic 头。
	if clone.URL != nil {
		clone.URL.User = nil
	}
	clone.SetBasicAuth(user, pass)
	neg := ntlmssp.Negotiator{RoundTripper: t.next}
	return neg.RoundTrip(clone)
}

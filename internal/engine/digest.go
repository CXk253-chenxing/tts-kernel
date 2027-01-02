package engine

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
)

// digestTransport 在收到 401 + WWW-Authenticate: Digest 时按 RFC 2617/7616 计算
// Authorization 并重试一次（仅无 body 的 GET/HEAD）。凭据来源：URL userinfo 或 netrc。
// 支持 MD5 / MD5-sess / SHA-256（qop=auth 或未指定 qop）；不支持 NTLM/Negotiate。
type digestTransport struct {
	next    http.RoundTripper
	netrc   map[string]netrcEntry
	enabled bool
}

func (t *digestTransport) credentials(u *http.Request) (user, pass string, ok bool) {
	if u.URL != nil && u.URL.User != nil {
		user = u.URL.User.Username()
		pass, _ = u.URL.User.Password()
		if user != "" {
			return user, pass, true
		}
	}
	if len(t.netrc) > 0 && u.URL != nil {
		host := strings.ToLower(u.URL.Hostname())
		if e, found := t.netrc[host]; found && (e.login != "" || e.password != "") {
			return e.login, e.password, true
		}
		if e, found := t.netrc["*"]; found && (e.login != "" || e.password != "") {
			return e.login, e.password, true
		}
	}
	return "", "", false
}

func (t *digestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.enabled || req == nil || req.URL == nil {
		return t.next.RoundTrip(req)
	}
	if req.Header.Get("Authorization") != "" {
		return t.next.RoundTrip(req)
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return t.next.RoundTrip(req)
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(challenge)), "digest ") {
		return resp, nil
	}
	user, pass, ok := t.credentials(req)
	if !ok {
		return resp, nil
	}
	auth, aerr := buildDigestAuthorization(challenge, req.Method, req.URL.RequestURI(), user, pass)
	if aerr != nil {
		return resp, nil
	}
	_ = resp.Body.Close()
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", auth)
	return t.next.RoundTrip(clone)
}

// parseDigestChallenge 解析 Digest challenge 的 key="value" / key=value 参数。
func parseDigestChallenge(h string) map[string]string {
	out := map[string]string{}
	h = strings.TrimSpace(h)
	if i := strings.IndexByte(h, ' '); i >= 0 {
		h = strings.TrimSpace(h[i+1:])
	}
	for len(h) > 0 {
		h = strings.TrimLeft(h, " \t,")
		if h == "" {
			break
		}
		eq := strings.IndexByte(h, '=')
		if eq < 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(h[:eq]))
		h = strings.TrimLeft(h[eq+1:], " \t")
		var val string
		if strings.HasPrefix(h, `"`) {
			h = h[1:]
			end := strings.IndexByte(h, '"')
			if end < 0 {
				val = h
				h = ""
			} else {
				val = h[:end]
				h = h[end+1:]
			}
		} else {
			end := strings.IndexAny(h, ", \t")
			if end < 0 {
				val = h
				h = ""
			} else {
				val = h[:end]
				h = h[end:]
			}
		}
		out[key] = val
	}
	return out
}

func sha256sum(s string) [32]byte { return sha256.Sum256([]byte(s)) }

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// buildDigestAuthorization 计算 Digest Authorization 头。支持 MD5 / MD5-sess / SHA-256 / SHA-256-sess。
func buildDigestAuthorization(challenge, method, uri, user, pass string) (string, error) {
	p := parseDigestChallenge(challenge)
	realm := p["realm"]
	nonce := p["nonce"]
	if nonce == "" {
		return "", fmt.Errorf("digest challenge 缺少 nonce")
	}
	algorithm := strings.ToUpper(strings.TrimSpace(p["algorithm"]))
	if algorithm == "" {
		algorithm = "MD5"
	}
	var hash func(string) string
	sess := strings.HasSuffix(algorithm, "-SESS")
	switch {
	case strings.HasPrefix(algorithm, "SHA-256"):
		hash = func(s string) string {
			sum := sha256sum(s)
			return hex.EncodeToString(sum[:])
		}
	case strings.HasPrefix(algorithm, "MD5"):
		hash = md5hex
	default:
		return "", fmt.Errorf("不支持的 Digest algorithm %q", p["algorithm"])
	}
	cnonceBytes := make([]byte, 8)
	_, _ = rand.Read(cnonceBytes)
	cnonce := hex.EncodeToString(cnonceBytes)
	nc := "00000001"
	qop := strings.TrimSpace(p["qop"])
	useQop := ""
	if qop != "" {
		for _, q := range strings.Split(qop, ",") {
			if strings.EqualFold(strings.TrimSpace(q), "auth") {
				useQop = "auth"
				break
			}
		}
	}
	ha1 := hash(user + ":" + realm + ":" + pass)
	if sess {
		ha1 = hash(ha1 + ":" + nonce + ":" + cnonce)
	}
	ha2 := hash(method + ":" + uri)
	var response string
	if useQop != "" {
		response = hash(ha1 + ":" + nonce + ":" + nc + ":" + cnonce + ":" + useQop + ":" + ha2)
	} else {
		response = hash(ha1 + ":" + nonce + ":" + ha2)
	}
	var b strings.Builder
	fmt.Fprintf(&b, `Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s"`, user, realm, nonce, uri, response)
	if useQop != "" {
		fmt.Fprintf(&b, `, qop=%s, nc=%s, cnonce="%s"`, useQop, nc, cnonce)
	}
	if opaque := p["opaque"]; opaque != "" {
		fmt.Fprintf(&b, `, opaque="%s"`, opaque)
	}
	if algorithm != "" {
		fmt.Fprintf(&b, ", algorithm=%s", algorithm)
	}
	return b.String(), nil
}

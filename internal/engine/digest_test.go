package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func TestParseDigestChallenge(t *testing.T) {
	p := parseDigestChallenge(`Digest realm="r", nonce="n1", qop="auth,auth-int", opaque="op", algorithm=MD5`)
	if p["realm"] != "r" || p["nonce"] != "n1" || p["qop"] != "auth,auth-int" || p["opaque"] != "op" || p["algorithm"] != "MD5" {
		t.Fatalf("unexpected parse: %#v", p)
	}
}

func TestBuildDigestAuthorizationMD5AndSHA256(t *testing.T) {
	ch := `Digest realm="test", nonce="abc123", qop="auth", algorithm=MD5`
	auth, err := buildDigestAuthorization(ch, "GET", "/file.bin", "user", "pass")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(auth, "Digest ") || !strings.Contains(auth, `username="user"`) ||
		!strings.Contains(auth, `realm="test"`) || !strings.Contains(auth, `nonce="abc123"`) ||
		!strings.Contains(auth, `uri="/file.bin"`) || !strings.Contains(auth, "qop=auth") {
		t.Fatalf("unexpected auth header: %s", auth)
	}
	// 手工复核 response：HA1=md5(user:realm:pass), HA2=md5(GET:uri), resp=md5(HA1:nonce:nc:cnonce:auth:HA2)
	p := parseDigestChallenge(auth)
	ha1 := md5hex("user:test:pass")
	ha2 := md5hex("GET:/file.bin")
	want := md5hex(ha1 + ":" + "abc123" + ":" + p["nc"] + ":" + p["cnonce"] + ":auth:" + ha2)
	if p["response"] != want {
		t.Fatalf("md5 response mismatch: got %s want %s", p["response"], want)
	}

	auth2, err := buildDigestAuthorization(`Digest realm="test", nonce="n2", qop="auth", algorithm=SHA-256`, "GET", "/x", "u", "p")
	if err != nil {
		t.Fatal(err)
	}
	p2 := parseDigestChallenge(auth2)
	h := func(s string) string { x := sha256.Sum256([]byte(s)); return hex.EncodeToString(x[:]) }
	want2 := h(h("u:test:p") + ":n2:" + p2["nc"] + ":" + p2["cnonce"] + ":auth:" + h("GET:/x"))
	if p2["response"] != want2 {
		t.Fatalf("sha-256 response mismatch: got %s want %s", p2["response"], want2)
	}
}

func TestDigestTransportRetriesAfter401(t *testing.T) {
	var hits int32
	var authSeen atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		a := r.Header.Get("Authorization")
		if !strings.HasPrefix(a, "Digest ") {
			w.Header().Set("WWW-Authenticate", `Digest realm="test", nonce="n-123", qop="auth", algorithm=MD5`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		authSeen.Store(a)
		p := parseDigestChallenge(a)
		ha1 := md5hex("user:test:pass")
		ha2 := md5hex(r.Method + ":" + r.URL.RequestURI())
		want := md5hex(ha1 + ":n-123:" + p["nc"] + ":" + p["cnonce"] + ":auth:" + ha2)
		if p["response"] != want {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("secret-data"))
	}))
	defer srv.Close()

	tr := &digestTransport{next: http.DefaultTransport, enabled: true}
	req, _ := http.NewRequest("GET", srv.URL+"/file.bin", nil)
	req.SetBasicAuth("user", "pass") // 模拟 URL userinfo 之外不预置 Digest
	// digestTransport 只在没有 Authorization 时介入；这里清掉 Basic 模拟 URL userinfo 凭据来源
	req.Header.Del("Authorization")
	req.URL.User = nil
	// 通过 netrc 映射提供凭据
	tr.netrc = map[string]netrcEntry{"127.0.0.1": {login: "user", password: "pass"}}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after digest retry, got %d", resp.StatusCode)
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("expected 2 requests (challenge + retry), got %d", hits)
	}
	if a, _ := authSeen.Load().(string); !strings.Contains(a, `username="user"`) {
		t.Fatalf("retry did not carry digest authorization: %q", a)
	}
}

func TestDigestTransportSkipsWhenNoCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Digest realm="test", nonce="n"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	tr := &digestTransport{next: http.DefaultTransport, enabled: true}
	req, _ := http.NewRequest("GET", srv.URL+"/x", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected original 401, got %d", resp.StatusCode)
	}
}

func TestDigestAuthEngineOptionEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := r.Header.Get("Authorization")
		if !strings.HasPrefix(a, "Digest ") {
			w.Header().Set("WWW-Authenticate", `Digest realm="r", nonce="nonce-xyz", qop="auth", algorithm=MD5`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p := parseDigestChallenge(a)
		ha1 := md5hex("alice:r:s3cret")
		ha2 := md5hex(r.Method + ":" + r.URL.RequestURI())
		if p["response"] != md5hex(ha1+":nonce-xyz:"+p["nc"]+":"+p["cnonce"]+":auth:"+ha2) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, "payload-digest")
	}))
	defer srv.Close()
	dir := t.TempDir()
	netrc := dir + "/netrc"
	if err := os.WriteFile(netrc, []byte("machine 127.0.0.1 login alice password s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := NewWithConfig(dir, Config{}, nil)
	task, err := e.Add(srv.URL+"/f.bin", Options{Dir: dir, NetrcFile: netrc, DigestAuth: true, Connections: 1})
	if err != nil {
		t.Fatal(err)
	}
	waitAllTasks(t, e, []*Task{task})
	got, err := os.ReadFile(dir + "/f.bin")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "payload-digest" {
		t.Fatalf("unexpected body: %q", got)
	}
}

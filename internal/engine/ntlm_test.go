package engine

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf16"

	//lint:ignore SA1019 NTLMv2 兼容测试需要 MD4 计算 NT hash
	"golang.org/x/crypto/md4"
)

func utf16le(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 0, len(u)*2)
	for _, c := range u {
		b = append(b, byte(c), byte(c>>8))
	}
	return b
}

func decodeUTF16LE(b []byte) string {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		u = append(u, binary.LittleEndian.Uint16(b[i:]))
	}
	return string(utf16.Decode(u))
}

// buildNTLMChallenge 构造最小 NTLM Type2（challenge）消息。
func buildNTLMChallenge(domain string, challenge [8]byte) []byte {
	targetName := utf16le(domain)
	var ti []byte
	av := func(id uint16, val []byte) {
		ti = binary.LittleEndian.AppendUint16(ti, id)
		ti = binary.LittleEndian.AppendUint16(ti, uint16(len(val)))
		ti = append(ti, val...)
	}
	av(2, utf16le(domain)) // MsvAvNbDomainName
	av(1, utf16le("SERVER"))
	ts := make([]byte, 8)
	binary.LittleEndian.PutUint64(ts, 133000000000000000)
	av(7, ts)
	av(0, nil) // EOL
	flags := uint32(0x00000001 | 0x00000004 | 0x00000200 | 0x00080000 | 0x00800000 | 0x20000000 | 0x80000000)
	msg := make([]byte, 48)
	copy(msg, "NTLMSSP\x00")
	binary.LittleEndian.PutUint32(msg[8:], 2)
	// TargetNameFields
	binary.LittleEndian.PutUint16(msg[12:], uint16(len(targetName)))
	binary.LittleEndian.PutUint16(msg[14:], uint16(len(targetName)))
	binary.LittleEndian.PutUint32(msg[16:], 48)
	// NegotiateFlags
	binary.LittleEndian.PutUint32(msg[20:], flags)
	// ServerChallenge
	copy(msg[24:32], challenge[:])
	// Reserved 32:40 保持 0
	// TargetInfoFields
	binary.LittleEndian.PutUint16(msg[40:], uint16(len(ti)))
	binary.LittleEndian.PutUint16(msg[42:], uint16(len(ti)))
	binary.LittleEndian.PutUint32(msg[44:], uint32(48+len(targetName)))
	msg = append(msg, targetName...)
	msg = append(msg, ti...)
	return msg
}

func ntlmField(msg []byte, off int) (data []byte, next int) {
	l := int(binary.LittleEndian.Uint16(msg[off:]))
	o := int(binary.LittleEndian.Uint32(msg[off+4:]))
	if o+l > len(msg) {
		return nil, o
	}
	return msg[o : o+l], o
}

func verifyNTLMType3(token []byte, challenge [8]byte, password string) (user, domain string, ok bool) {
	if len(token) < 56 || string(token[:8]) != "NTLMSSP\x00" || binary.LittleEndian.Uint32(token[8:]) != 3 {
		return "", "", false
	}
	lm, _ := ntlmField(token, 12)
	nt, _ := ntlmField(token, 20)
	dom, _ := ntlmField(token, 28)
	usr, _ := ntlmField(token, 36)
	_ = lm
	domain = decodeUTF16LE(dom)
	user = decodeUTF16LE(usr)
	if len(nt) < 16+16 {
		return user, domain, false
	}
	proof, blob := nt[:16], nt[16:]
	h := md4.New()
	h.Write(utf16le(password))
	ntHash := h.Sum(nil)
	mac := hmac.New(md5.New, ntHash)
	mac.Write(utf16le(strings.ToUpper(user) + domain))
	v2 := mac.Sum(nil)
	mac2 := hmac.New(md5.New, v2)
	mac2.Write(challenge[:])
	mac2.Write(blob)
	return user, domain, hmac.Equal(proof, mac2.Sum(nil))
}

// startNTLMServer 返回要求 NTLM 认证的测试服务器（校验 NTLMv2 响应）。
func startNTLMServer(t *testing.T, wantUser, wantPass, payload string) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32
	var challenge [8]byte
	if _, err := rand.Read(challenge[:]); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "NTLM ") {
			w.Header().Set("WWW-Authenticate", "NTLM")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		token, err := base64.StdEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(auth, "NTLM ")))
		if err != nil || len(token) < 12 || string(token[:8]) != "NTLMSSP\x00" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch binary.LittleEndian.Uint32(token[8:]) {
		case 1: // Negotiate
			ch := buildNTLMChallenge("TESTDOM", challenge)
			w.Header().Set("WWW-Authenticate", "NTLM "+base64.StdEncoding.EncodeToString(ch))
			w.WriteHeader(http.StatusUnauthorized)
		case 3: // Authenticate
			user, _, ok := verifyNTLMType3(token, challenge, wantPass)
			if !ok || !strings.EqualFold(user, wantUser) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			_, _ = io.WriteString(w, payload)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	return srv, &hits
}

func TestNTLMTransportHandshake(t *testing.T) {
	srv, hits := startNTLMServer(t, "alice", "s3cret", "ntlm-ok")
	defer srv.Close()
	tr := &ntlmTransport{
		next:    http.DefaultTransport,
		entries: map[string]netrcEntry{"127.0.0.1": {login: "alice", password: "s3cret"}},
	}
	req, _ := http.NewRequest("GET", srv.URL+"/f.bin", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "ntlm-ok" {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
	if got := atomic.LoadInt32(hits); got != 3 {
		t.Fatalf("expected 3 requests (anonymous + negotiate + authenticate), got %d", got)
	}
}

func TestNTLMTransportNoCredentialsLeaves401(t *testing.T) {
	srv, _ := startNTLMServer(t, "alice", "s3cret", "x")
	defer srv.Close()
	tr := &ntlmTransport{next: http.DefaultTransport}
	req, _ := http.NewRequest("GET", srv.URL+"/f.bin", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without credentials, got %d", resp.StatusCode)
	}
}

func TestNTLMAuthEngineEndToEnd(t *testing.T) {
	srv, _ := startNTLMServer(t, "alice", "s3cret", "payload-ntlm-v2")
	defer srv.Close()
	dir := t.TempDir()
	netrc := dir + "/netrc"
	if err := os.WriteFile(netrc, []byte("machine 127.0.0.1 login alice password s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := NewWithConfig(dir, Config{}, nil)
	task, err := e.Add(srv.URL+"/f.bin", Options{Dir: dir, NetrcFile: netrc, NTLMAuth: true, Connections: 1})
	if err != nil {
		t.Fatal(err)
	}
	waitAllTasks(t, e, []*Task{task})
	got, err := os.ReadFile(dir + "/f.bin")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "payload-ntlm-v2" {
		t.Fatalf("unexpected body: %q", got)
	}
}

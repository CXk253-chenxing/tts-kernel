package aria2

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func postXMLRPC(t *testing.T, base, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(base+"/rpc", "text/xml", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func TestXMLRPCGetVersion(t *testing.T) {
	_, httpSrv := newTestServer(t, "")
	body := `<?xml version="1.0"?>
<methodCall><methodName>aria2.getVersion</methodName><params></params></methodCall>`
	code, out := postXMLRPC(t, httpSrv.URL, body)
	if code != 200 {
		t.Fatalf("status=%d body=%s", code, out)
	}
	if !strings.Contains(out, "<methodResponse>") || !strings.Contains(out, "version") {
		t.Fatalf("unexpected XML-RPC response: %s", out)
	}
}

func TestXMLRPCSecretToken(t *testing.T) {
	_, httpSrv := newTestServer(t, "s3cret")
	// 无 token → fault
	noTok := `<methodCall><methodName>aria2.getVersion</methodName><params></params></methodCall>`
	_, out := postXMLRPC(t, httpSrv.URL, noTok)
	if !strings.Contains(out, "<fault>") || !strings.Contains(out, "Unauthorized") {
		t.Fatalf("无 token 应返回 fault Unauthorized: %s", out)
	}
	// 正确 token → result
	okBody := `<methodCall><methodName>aria2.getVersion</methodName><params><param><value><string>token:s3cret</string></value></param></params></methodCall>`
	_, out = postXMLRPC(t, httpSrv.URL, okBody)
	if !strings.Contains(out, "<methodResponse>") || strings.Contains(out, "<fault>") {
		t.Fatalf("正确 token 应成功: %s", out)
	}
}

func TestXMLRPCAddUriArrayParam(t *testing.T) {
	payload := make([]byte, 256<<10)
	srv := rangeServer(t, payload)
	defer srv.Close()
	_, httpSrv := newTestServer(t, "")
	body := `<methodCall><methodName>aria2.addUri</methodName><params>
<param><value><array><data><value><string>` + srv.URL + `/x.bin</string></value></data></array></value></param>
<param><value><struct><member><name>out</name><value><string>x.bin</string></value></member></struct></value></param>
</params></methodCall>`
	_, out := postXMLRPC(t, httpSrv.URL, body)
	if !strings.Contains(out, "<methodResponse>") || strings.Contains(out, "<fault>") {
		t.Fatalf("addUri 应成功: %s", out)
	}
}

func TestXMLRPCRejectsCrossOrigin(t *testing.T) {
	_, httpSrv := newTestServer(t, "")
	req, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/rpc", strings.NewReader(`<methodCall><methodName>aria2.getVersion</methodName><params></params></methodCall>`))
	req.Header.Set("Content-Type", "text/xml")
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("跨站 Origin 应 403，got %d", resp.StatusCode)
	}
}

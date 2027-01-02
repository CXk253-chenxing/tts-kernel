package aria2

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func dialWS(t *testing.T, base, origin string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(base, "http") + "/jsonrpc"
	opts := &websocket.DialOptions{}
	if origin != "" {
		opts.HTTPHeader = http.Header{"Origin": []string{origin}}
	}
	return websocket.Dial(ctx, url, opts)
}

func TestWebSocketJSONRPC(t *testing.T) {
	_, httpSrv := newTestServer(t, "")
	conn, _, err := dialWS(t, httpSrv.URL, "http://127.0.0.1:3000")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion"}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(req)); err != nil {
		t.Fatal(err)
	}
	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if typ != websocket.MessageText {
		t.Fatalf("type=%v", typ)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out["result"] == nil {
		t.Fatalf("unexpected response: %s", data)
	}
}

func TestWebSocketTokenAuth(t *testing.T) {
	_, httpSrv := newTestServer(t, "s3cret")
	conn, _, err := dialWS(t, httpSrv.URL, "")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// 无 token：Unauthorized
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion"}`))
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "Unauthorized") {
		t.Fatalf("应返回 Unauthorized: %s", data)
	}
	// 正确 token
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":"2","method":"aria2.getVersion","params":["token:s3cret"]}`))
	_, data, err = conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"result"`) {
		t.Fatalf("正确 token 应成功: %s", data)
	}
}

func TestWebSocketRejectsCrossOrigin(t *testing.T) {
	_, httpSrv := newTestServer(t, "")
	conn, resp, err := dialWS(t, httpSrv.URL, "https://evil.example")
	if err == nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
		t.Fatal("跨站 Origin 不应握手成功")
	}
	if resp != nil && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("跨站 Origin 应 403，got %d", resp.StatusCode)
	}
}

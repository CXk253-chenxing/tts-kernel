package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tts-kernel/internal/engine"
)

func newTestMCPServer(t *testing.T) (*mcpServer, *engine.Engine) {
	t.Helper()
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	return newMCPServer(eng, mcpServerConfig{}), eng
}

func TestMCPInitializeAndToolsList(t *testing.T) {
	srv, _ := newTestMCPServer(t)
	result, rpcErr := srv.handleRequest(mcpRequest{
		JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "initialize",
		Params: json.RawMessage(`{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test","version":"1"}}`),
	})
	if rpcErr != nil {
		t.Fatalf("initialize error: %+v", rpcErr)
	}
	m := result.(map[string]any)
	if m["protocolVersion"] != "2024-11-05" {
		t.Fatalf("protocolVersion=%v", m["protocolVersion"])
	}
	info := m["serverInfo"].(map[string]any)
	if info["name"] != "tts-kernel" || info["version"] != kernelVersion {
		t.Fatalf("serverInfo=%v", info)
	}
	listRes, rpcErr := srv.handleRequest(mcpRequest{JSONRPC: "2.0", ID: json.RawMessage(`2`), Method: "tools/list"})
	if rpcErr != nil {
		t.Fatalf("tools/list error: %+v", rpcErr)
	}
	tools := listRes.(map[string]any)["tools"].([]map[string]any)
	found := map[string]bool{}
	for _, tool := range tools {
		found[fmt.Sprint(tool["name"])] = true
	}
	for _, want := range []string{"download", "status", "wait", "control", "probe", "resolve", "bt", "verify", "extensions", "protocols", "config", "settings", "chunk_download", "chunk_download_config"} {
		if !found[want] {
			t.Errorf("tools/list 缺少 %s", want)
		}
	}
	// 未知工具返回 JSON-RPC 错误
	_, rpcErr = srv.handleRequest(mcpRequest{JSONRPC: "2.0", ID: json.RawMessage(`3`), Method: "tools/call", Params: json.RawMessage(`{"name":"no_such_tool","arguments":{}}`)})
	if rpcErr == nil || rpcErr.Code != -32602 {
		t.Fatalf("未知工具应返回 -32602，got %+v", rpcErr)
	}
	// 未知 method 返回 -32601；通知不产生响应
	if _, err := srv.handleRequest(mcpRequest{JSONRPC: "2.0", ID: json.RawMessage(`4`), Method: "no/such"}); err == nil || err.Code != -32601 {
		t.Fatalf("未知 method 应返回 -32601，got %+v", err)
	}
	if res, err := srv.handleRequest(mcpRequest{JSONRPC: "2.0", Method: "notifications/initialized"}); err != nil || res != nil {
		t.Fatalf("通知不应产生响应：%v %v", res, err)
	}
}

func TestMCPConfigTool(t *testing.T) {
	srv, _ := newTestMCPServer(t)
	call := func(args string) mcpToolResult {
		t.Helper()
		params, _ := json.Marshal(map[string]any{
			"name": "config", "arguments": json.RawMessage(args),
		})
		res, rpcErr := srv.handleRequest(mcpRequest{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "tools/call", Params: params})
		if rpcErr != nil {
			t.Fatalf("tools/call config rpc error: %+v", rpcErr)
		}
		return res.(mcpToolResult)
	}
	r := call(`{"action":"set","key":"connections","value":4}`)
	if r.IsError {
		t.Fatalf("config set 失败: %+v", r)
	}
	sc := r.StructuredContent.(map[string]any)
	eff := sc["effective"].(map[string]any)
	if eff["connections"] != 4 {
		t.Fatalf("connections 未生效: %v", eff)
	}
	r = call(`{"action":"toggle","key":"allowHTML"}`)
	if r.IsError || r.StructuredContent.(map[string]any)["effective"].(map[string]any)["allowHTML"] != true {
		t.Fatalf("toggle allowHTML 失败: %+v", r)
	}
	r = call(`{"action":"get"}`)
	if r.IsError || r.StructuredContent.(map[string]any)["settings"].(map[string]any)["allowHTML"] != true {
		t.Fatalf("config get 失败: %+v", r)
	}
	r = call(`{"action":"unset","key":"connections"}`)
	if r.IsError || r.StructuredContent.(map[string]any)["effective"].(map[string]any)["connections"] != 16 {
		t.Fatalf("unset connections 后应回退 16: %+v", r)
	}
	r = call(`{"action":"reset"}`)
	if r.IsError || len(r.StructuredContent.(map[string]any)["settings"].(map[string]any)) != 0 {
		t.Fatalf("config reset 失败: %+v", r)
	}
	for _, bad := range []string{
		`{"action":"set","key":"noSuchKey","value":1}`,
		`{"action":"set","key":"connections","value":100}`,
		`{"action":"toggle","key":"connections"}`,
		`{"action":"bogus"}`,
	} {
		r = call(bad)
		if !r.IsError {
			t.Errorf("非法 config 参数应报错: %s => %+v", bad, r)
		}
	}
}

func TestMCPDownloadStatusAndControl(t *testing.T) {
	payload := []byte(strings.Repeat("mcp-download-", 1000))
	srvHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng == "" {
			_, _ = w.Write(payload)
			return
		}
		var start, end int64
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil || start < 0 || end < start || end >= int64(len(payload)) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
	defer srvHTTP.Close()
	srv, _ := newTestMCPServer(t)
	dir := t.TempDir()
	params, _ := json.Marshal(map[string]any{
		"name": "download",
		"arguments": map[string]any{
			"url": srvHTTP.URL + "/file.bin", "dir": dir, "filename": "mcp.bin", "connections": 2, "waitMs": 15000,
		},
	})
	res, rpcErr := srv.handleRequest(mcpRequest{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "tools/call", Params: params})
	if rpcErr != nil {
		t.Fatalf("tools/call error: %+v", rpcErr)
	}
	tr, ok := res.(mcpToolResult)
	if !ok || tr.IsError {
		t.Fatalf("download 失败: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(dir, "mcp.bin"))
	if err != nil || string(got) != string(payload) {
		t.Fatalf("下载结果不对：err=%v len=%d", err, len(got))
	}
	// status 列表包含任务
	stRes, rpcErr := srv.handleRequest(mcpRequest{JSONRPC: "2.0", ID: json.RawMessage(`2`), Method: "tools/call", Params: json.RawMessage(`{"name":"status","arguments":{}}`)})
	if rpcErr != nil || stRes.(mcpToolResult).IsError {
		t.Fatalf("status 失败: %+v %+v", stRes, rpcErr)
	}
}

func TestMCPProbeResolveAndVerify(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body>share</body></html>`))
	}))
	defer page.Close()
	srv, _ := newTestMCPServer(t)
	// probe HTML
	pRes, rpcErr := srv.handleRequest(mcpRequest{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "tools/call", Params: json.RawMessage(fmt.Sprintf(`{"name":"probe","arguments":{"url":%q}}`, page.URL+"/page"))})
	if rpcErr != nil || pRes.(mcpToolResult).IsError {
		t.Fatalf("probe 失败: %+v %+v", pRes, rpcErr)
	}
	var summary engine.ProbeSummary
	b, _ := json.Marshal(pRes.(mcpToolResult).StructuredContent)
	_ = json.Unmarshal(b, &summary)
	if !summary.IsHTML || summary.Protocol != engine.ProtocolHTTP {
		t.Fatalf("probe 摘要异常: %+v", summary)
	}
	// resolve 分享页（无 yt-dlp 时应返回 sharePage=true 而非报错）
	spRes, rpcErr := srv.handleRequest(mcpRequest{JSONRPC: "2.0", ID: json.RawMessage(`2`), Method: "tools/call", Params: json.RawMessage(`{"name":"resolve","arguments":{"url":"https://pan.baidu.com/s/1abc"}}`)})
	if rpcErr != nil {
		t.Fatalf("resolve error: %+v", rpcErr)
	}
	var rr struct {
		SharePage bool `json:"sharePage"`
	}
	b, _ = json.Marshal(spRes.(mcpToolResult).StructuredContent)
	_ = json.Unmarshal(b, &rr)
	if !rr.SharePage {
		t.Fatalf("resolve 应标记 sharePage=true: %s", string(b))
	}
	// verify
	file := filepath.Join(t.TempDir(), "a.bin")
	if err := os.WriteFile(file, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("hello"))
	vRes, rpcErr := srv.handleRequest(mcpRequest{JSONRPC: "2.0", ID: json.RawMessage(`3`), Method: "tools/call", Params: json.RawMessage(fmt.Sprintf(`{"name":"verify","arguments":{"path":%q,"checksum":%q}}`, file, hex.EncodeToString(sum[:])))})
	if rpcErr != nil || vRes.(mcpToolResult).IsError {
		t.Fatalf("verify 失败: %+v %+v", vRes, rpcErr)
	}
}

// TestMCPRPCTool：MCP 工具也能按需启动/查看/停止 aria2 JSON-RPC 兼容端点。
func TestMCPRPCTool(t *testing.T) {
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	hub := newRPCHub(eng, t.TempDir())
	defer hub.stopAll()
	srv := newMCPServer(eng, mcpServerConfig{hub: hub})
	call := func(args string) mcpToolResult {
		t.Helper()
		params, _ := json.Marshal(map[string]any{"name": "rpc", "arguments": json.RawMessage(args)})
		res, rpcErr := srv.handleRequest(mcpRequest{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "tools/call", Params: params})
		if rpcErr != nil {
			t.Fatalf("tools/call rpc error: %+v", rpcErr)
		}
		return res.(mcpToolResult)
	}

	r := call(`{"action":"status"}`)
	if r.IsError {
		t.Fatalf("rpc status 失败: %+v", r)
	}
	if servers, _ := r.StructuredContent.(map[string]any)["servers"].([]map[string]any); len(servers) != 0 {
		t.Fatalf("初始应无端点: %v", servers)
	}

	// 非回环监听没有 secret 必须拒绝（fail-closed）
	r = call(`{"action":"start","listen":"0.0.0.0:0"}`)
	if !r.IsError {
		t.Fatalf("非回环无 secret 应被拒绝: %+v", r)
	}

	r = call(`{"action":"start","listen":"127.0.0.1:0","secret":"s3cret"}`)
	if r.IsError {
		t.Fatalf("rpc start 失败: %+v", r)
	}
	sc := r.StructuredContent.(map[string]any)
	server := sc["server"].(map[string]any)
	url, _ := server["url"].(string)
	listen, _ := server["listen"].(string)
	if url == "" || listen == "" {
		t.Fatalf("rpc start 缺少端点: %v", sc)
	}
	if _, leaked := server["secret"]; leaked {
		t.Fatalf("回执不应包含 secret: %v", server)
	}

	post := func(params string) map[string]any {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion","params":%s}`, params)
		resp, err := http.Post(url, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST rpc: %v", err)
		}
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode rpc: %v", err)
		}
		return out
	}
	if out := post(`["token:s3cret"]`); out["error"] != nil {
		t.Fatalf("带 token 的 aria2.getVersion 失败: %v", out["error"])
	}
	if out := post(`[]`); out["error"] == nil {
		t.Fatalf("无 token 应被拒绝: %v", out)
	}

	r = call(`{"action":"status"}`)
	if servers, _ := r.StructuredContent.(map[string]any)["servers"].([]map[string]any); len(servers) != 1 {
		t.Fatalf("status 应有 1 个端点: %v", r.StructuredContent)
	}

	stopArgs, _ := json.Marshal(map[string]any{"action": "stop", "listen": listen})
	r = call(string(stopArgs))
	if r.IsError {
		t.Fatalf("rpc stop 失败: %+v", r)
	}
	if servers, _ := r.StructuredContent.(map[string]any)["servers"].([]map[string]any); len(servers) != 0 {
		t.Fatalf("stop 后应无端点: %v", r.StructuredContent)
	}
	if _, err := http.Post(url, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion","params":["token:s3cret"]}`)); err == nil {
		t.Fatal("stop 后仍可连接")
	}
}

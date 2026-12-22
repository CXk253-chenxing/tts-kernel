package aria2

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"tts-kernel/internal/engine"
)

// 本地 Range 服务器，模拟一个 512KB 文件。
func rangeServer(t *testing.T, payload []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.WriteHeader(200)
			_, _ = w.Write(payload)
			return
		}
		var start, end int
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			start = 0
			end = len(payload) - 1
		}
		if end >= len(payload) || end < start {
			end = len(payload) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(206)
		_, _ = w.Write(payload[start : end+1])
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestServer(t *testing.T, secret string) (*Server, *httptest.Server) {
	t.Helper()
	var srv *Server
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{MaxConcurrent: 2}, func(ev engine.Event) {
		if srv != nil {
			srv.HandleEvent(ev)
		}
	})
	srv = NewServer(eng, Config{Secret: secret, StateDir: t.TempDir()})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	return srv, httpSrv
}

func call(t *testing.T, base, method string, params ...any) (map[string]any, error) {
	t.Helper()
	reqBody := map[string]any{"jsonrpc": "2.0", "id": "1", "method": method, "params": params}
	raw, _ := json.Marshal(reqBody)
	resp, err := http.Post(base+"/jsonrpc", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if e, ok := out["error"].(map[string]any); ok {
		return out, fmt.Errorf("%v: %v", e["code"], e["message"])
	}
	return out, nil
}

func waitStatus(t *testing.T, base, gid, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		out, err := call(t, base, "aria2.tellStatus", gid)
		if err != nil {
			t.Fatalf("tellStatus: %v", err)
		}
		res := out["result"].(map[string]any)
		if res["status"] == want {
			return res
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for status %s (gid %s)", want, gid)
	return nil
}

func TestAria2AddUriAndStatus(t *testing.T) {
	payload := bytes.Repeat([]byte{0x42}, 512*1024)
	srv := rangeServer(t, payload)
	_, httpSrv := newTestServer(t, "")
	base := httpSrv.URL
	dir := t.TempDir()

	out, err := call(t, base, "aria2.addUri", []string{srv.URL + "/file.bin"}, map[string]any{
		"dir": dir, "out": "hello.bin", "split": "4", "max-connection-per-server": "4",
	})
	if err != nil {
		t.Fatalf("addUri: %v", err)
	}
	gid, ok := out["result"].(string)
	if !ok || len(gid) != 16 {
		t.Fatalf("unexpected gid: %v", out["result"])
	}
	res := waitStatus(t, base, gid, "complete")
	if res["totalLength"] != fmt.Sprint(len(payload)) {
		t.Fatalf("totalLength = %v", res["totalLength"])
	}
	if res["completedLength"] != fmt.Sprint(len(payload)) {
		t.Fatalf("completedLength = %v", res["completedLength"])
	}
	if res["dir"] != dir {
		t.Fatalf("dir = %v", res["dir"])
	}
	files := res["files"].([]any)
	f := files[0].(map[string]any)
	if f["path"] != dir+"/hello.bin" {
		t.Fatalf("file path = %v", f["path"])
	}
	// 已完成后 tellActive 不含它、tellStopped 含它
	act, _ := call(t, base, "aria2.tellActive")
	if len(act["result"].([]any)) != 0 {
		t.Fatalf("tellActive should be empty: %v", act["result"])
	}
	stopped, _ := call(t, base, "aria2.tellStopped", 0, 10)
	if len(stopped["result"].([]any)) != 1 {
		t.Fatalf("tellStopped = %v", stopped["result"])
	}
	// getOption / getGlobalStat / getVersion / listMethods
	opt, _ := call(t, base, "aria2.getOption", gid)
	om := opt["result"].(map[string]any)
	if om["out"] != "hello.bin" {
		t.Fatalf("getOption out = %v", om["out"])
	}
	stat, _ := call(t, base, "aria2.getGlobalStat")
	gs := stat["result"].(map[string]any)
	if gs["numStopped"] != "1" {
		t.Fatalf("getGlobalStat = %v", gs)
	}
	ver, _ := call(t, base, "aria2.getVersion")
	if ver["result"].(map[string]any)["version"] == "" {
		t.Fatalf("getVersion empty")
	}
	lm, _ := call(t, base, "system.listMethods")
	if len(lm["result"].([]any)) < 10 {
		t.Fatalf("listMethods too short")
	}
	// removeDownloadResult 后任务消失
	if _, err := call(t, base, "aria2.removeDownloadResult", gid); err != nil {
		t.Fatalf("removeDownloadResult: %v", err)
	}
	if _, err := call(t, base, "aria2.tellStatus", gid); err == nil {
		t.Fatalf("tellStatus after remove should fail")
	}
}

func TestAria2SecretAuth(t *testing.T) {
	_, httpSrv := newTestServer(t, "s3cret")
	base := httpSrv.URL
	if _, err := call(t, base, "aria2.getVersion"); err == nil || !strings.Contains(err.Error(), "Unauthorized") {
		t.Fatalf("expected Unauthorized without token, got %v", err)
	}
	if _, err := call(t, base, "aria2.getVersion", "token:wrong"); err == nil {
		t.Fatalf("expected Unauthorized with wrong token")
	}
	if _, err := call(t, base, "aria2.getVersion", "token:s3cret"); err != nil {
		t.Fatalf("valid token failed: %v", err)
	}
}

func TestAria2PauseUnpauseRemoveAndMulticall(t *testing.T) {
	payload := bytes.Repeat([]byte{0x11}, 1024*1024)
	srv := rangeServer(t, payload)
	_, httpSrv := newTestServer(t, "")
	base := httpSrv.URL
	dir := t.TempDir()
	out, err := call(t, base, "aria2.addUri", []string{srv.URL + "/big.bin"}, map[string]any{"dir": dir})
	if err != nil {
		t.Fatalf("addUri: %v", err)
	}
	gid := out["result"].(string)
	if _, err := call(t, base, "aria2.pause", gid); err != nil {
		t.Fatalf("pause: %v", err)
	}
	waitStatus(t, base, gid, "paused")
	if _, err := call(t, base, "aria2.unpause", gid); err != nil {
		t.Fatalf("unpause: %v", err)
	}
	if _, err := call(t, base, "aria2.remove", gid); err != nil {
		t.Fatalf("remove: %v", err)
	}
	res := waitStatus(t, base, gid, "removed")
	if res["status"] != "removed" {
		t.Fatalf("status = %v", res["status"])
	}
	// system.multicall
	mc, err := call(t, base, "system.multicall", []map[string]any{
		{"methodName": "aria2.getVersion", "params": []any{}},
		{"methodName": "aria2.getGlobalStat", "params": []any{}},
	})
	if err != nil {
		t.Fatalf("multicall: %v", err)
	}
	arr := mc["result"].([]any)
	if len(arr) != 2 {
		t.Fatalf("multicall result = %v", arr)
	}
}

func TestAria2AddMetalinkAndChecksum(t *testing.T) {
	payload := bytes.Repeat([]byte{0x33}, 64*1024)
	srv := rangeServer(t, payload)
	_, httpSrv := newTestServer(t, "")
	base := httpSrv.URL
	dir := t.TempDir()
	// sha-256 of payload
	meta := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink"><files><file name="m.bin"><size>%d</size><hash type="sha-256">%s</hash><url priority="1">%s/m.bin</url></file></files></metalink>`,
		len(payload), sha256Hex(payload), srv.URL)
	enc := base64.StdEncoding.EncodeToString([]byte(meta))
	out, err := call(t, base, "aria2.addMetalink", enc, map[string]any{"dir": dir})
	if err != nil {
		t.Fatalf("addMetalink: %v", err)
	}
	gids := out["result"].([]any)
	if len(gids) != 1 {
		t.Fatalf("gids = %v", gids)
	}
	res := waitStatus(t, base, gids[0].(string), "complete")
	if res["files"].([]any)[0].(map[string]any)["path"] != dir+"/m.bin" {
		t.Fatalf("path = %v", res["files"])
	}
}

func sha256Hex(b []byte) string {
	h := sha256Sum(b)
	return h
}

// addUri 走的是与 NDJSON 相同的引擎分发：非 HTTP 协议（HLS）也应可用。
func TestAria2AddUriHLS(t *testing.T) {
	seg0 := bytes.Repeat([]byte{0x61}, 2048)
	seg1 := bytes.Repeat([]byte{0x62}, 2048)
	var base string
	mux := http.NewServeMux()
	mux.HandleFunc("/v.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:4,\n%s/s0.ts\n#EXTINF:4,\n%s/s1.ts\n#EXT-X-ENDLIST\n", base, base)
	})
	mux.HandleFunc("/s0.ts", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(seg0) })
	mux.HandleFunc("/s1.ts", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(seg1) })
	hlsSrv := httptest.NewServer(mux)
	defer hlsSrv.Close()
	base = hlsSrv.URL

	_, httpSrv := newTestServer(t, "")
	httpBase := httpSrv.URL
	dir := t.TempDir()
	out, err := call(t, httpBase, "aria2.addUri", []string{base + "/v.m3u8"}, map[string]any{"dir": dir, "out": "hls.ts"})
	if err != nil {
		t.Fatalf("addUri HLS: %v", err)
	}
	gid := out["result"].(string)
	res := waitStatus(t, httpBase, gid, "complete")
	if res["totalLength"] != fmt.Sprint(len(seg0)+len(seg1)) {
		t.Fatalf("HLS totalLength = %v", res["totalLength"])
	}
	got, rerr := os.ReadFile(dir + "/hls.ts")
	if rerr != nil {
		t.Fatalf("read output: %v", rerr)
	}
	if !bytes.Equal(got, append(append([]byte{}, seg0...), seg1...)) {
		t.Fatalf("HLS output mismatch (len %d)", len(got))
	}
}

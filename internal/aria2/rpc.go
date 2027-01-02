// Package aria2 提供 aria2 JSON-RPC 兼容层（HTTP 服务，与 NDJSON over stdio 互不干扰）。
//
// 启动方式：
//   - `tts-kernel rpc` 独立进程；
//   - `tts-kernel mcp` 的 rpc 工具（别名 aria2 / chunk_download_rpc）；
//   - `tts-kernel serve` 的 rpc-start / rpc-status / rpc-stop op（插件 chunk_download_rpc）。
//
// 默认监听 127.0.0.1:6800（路径 /jsonrpc）；所有入口（独立 rpc 进程、MCP/NDJSON 按需启停）都在启动阶段
// 强制要求：非回环监听必须配置 secret（fail-closed），拒绝“无鉴权的控制面暴露到局域网/公网”。
// 安全加固：只允许回环 Origin、非回环监听必须有 secret 且每个请求必须带 token（Host 头永远不能让请求
// 跳过 token 校验，也不用来判断连接来源）、JSONP 回调名校验，以及未设 secret 的回环监听对非回环 Host /
// Sec-Fetch-Site: cross-site 的拦截（专门防浏览器 DNS rebinding 借无 Origin 的 GET/JSONP 打本地控制面）。
package aria2

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"tts-kernel/internal/engine"
)

// Config 是 RPC 服务的配置。
type Config struct {
	Listen      string // 默认 127.0.0.1:6800
	Secret      string // aria2 的 --rpc-secret；空则不校验 token
	Version     string // aria2.getVersion 返回的版本号（兼容客户端）
	StateDir    string // 本地 .torrent 临时文件存放目录（为空则用系统临时目录）
	SaveSession string // aria2 --save-session 文件路径（aria2.saveSession 写入未结束任务；空则报错）
}

// Server 是 aria2 JSON-RPC 兼容服务。
type Server struct {
	eng     *engine.Engine
	cfg     Config
	mu      sync.Mutex
	speeds  map[string]float64 // taskID → 最近一次 progress 事件的 speed
	started time.Time
	session string

	shutdownOnce sync.Once
	shutdownFn   func()
}

// NewServer 创建 RPC 服务并登记已有任务。
func NewServer(eng *engine.Engine, cfg Config) *Server {
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:6800"
	}
	if cfg.Version == "" {
		cfg.Version = "1.37.0"
	}
	s := &Server{eng: eng, cfg: cfg, speeds: map[string]float64{}, started: time.Now(),
		session: fmt.Sprintf("tts-kernel-%d", time.Now().UnixNano())}
	for _, v := range eng.ListViews() {
		_ = v
	}
	return s
}

// SetShutdown 设置 aria2.shutdown / forceShutdown 的停服回调。
func (s *Server) SetShutdown(fn func()) { s.shutdownFn = fn }

// HandleEvent 由引擎事件回调调用，用来记录实时速度（tellStatus 的 downloadSpeed）。
func (s *Server) HandleEvent(ev engine.Event) {
	if ev.ID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch ev.Type {
	case "progress":
		s.speeds[ev.ID] = ev.Speed
	case "state":
		if ev.Status == engine.StatusCompleted || ev.Status == engine.StatusFailed || ev.Status == engine.StatusCanceled {
			s.speeds[ev.ID] = 0
		}
	}
}

// ---------------- JSON-RPC 基础 ----------------

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcRequest struct {
	JSONRPC string            `json:"jsonrpc"`
	ID      json.RawMessage   `json:"id,omitempty"`
	Method  string            `json:"method"`
	Params  []json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func rpcErr(code int, msg string) *rpcError { return &rpcError{Code: code, Message: msg} }

// Handler 返回 HTTP handler（POST /jsonrpc，兼容 GET 查询参数与 JSONP）。
func (s *Server) Handler() http.Handler {
	dispatch := func(w http.ResponseWriter, r *http.Request) {
		if isWebSocketUpgrade(r) {
			s.handleWebSocket(w, r)
			return
		}
		// XML-RPC：aria2 兼容端点 POST /rpc（Content-Type: text/xml）
		if r.Method == http.MethodPost && (r.URL.Path == "/rpc" || strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "text/xml") || strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/xml")) {
			s.handleXMLRPC(w, r)
			return
		}
		s.handleHTTP(w, r)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/jsonrpc", dispatch)
	mux.HandleFunc("/rpc", dispatch)
	mux.HandleFunc("/", dispatch)
	return mux
}

// isLoopbackHostport 判断 Host/Host:port 是否指向回环地址。
func isLoopbackHostport(hostport string) bool {
	host := strings.TrimSpace(hostport)
	if host == "" {
		return false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isLoopbackOrigin 判断 Origin 头是否来自回环源（防浏览器跨站调用本地 RPC）。
func isLoopbackOrigin(origin string) bool {
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || u.Host == "" {
		return false
	}
	return isLoopbackHostport(u.Host)
}

// isLoopbackRemote 判断真实连接来源地址（r.RemoteAddr，由内核根据 TCP 连接填充，客户端不可伪造）
// 是否为回环地址。不能拿客户端可控的 Host 头当连接来源认证。
func isLoopbackRemote(remoteAddr string) bool {
	host := strings.TrimSpace(remoteAddr)
	if host == "" {
		return false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// listenerIsLoopback 判断实际绑定的监听器是否只监听回环地址（按 ln.Addr() 判断，而不是配置字符串）。
func listenerIsLoopback(ln net.Listener) bool {
	if ln == nil || ln.Addr() == nil {
		return false
	}
	if ta, ok := ln.Addr().(*net.TCPAddr); ok {
		return ta.IP != nil && ta.IP.IsLoopback()
	}
	return isLoopbackHostport(ln.Addr().String())
}

// ServeRejectsNonLoopbackWithoutSecret 在 Serve 之前做 fail-closed 校验：
// 非回环监听 + 空 secret 直接拒绝（返回可读错误），避免无鉴权的下载控制面暴露到网络。
func (s *Server) validateListener(ln net.Listener) error {
	if s.cfg.Secret == "" && !listenerIsLoopback(ln) {
		return fmt.Errorf("aria2 rpc: 非回环监听 %s 必须配置 secret（--rpc-secret 风格；空 secret 只允许回环监听）", ln.Addr().String())
	}
	return nil
}

// rawQueryMentionsJSONP 判断原始查询串中「畸形（含裸 ';' 或非法 % 转义）的 &
// 分段」里是否出现 jsoncallback。用于 url.ParseQuery 失败时决定拒绝语义：畸形段
// 涉及回调名返回 403 invalid jsoncallback，否则按一般畸形查询 400（不因其它
// 合法 jsoncallback 参数而误判）。
func rawQueryMentionsJSONP(raw string) bool {
	for _, seg := range strings.Split(raw, "&") {
		if strings.ContainsAny(seg, ";%") && strings.Contains(seg, "jsoncallback") {
			return true
		}
	}
	return false
}

func (s *Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		// 只允许回环 Origin（浏览器跨站请求一律拒绝，防网页 CSRF 调用本地 RPC）
		if !isLoopbackOrigin(origin) {
			http.Error(w, "forbidden: cross-origin request", http.StatusForbidden)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "Origin")
	}
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
	// 未配置 secret（通常为本机回环监听）时，拒绝非回环 Host 与浏览器跨站请求：
	// 这是针对 DNS rebinding 的防护——恶意页面通过把 evil.example 解析到 127.0.0.1，可在不携带 Origin 的
	// GET/JSONP（<script src>）下调用 addUri/remove/shutdown 并跨域读响应。Host 检查在这里只用于拦截
	// 非本机域名访问无鉴权端点，绝不用来放行或跳过 token 校验（下方 dispatch 仅按 Secret 鉴权）。
	// 配置 secret 后鉴权完全依赖 token，与 Host 无关（伪造 Host: 127.0.0.1 也不能免 token）。
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		http.Error(w, "forbidden: cross-site request requires --rpc-secret", http.StatusForbidden)
		return
	}
	if s.cfg.Secret == "" && r.Host != "" && !isLoopbackHostport(r.Host) {
		http.Error(w, "forbidden: non-loopback Host requires --rpc-secret", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// 一次性解析查询串并检查错误：url.ParseQuery 遇到裸 ";" 会把整段静默丢弃
	// （r.URL.Query() 忽略 error），导致 `jsoncallback=alert(1);` 被当作没有
	// jsoncallback 而绕过 403 校验。畸形查询串直接拒绝，避免「静默丢参数」；
	// 若畸形段本身涉及 jsoncallback，按非法回调 403 处理。
	query, qerr := url.ParseQuery(r.URL.RawQuery)
	if qerr != nil {
		if rawQueryMentionsJSONP(r.URL.RawQuery) {
			http.Error(w, "forbidden: invalid jsoncallback", http.StatusForbidden)
		} else {
			http.Error(w, "bad request: invalid query", http.StatusBadRequest)
		}
		return
	}
	jsonp := query.Get("jsoncallback")
	if jsonp != "" {
		// JSONP 回调名必须是合法标识符，且只允许回环访问（防 XSS/跨站读取）
		ok := len(jsonp) <= 64
		for _, c := range jsonp {
			if !(c == '_' || c == '$' || c == '.' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
				ok = false
				break
			}
		}
		// JSONP 只允许真实回环连接（r.RemoteAddr），不用客户端可伪造的 Host 头判断。
		if !ok || !isLoopbackRemote(r.RemoteAddr) {
			http.Error(w, "forbidden: invalid jsoncallback", http.StatusForbidden)
			return
		}
	}
	writeJSON := func(v any) {
		raw, _ := json.Marshal(v)
		if jsonp != "" {
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			_, _ = w.Write([]byte(jsonp + "(" + string(raw) + ")"))
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(raw)
	}
	if r.Method == http.MethodGet {
		method := query.Get("method")
		if method == "" {
			writeJSON(rpcResponse{JSONRPC: "2.0", Error: rpcErr(-32600, "Invalid Request")})
			return
		}
		var params []json.RawMessage
		if rawParams := query.Get("params"); rawParams != "" {
			_ = json.Unmarshal([]byte(rawParams), &params)
		}
		id := json.RawMessage(`"` + strings.ReplaceAll(query.Get("id"), `"`, "") + `"`)
		if query.Get("id") == "" {
			id = json.RawMessage("1")
		}
		writeJSON(s.dispatch(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}))
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		writeJSON(rpcResponse{JSONRPC: "2.0", Error: rpcErr(-32700, "Parse error")})
		return
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		writeJSON(rpcResponse{JSONRPC: "2.0", Error: rpcErr(-32600, "Invalid Request")})
		return
	}
	if trimmed[0] == '[' {
		var batch []rpcRequest
		if err := json.Unmarshal(body, &batch); err != nil {
			writeJSON(rpcResponse{JSONRPC: "2.0", Error: rpcErr(-32700, "Parse error")})
			return
		}
		out := make([]rpcResponse, 0, len(batch))
		for _, req := range batch {
			if len(req.ID) == 0 {
				s.dispatch(req) // 通知：不返回响应
				continue
			}
			out = append(out, s.dispatch(req))
		}
		if len(out) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(out)
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(rpcResponse{JSONRPC: "2.0", Error: rpcErr(-32700, "Parse error")})
		return
	}
	resp := s.dispatch(req)
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(resp)
}

// dispatch 处理单个 JSON-RPC 请求。
func (s *Server) dispatch(req rpcRequest) rpcResponse {
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	params := req.Params
	// aria2 约定：配置 --rpc-secret 后，第一个参数必须是 "token:<secret>"
	if s.cfg.Secret != "" {
		if len(params) == 0 {
			resp.Error = rpcErr(1, "Unauthorized")
			return resp
		}
		got := rawString(params[0])
		want := "token:" + s.cfg.Secret
		// 常量时间比较，避免逐字节比较在前缀不匹配处提前返回而泄露 secret 前缀。
		// （长度不同时 ConstantTimeCompare 直接返回 0：仅泄露长度，不泄露内容。）
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			resp.Error = rpcErr(1, "Unauthorized")
			return resp
		}
		params = params[1:]
	}
	result, rerr := s.call(req.Method, params)
	if rerr != nil {
		resp.Error = rerr
		return resp
	}
	resp.Result = result
	return resp
}

func rawString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return strings.Trim(string(raw), `"`)
}

// ---------------- GID 映射 ----------------

func gidFor(taskID string) string {
	sum := sha256.Sum256([]byte(taskID))
	return hex.EncodeToString(sum[:8])
}

// resolveGID 把 aria2 gid 映射回内核 taskID；找不到返回 ""。
func (s *Server) resolveGID(gid string) (string, bool) {
	for _, v := range s.eng.ListViews() {
		if gidFor(v.ID) == gid {
			return v.ID, true
		}
	}
	return "", false
}

func (s *Server) findView(gid string) (engine.TaskView, bool) {
	id, ok := s.resolveGID(gid)
	if !ok {
		return engine.TaskView{}, false
	}
	for _, v := range s.eng.ListViews() {
		if v.ID == id {
			return v, true
		}
	}
	return engine.TaskView{}, false
}

// ---------------- 状态映射 ----------------

func ariaStatus(st engine.Status) string {
	switch st {
	case engine.StatusDownloading:
		return "active"
	case engine.StatusQueued:
		return "waiting"
	case engine.StatusPaused:
		return "paused"
	case engine.StatusCompleted:
		return "complete"
	case engine.StatusFailed:
		return "error"
	case engine.StatusCanceled:
		return "removed"
	}
	return "waiting"
}

func (s *Server) speedOf(taskID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(s.speeds[taskID])
}

func statusObject(v engine.TaskView, keys []string, speed int64) map[string]any {
	st := ariaStatus(v.Status)
	done := v.Done
	if done == 0 && v.Status == engine.StatusCompleted {
		done = v.Total
	}
	if done < 0 {
		done = 0
	}
	dir := v.Dir
	name := v.Name
	if name == "" {
		name = "download.bin"
	}
	fullPath := filepath.Join(dir, name)
	errorCode := "0"
	errorMessage := ""
	if v.Status == engine.StatusFailed {
		errorCode = "1"
		errorMessage = v.Error
		low := strings.ToLower(v.Error)
		if strings.Contains(low, "checksum") || strings.Contains(low, "sha256") || strings.Contains(low, "sha-256") {
			errorCode = "32"
		}
	}
	uris := []map[string]any{{"uri": v.URL, "status": "used"}}
	for _, m := range v.Mirrors {
		uris = append(uris, map[string]any{"uri": m, "status": "waiting"})
	}
	files := []map[string]any{{
		"index":           "1",
		"path":            fullPath,
		"length":          strconv.FormatInt(v.Total, 10),
		"completedLength": strconv.FormatInt(done, 10),
		"selected":        "true",
		"uris":            uris,
	}}
	if len(v.Files) > 0 {
		files = files[:0]
		for i, f := range v.Files {
			files = append(files, map[string]any{
				"index": strconv.Itoa(i + 1), "path": f, "length": strconv.FormatInt(v.Total, 10),
				"completedLength": strconv.FormatInt(done, 10), "selected": "true", "uris": uris,
			})
		}
	}
	conns := v.Options.Connections
	if conns <= 0 {
		conns = 8
	}
	pieceLength := int64(1 << 20)
	if v.Total > 0 && v.Total < pieceLength {
		pieceLength = v.Total
	}
	numPieces := int64(1)
	if pieceLength > 0 && v.Total > 0 {
		numPieces = (v.Total + pieceLength - 1) / pieceLength
	}
	out := map[string]any{
		"gid":                    gidFor(v.ID),
		"status":                 st,
		"totalLength":            strconv.FormatInt(v.Total, 10),
		"completedLength":        strconv.FormatInt(done, 10),
		"uploadLength":           "0",
		"downloadSpeed":          strconv.FormatInt(speed, 10),
		"uploadSpeed":            "0",
		"connections":            strconv.Itoa(conns),
		"numPieces":              strconv.FormatInt(numPieces, 10),
		"pieceLength":            strconv.FormatInt(pieceLength, 10),
		"dir":                    dir,
		"files":                  files,
		"errorCode":              errorCode,
		"errorMessage":           errorMessage,
		"seeder":                 "false",
		"verifiedLength":         "0",
		"verifyIntegrityPending": "false",
		"belongsTo":              "",
		"followedBy":             []string{},
		"following":              "",
	}
	if v.Protocol != "" {
		out["protocol"] = v.Protocol
	}
	if len(keys) > 0 {
		filtered := make(map[string]any, len(keys))
		for _, k := range keys {
			if val, ok := out[k]; ok {
				filtered[k] = val
			}
		}
		return filtered
	}
	return out
}

// ---------------- 参数解析 ----------------

func parseSize(s string) int64 {
	s = strings.TrimSpace(strings.ToUpper(s))
	if s == "" {
		return 0
	}
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "K"), strings.HasSuffix(s, "KB"), strings.HasSuffix(s, "KIB"):
		mult = 1 << 10
	case strings.HasSuffix(s, "M"), strings.HasSuffix(s, "MB"), strings.HasSuffix(s, "MIB"):
		mult = 1 << 20
	case strings.HasSuffix(s, "G"), strings.HasSuffix(s, "GB"), strings.HasSuffix(s, "GIB"):
		mult = 1 << 30
	}
	digits := strings.TrimRight(s, "KMGIB")
	n, err := strconv.ParseFloat(strings.TrimSpace(digits), 64)
	if err != nil {
		return 0
	}
	return int64(n * float64(mult))
}

func normalizeChecksum(v string) string {
	// aria2: "sha-256=<hex>" / "sha-1=<hex>" / "md5=<hex>"
	algo, val, ok := strings.Cut(strings.TrimSpace(v), "=")
	if !ok {
		return v
	}
	algo = strings.ToLower(strings.TrimSpace(algo))
	algo = strings.ReplaceAll(algo, "-", "")
	return algo + ":" + strings.TrimSpace(val)
}

func optionsFromAria2(raw map[string]any) (engine.Options, bool) {
	var o engine.Options
	pause := false
	if raw == nil {
		return o, pause
	}
	str := func(key string) string {
		if v, ok := raw[key]; ok {
			switch t := v.(type) {
			case string:
				return t
			case float64:
				return strconv.FormatInt(int64(t), 10)
			}
		}
		return ""
	}
	if v := str("dir"); v != "" {
		o.Dir = v
	}
	if v := str("out"); v != "" {
		o.Name = v
	}
	if v := str("split"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			o.Connections = n
		}
	}
	if v := str("max-connection-per-server"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			if o.Connections == 0 || n < o.Connections {
				o.Connections = n
			}
		}
	}
	if v := str("min-split-size"); v != "" {
		if n := parseSize(v); n > 0 {
			o.MinSegmentSize = n
		}
	}
	if v := str("max-download-limit"); v != "" {
		o.SpeedLimit = parseSize(v)
	}
	if v := str("user-agent"); v != "" {
		o.UserAgent = v
	}
	if v := str("checksum"); v != "" {
		o.Checksum = normalizeChecksum(v)
		o.SHA256 = ""
	}
	if v := str("all-proxy"); v != "" {
		o.Proxy = v
	}
	if v := str("pause"); v == "true" {
		pause = true
	}
	headers := map[string]string{}
	if v := str("referer"); v != "" {
		headers["Referer"] = v
	}
	if arr, ok := raw["header"].([]any); ok {
		for _, item := range arr {
			if line, ok := item.(string); ok {
				if k, val, ok := strings.Cut(line, ":"); ok {
					headers[strings.TrimSpace(k)] = strings.TrimSpace(val)
				}
			}
		}
	}
	if len(headers) > 0 {
		o.Headers = headers
	}
	if arr, ok := raw["bt-peers"].([]any); ok {
		for _, item := range arr {
			if peer, ok := item.(string); ok && strings.TrimSpace(peer) != "" {
				o.BTPeers = append(o.BTPeers, strings.TrimSpace(peer))
			}
		}
	} else if v := str("bt-peers"); v != "" {
		for _, peer := range strings.Split(v, ",") {
			if peer = strings.TrimSpace(peer); peer != "" {
				o.BTPeers = append(o.BTPeers, peer)
			}
		}
	}
	if v := str("ssh-host-key"); v != "" {
		o.SSHHostKey = v
	}
	if v := str("ssh-known-hosts"); v != "" {
		o.SSHKnownHosts = v
	}
	if v := str("ssh-insecure-ignore-host-key"); v == "true" {
		o.SSHInsecureIgnoreHostKey = true
	}
	if v := str("seed-time"); v != "" && v != "0" {
		// aria2 的 seed-time 是分钟；映射到内核的 BTSeedTimeMs（毫秒）
		if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 {
			o.BTSeed = true
			o.BTSeedTimeMs = int64(n * 60 * 1000)
		}
	}
	return o, pause
}

func stringSlice(raw json.RawMessage) []string {
	var arr []string
	if json.Unmarshal(raw, &arr) == nil {
		return arr
	}
	return nil
}

func keysParam(raw json.RawMessage) []string {
	var arr []string
	if len(raw) > 0 && json.Unmarshal(raw, &arr) == nil {
		return arr
	}
	return nil
}

func objectParam(raw json.RawMessage) map[string]any {
	var m map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &m)
	}
	return m
}

// ---------------- 方法分发 ----------------

func (s *Server) call(method string, params []json.RawMessage) (any, *rpcError) {
	arg := func(i int) json.RawMessage {
		if i < len(params) {
			return params[i]
		}
		return nil
	}
	switch method {
	case "aria2.getVersion":
		return map[string]any{
			"version":         s.cfg.Version,
			"enabledFeatures": []string{"BitTorrent", "HTTPS", "Metalink"},
		}, nil

	case "aria2.addUri":
		urls := stringSlice(arg(0))
		if len(urls) == 0 {
			return nil, rpcErr(-32602, "addUri: urls is required")
		}
		opts, pause := optionsFromAria2(objectParam(arg(1)))
		if len(urls) > 1 {
			opts.Mirrors = append(opts.Mirrors, urls[1:]...)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		tasks, err := s.eng.AddAuto(ctx, urls[0], opts)
		if err != nil {
			return nil, rpcErr(1, err.Error())
		}
		if len(tasks) == 0 {
			return nil, rpcErr(1, "addUri: no task created")
		}
		if pause {
			_ = s.eng.Pause(tasks[0].ID)
		}
		return gidFor(tasks[0].ID), nil

	case "aria2.addTorrent":
		raw := rawString(arg(0))
		if raw == "" {
			return nil, rpcErr(-32602, "addTorrent: torrent is required")
		}
		data, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			data, err = base64.RawStdEncoding.DecodeString(raw)
		}
		if err != nil {
			return nil, rpcErr(1, "addTorrent: invalid base64: "+err.Error())
		}
		dir := s.cfg.StateDir
		if dir == "" {
			dir = os.TempDir()
		}
		tdir := filepath.Join(dir, "rpc-torrents")
		if err := os.MkdirAll(tdir, 0o700); err != nil {
			return nil, rpcErr(1, err.Error())
		}
		sum := sha256.Sum256(data)
		path := filepath.Join(tdir, hex.EncodeToString(sum[:8])+".torrent")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return nil, rpcErr(1, err.Error())
		}
		opts, pause := optionsFromAria2(objectParam(arg(2)))
		if uris := stringSlice(arg(1)); len(uris) > 0 {
			opts.Mirrors = append(opts.Mirrors, uris...)
		}
		task, err := s.eng.Add(path, opts)
		if err != nil {
			return nil, rpcErr(1, err.Error())
		}
		if pause {
			_ = s.eng.Pause(task.ID)
		}
		return gidFor(task.ID), nil

	case "aria2.addMetalink":
		raw := rawString(arg(0))
		if raw == "" {
			return nil, rpcErr(-32602, "addMetalink: metalink is required")
		}
		data, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			data, err = base64.RawStdEncoding.DecodeString(raw)
		}
		if err != nil {
			return nil, rpcErr(1, "addMetalink: invalid base64: "+err.Error())
		}
		files, err := engine.ParseMetalink(data)
		if err != nil {
			return nil, rpcErr(1, err.Error())
		}
		baseOpts, pause := optionsFromAria2(objectParam(arg(1)))
		gids := make([]string, 0, len(files))
		for _, f := range files {
			o := baseOpts
			if o.Name == "" {
				o.Name = f.Name
			}
			if o.SHA256 == "" && o.Checksum == "" {
				o.SHA256 = f.Hashes["sha-256"]
			}
			if len(f.URLs) > 1 {
				o.Mirrors = append(append([]string{}, o.Mirrors...), f.URLs[1:]...)
			}
			task, aerr := s.eng.Add(f.URLs[0], o)
			if aerr != nil {
				return nil, rpcErr(1, aerr.Error())
			}
			if pause {
				_ = s.eng.Pause(task.ID)
			}
			gids = append(gids, gidFor(task.ID))
		}
		return gids, nil

	case "aria2.tellStatus":
		gid := rawString(arg(0))
		v, ok := s.findView(gid)
		if !ok {
			return nil, rpcErr(1, fmt.Sprintf("GID#%s is not found", gid))
		}
		return statusObject(v, keysParam(arg(1)), s.speedOf(v.ID)), nil

	case "aria2.tellActive":
		keys := keysParam(arg(0))
		out := []map[string]any{}
		for _, v := range s.eng.ListViews() {
			if v.Status == engine.StatusDownloading {
				out = append(out, statusObject(v, keys, s.speedOf(v.ID)))
			}
		}
		return out, nil

	case "aria2.tellWaiting":
		keys := keysParam(arg(2))
		all := []engine.TaskView{}
		for _, v := range s.eng.ListViews() {
			if v.Status == engine.StatusQueued || v.Status == engine.StatusPaused {
				all = append(all, v)
			}
		}
		return s.sliceStatus(all, arg(0), arg(1), keys), nil

	case "aria2.tellStopped":
		keys := keysParam(arg(2))
		all := []engine.TaskView{}
		for _, v := range s.eng.ListViews() {
			if v.Status == engine.StatusCompleted || v.Status == engine.StatusFailed || v.Status == engine.StatusCanceled {
				all = append(all, v)
			}
		}
		return s.sliceStatus(all, arg(0), arg(1), keys), nil

	case "aria2.getOption":
		gid := rawString(arg(0))
		v, ok := s.findView(gid)
		if !ok {
			return nil, rpcErr(1, fmt.Sprintf("GID#%s is not found", gid))
		}
		return optionObject(v), nil

	case "aria2.changeOption":
		gid := rawString(arg(0))
		id, ok := s.resolveGID(gid)
		if !ok {
			return nil, rpcErr(1, fmt.Sprintf("GID#%s is not found", gid))
		}
		opts := objectParam(arg(1))
		if raw, ok := opts["max-download-limit"]; ok {
			var rate int64
			switch t := raw.(type) {
			case string:
				rate = parseSize(t)
			case float64:
				rate = int64(t)
			}
			if err := s.eng.SetTaskRate(id, rate); err != nil {
				return nil, rpcErr(1, err.Error())
			}
		}
		if raw, ok := opts["pause"]; ok {
			if fmt.Sprint(raw) == "true" {
				if err := s.eng.Pause(id); err != nil {
					return nil, rpcErr(1, err.Error())
				}
			}
		}
		return "OK", nil

	case "aria2.getGlobalOption":
		return map[string]any{
			"dir":                        "",
			"max-concurrent-downloads":   strconv.Itoa(s.eng.MaxConcurrent()),
			"max-overall-download-limit": strconv.FormatInt(s.eng.GlobalRate(), 10),
			"max-overall-upload-limit":   "0",
			"max-connection-per-server":  "16",
			"min-split-size":             "1M",
			"seed-ratio":                 "1.0",
			"continue":                   "true",
			"auto-file-renaming":         "true",
			"allow-overwrite":            "false",
		}, nil

	case "aria2.changeGlobalOption":
		opts := objectParam(arg(0))
		if raw, ok := opts["max-concurrent-downloads"]; ok {
			if n, err := strconv.Atoi(fmt.Sprint(raw)); err == nil {
				s.eng.SetMaxConcurrent(n)
			}
		}
		if raw, ok := opts["max-overall-download-limit"]; ok {
			var rate int64
			switch t := raw.(type) {
			case string:
				rate = parseSize(t)
			case float64:
				rate = int64(t)
			}
			s.eng.SetGlobalRate(rate)
		}
		return "OK", nil

	case "aria2.getGlobalStat":
		active, waiting, stopped, speed := 0, 0, 0, int64(0)
		for _, v := range s.eng.ListViews() {
			switch v.Status {
			case engine.StatusDownloading:
				active++
				speed += s.speedOf(v.ID)
			case engine.StatusQueued, engine.StatusPaused:
				waiting++
			case engine.StatusCompleted, engine.StatusFailed, engine.StatusCanceled:
				stopped++
			}
		}
		return map[string]any{
			"downloadSpeed":   strconv.FormatInt(speed, 10),
			"uploadSpeed":     "0",
			"numActive":       strconv.Itoa(active),
			"numWaiting":      strconv.Itoa(waiting),
			"numStopped":      strconv.Itoa(stopped),
			"numStoppedTotal": strconv.Itoa(stopped),
		}, nil

	case "aria2.pause", "aria2.forcePause":
		gid := rawString(arg(0))
		id, ok := s.resolveGID(gid)
		if !ok {
			return nil, rpcErr(1, fmt.Sprintf("GID#%s is not found", gid))
		}
		if err := s.eng.Pause(id); err != nil {
			return nil, rpcErr(1, err.Error())
		}
		return gid, nil

	case "aria2.unpause":
		gid := rawString(arg(0))
		id, ok := s.resolveGID(gid)
		if !ok {
			return nil, rpcErr(1, fmt.Sprintf("GID#%s is not found", gid))
		}
		if err := s.eng.Resume(id); err != nil {
			return nil, rpcErr(1, err.Error())
		}
		return gid, nil

	case "aria2.pauseAll", "aria2.forcePauseAll":
		for _, v := range s.eng.ListViews() {
			if v.Status == engine.StatusDownloading || v.Status == engine.StatusQueued {
				_ = s.eng.Pause(v.ID)
			}
		}
		return "OK", nil

	case "aria2.unpauseAll":
		for _, v := range s.eng.ListViews() {
			if v.Status == engine.StatusPaused {
				_ = s.eng.Resume(v.ID)
			}
		}
		return "OK", nil

	case "aria2.remove", "aria2.forceRemove":
		gid := rawString(arg(0))
		id, ok := s.resolveGID(gid)
		if !ok {
			return nil, rpcErr(1, fmt.Sprintf("GID#%s is not found", gid))
		}
		if err := s.eng.Cancel(id); err != nil {
			return nil, rpcErr(1, err.Error())
		}
		return gid, nil

	case "aria2.removeDownloadResult":
		gid := rawString(arg(0))
		id, ok := s.resolveGID(gid)
		if !ok {
			return nil, rpcErr(1, fmt.Sprintf("GID#%s is not found", gid))
		}
		if err := s.eng.RemoveResult(id); err != nil {
			return nil, rpcErr(1, err.Error())
		}
		return "OK", nil

	case "aria2.purgeDownloadResult":
		s.eng.PurgeResults()
		return "OK", nil

	case "aria2.getUris":
		gid := rawString(arg(0))
		v, ok := s.findView(gid)
		if !ok {
			return nil, rpcErr(1, fmt.Sprintf("GID#%s is not found", gid))
		}
		out := []map[string]any{{"uri": v.URL, "status": "used"}}
		for _, m := range v.Mirrors {
			out = append(out, map[string]any{"uri": m, "status": "waiting"})
		}
		return out, nil

	case "aria2.getFiles":
		gid := rawString(arg(0))
		v, ok := s.findView(gid)
		if !ok {
			return nil, rpcErr(1, fmt.Sprintf("GID#%s is not found", gid))
		}
		st := statusObject(v, nil, s.speedOf(v.ID))
		return st["files"], nil

	case "aria2.changePosition":
		return "OK", nil

	case "aria2.changeUri":
		return "OK", nil

	case "aria2.getSessionInfo":
		return map[string]any{"sessionId": s.session}, nil

	case "aria2.saveSession":
		if err := s.saveSession(); err != nil {
			return nil, rpcErr(1, "saveSession: "+err.Error())
		}
		return "OK", nil

	case "aria2.shutdown", "aria2.forceShutdown":
		if s.shutdownFn != nil {
			s.shutdownOnce.Do(func() { go s.shutdownFn() })
		}
		return "OK", nil

	case "system.multicall":
		var calls []struct {
			MethodName string            `json:"methodName"`
			Params     []json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(arg(0), &calls); err != nil {
			return nil, rpcErr(-32602, "multicall: invalid params")
		}
		out := make([]any, 0, len(calls))
		for _, c := range calls {
			p := c.Params
			// 内层调用可能也带 token：去掉
			if s.cfg.Secret != "" && len(p) > 0 && strings.HasPrefix(rawString(p[0]), "token:") {
				p = p[1:]
			}
			res, err := s.call(c.MethodName, p)
			if err != nil {
				out = append(out, map[string]any{"code": err.Code, "message": err.Message})
			} else {
				out = append(out, []any{res})
			}
		}
		return out, nil

	case "system.listMethods":
		return s.methodList(), nil

	case "system.listNotifications":
		return []string{}, nil
	}
	return nil, rpcErr(-32601, "Method not found: "+method)
}

func (s *Server) sliceStatus(all []engine.TaskView, offRaw, numRaw json.RawMessage, keys []string) []map[string]any {
	offset, num := 0, 1000
	if len(offRaw) > 0 {
		_ = json.Unmarshal(offRaw, &offset)
	}
	if len(numRaw) > 0 {
		_ = json.Unmarshal(numRaw, &num)
	}
	if offset < 0 {
		offset = 0
	}
	if num < 0 {
		num = 0
	}
	out := []map[string]any{}
	for i := offset; i < len(all) && i < offset+num; i++ {
		out = append(out, statusObject(all[i], keys, s.speedOf(all[i].ID)))
	}
	return out
}

func optionObject(v engine.TaskView) map[string]any {
	o := v.Options
	dir := v.Dir
	name := v.Name
	out := map[string]any{
		"dir":                       dir,
		"out":                       name,
		"split":                     strconv.Itoa(o.Connections),
		"max-connection-per-server": strconv.Itoa(o.Connections),
		"min-split-size":            strconv.FormatInt(o.MinSegmentSize, 10),
		"max-download-limit":        strconv.FormatInt(o.SpeedLimit, 10),
		"user-agent":                o.UserAgent,
		"pause":                     "false",
		"continue":                  "true",
		"allow-overwrite":           "false",
		"auto-file-renaming":        "true",
	}
	if o.Checksum != "" {
		out["checksum"] = o.Checksum
	}
	return out
}

func (s *Server) methodList() []string {
	return []string{
		"aria2.addUri", "aria2.addTorrent", "aria2.addMetalink",
		"aria2.tellStatus", "aria2.tellActive", "aria2.tellWaiting", "aria2.tellStopped",
		"aria2.getOption", "aria2.changeOption", "aria2.getGlobalOption", "aria2.changeGlobalOption",
		"aria2.getGlobalStat", "aria2.pause", "aria2.forcePause", "aria2.pauseAll", "aria2.forcePauseAll",
		"aria2.unpause", "aria2.unpauseAll", "aria2.remove", "aria2.forceRemove",
		"aria2.removeDownloadResult", "aria2.purgeDownloadResult", "aria2.getUris", "aria2.getFiles",
		"aria2.changePosition", "aria2.changeUri", "aria2.getSessionInfo", "aria2.saveSession",
		"aria2.shutdown", "aria2.forceShutdown",
		"system.multicall", "system.listMethods", "system.listNotifications",
	}
}

// ListenAndServe 启动 HTTP JSON-RPC 服务（阻塞直到 ctx 取消或 Shutdown）。
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	if verr := s.Serve(ctx, ln); verr != nil {
		_ = ln.Close()
		return verr
	}
	return nil
}

// Serve 在已绑定的监听器上提供 HTTP JSON-RPC 服务（阻塞直到 ctx 取消或 Shutdown）。
// 调用方可以先 net.Listen 再调用 Serve，这样端口占用/权限错误会同步返回，适合 MCP/插件在运行时启停 RPC。
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if err := s.validateListener(ln); err != nil {
		return err
	}
	httpSrv := &http.Server{Handler: s.Handler()}
	s.SetShutdown(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(sctx)
	})
	errCh := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		if err == http.ErrServerClosed {
			err = nil
		}
		errCh <- err
	}()
	select {
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(sctx)
		return nil
	case err := <-errCh:
		return err
	}
}

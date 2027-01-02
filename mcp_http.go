package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// MCP over HTTP（SSE 传输）：
//
//	GET  /sse                     打开 SSE 流，先发 endpoint 事件告诉客户端 POST 地址
//	POST /messages?sessionId=<id> JSON-RPC 请求；立即 202，响应通过该会话的 SSE 流发回
//	GET  /health                  健康检查
//
// 默认只允许回环监听（没有鉴权，不能暴露到网络）。会话断开即清理。
type mcpHTTPTransport struct {
	srv *mcpServer

	mu       sync.Mutex
	sessions map[string]*mcpSSESession
}

type mcpSSESession struct {
	id     string
	events chan []byte
	done   chan struct{}
	once   sync.Once
}

func (s *mcpSSESession) close() {
	s.once.Do(func() { close(s.done) })
}

func newMCPHTTPTransport(srv *mcpServer) *mcpHTTPTransport {
	return &mcpHTTPTransport{srv: srv, sessions: map[string]*mcpSSESession{}}
}

func randomSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("s-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func (t *mcpHTTPTransport) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"server":"tts-kernel-mcp"}`))
	})
	mux.HandleFunc("/sse", t.handleSSE)
	mux.HandleFunc("/messages", t.handleMessages)
	return mux
}

func (t *mcpHTTPTransport) handleSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	sess := &mcpSSESession{id: randomSessionID(), events: make(chan []byte, 32), done: make(chan struct{})}
	t.mu.Lock()
	t.sessions[sess.id] = sess
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.sessions, sess.id)
		t.mu.Unlock()
		sess.close()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	// endpoint 事件：告诉客户端往哪里 POST
	_, _ = fmt.Fprintf(w, "event: endpoint\ndata: /messages?sessionId=%s\n\n", sess.id)
	flusher.Flush()

	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sess.done:
			return
		case msg := <-sess.events:
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
			flusher.Flush()
		case <-ping.C:
			_, _ = io.WriteString(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func (t *mcpHTTPTransport) handleMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sid := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	t.mu.Lock()
	sess := t.sessions[sid]
	t.mu.Unlock()
	if sess == nil {
		http.Error(w, "unknown sessionId", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	line := strings.TrimSpace(string(body))
	if line == "" {
		http.Error(w, "empty body", http.StatusBadRequest)
		return
	}
	// 支持单条请求（标准）；批量数组也兼容逐条处理。
	var raw json.RawMessage = []byte(line)
	if strings.HasPrefix(line, "[") {
		// 批量：逐条处理，全部响应合并发回
		var reqs []mcpRequest
		if err := json.Unmarshal([]byte(line), &reqs); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		go func() {
			var out []mcpResponse
			for _, req := range reqs {
				isNotif := len(req.ID) == 0 || string(req.ID) == "null"
				result, rpcErr := t.srv.handleRequest(req)
				if isNotif {
					continue
				}
				if rpcErr != nil {
					out = append(out, mcpResponse{JSONRPC: "2.0", ID: req.ID, Error: rpcErr})
				} else {
					out = append(out, mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
				}
			}
			if len(out) == 0 {
				return
			}
			data, _ := json.Marshal(out)
			select {
			case sess.events <- data:
			case <-sess.done:
			case <-time.After(5 * time.Second):
			}
		}()
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"accepted":true}`))
		return
	}
	var req mcpRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	isNotif := len(req.ID) == 0 || string(req.ID) == "null"
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"accepted":true}`))
	go func() {
		result, rpcErr := t.srv.handleRequest(req)
		if isNotif {
			return
		}
		var resp mcpResponse
		resp.JSONRPC = "2.0"
		resp.ID = req.ID
		if rpcErr != nil {
			resp.Error = rpcErr
		} else {
			resp.Result = result
		}
		data, err := json.Marshal(resp)
		if err != nil {
			return
		}
		select {
		case sess.events <- data:
		case <-sess.done:
		case <-time.After(10 * time.Second):
		}
	}()
}

func mcpListenIsLoopback(listen string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil {
		return false
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// runMCPHTTP 启动 MCP HTTP（SSE）服务并阻塞到 ctx 结束。
func runMCPHTTP(ctx context.Context, srv *mcpServer, listen string) error {
	if !mcpListenIsLoopback(listen) {
		return fmt.Errorf("MCP HTTP 只允许回环监听（%s 不是回环地址；该传输没有鉴权）", listen)
	}
	tr := newMCPHTTPTransport(srv)
	hs := &http.Server{Addr: listen, Handler: tr.handler(), ReadHeaderTimeout: 10 * time.Second}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = hs.Shutdown(shutdownCtx)
	}()
	err = hs.Serve(ln)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

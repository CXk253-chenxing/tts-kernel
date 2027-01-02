package aria2

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// handleWebSocket 处理 aria2 JSON-RPC over WebSocket（AriaNg 等客户端可用 ws://host:port/jsonrpc）。
// 与 HTTP 端点共用 dispatch（token 校验）与同一批闸门：非回环 Origin 拒绝、Sec-Fetch-Site cross-site 拒绝、
// 空 secret 时非回环 Host 拒绝。消息为 JSON-RPC 单条或批量数组；通知不回复。
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" && !isLoopbackOrigin(origin) {
		http.Error(w, "forbidden: cross-origin request", http.StatusForbidden)
		return
	}
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		http.Error(w, "forbidden: cross-site request requires --rpc-secret", http.StatusForbidden)
		return
	}
	if s.cfg.Secret == "" && r.Host != "" && !isLoopbackHostport(r.Host) {
		http.Error(w, "forbidden: non-loopback Host requires --rpc-secret", http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// 浏览器 WebSocket 的 Origin 校验：只允许回环页面（与 HTTP Origin 策略一致）。
		OriginPatterns:     []string{"localhost", "localhost:*", "127.0.0.1", "127.0.0.1:*", "[::1]", "[::1]:*"},
		InsecureSkipVerify: true, // Origin 已由上面的 isLoopbackOrigin 与 OriginPatterns 之外再校验
	})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(64 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	for {
		typ, data, rerr := conn.Read(ctx)
		if rerr != nil {
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		trimmed := strings.TrimSpace(string(data))
		if trimmed == "" {
			continue
		}
		var out []byte
		if strings.HasPrefix(trimmed, "[") {
			var batch []rpcRequest
			if err := json.Unmarshal([]byte(trimmed), &batch); err != nil {
				out, _ = json.Marshal(rpcResponse{JSONRPC: "2.0", Error: rpcErr(-32700, "Parse error")})
			} else {
				responses := make([]rpcResponse, 0, len(batch))
				for _, req := range batch {
					if len(req.ID) == 0 {
						s.dispatch(req)
						continue
					}
					responses = append(responses, s.dispatch(req))
				}
				if len(responses) == 0 {
					continue
				}
				out, _ = json.Marshal(responses)
			}
		} else {
			var req rpcRequest
			if err := json.Unmarshal([]byte(trimmed), &req); err != nil {
				out, _ = json.Marshal(rpcResponse{JSONRPC: "2.0", Error: rpcErr(-32700, "Parse error")})
			} else {
				if len(req.ID) == 0 {
					s.dispatch(req)
					continue
				}
				resp := s.dispatch(req)
				out, _ = json.Marshal(resp)
			}
		}
		if out == nil {
			continue
		}
		wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
		werr := conn.Write(wctx, websocket.MessageText, out)
		wcancel()
		if werr != nil {
			return
		}
	}
}

// isWebSocketUpgrade 判断请求是否 WebSocket 升级。
func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") &&
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

package main

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"tts-kernel/internal/aria2"
	"tts-kernel/internal/engine"
)

// rpcHub 管理由 MCP / NDJSON serve 进程内启动的 aria2 JSON-RPC 兼容端点。
// 与 `tts-kernel rpc` 独立进程共用同一套 aria2.Server 实现，但共享当前进程的引擎与任务；
// 端点按需启动/停止，默认只监听回环地址。
type rpcHub struct {
	mu       sync.Mutex
	eng      *engine.Engine
	stateDir string
	servers  map[string]*rpcServer
}

type rpcServer struct {
	listen    string
	url       string
	secretSet bool
	started   time.Time
	srv       *aria2.Server
	cancel    context.CancelFunc
	done      chan error
}

func newRPCHub(eng *engine.Engine, stateDir string) *rpcHub {
	return &rpcHub{eng: eng, stateDir: stateDir, servers: map[string]*rpcServer{}}
}

// handleEvent 把引擎事件广播给当前所有 RPC 端点（用于 tellStatus 的实时速度等）。
func (h *rpcHub) handleEvent(ev engine.Event) {
	if h == nil {
		return
	}
	h.mu.Lock()
	list := make([]*aria2.Server, 0, len(h.servers))
	for _, s := range h.servers {
		list = append(list, s.srv)
	}
	h.mu.Unlock()
	for _, srv := range list {
		srv.HandleEvent(ev)
	}
}

func rpcListenIsLoopback(listen string) bool {
	listen = strings.TrimSpace(listen)
	if listen == "" {
		listen = "127.0.0.1:6800"
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	// IPv6 地址可带 zone（如 [::1%lo]:6800），ParseIP 前去掉 %zone 部分
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *rpcServer) info() map[string]any {
	return map[string]any{
		"listen":    s.listen,
		"url":       s.url,
		"secretSet": s.secretSet,
		"started":   s.started.Format(time.RFC3339),
		"running":   true,
	}
}

// start 启动一个 aria2 JSON-RPC 端点；listen 为空时默认 127.0.0.1:6800。
// 非回环监听必须提供 secret（fail-closed，避免把无鉴权的下载控制面暴露到局域网/公网）。
func (h *rpcHub) start(listen, secret string) (map[string]any, error) {
	listen = strings.TrimSpace(listen)
	if listen == "" {
		listen = "127.0.0.1:6800"
	}
	secret = strings.TrimSpace(secret)
	if !rpcListenIsLoopback(listen) && secret == "" {
		return nil, fmt.Errorf("非回环监听 %s 必须提供 secret（aria2 --rpc-secret 风格）", listen)
	}
	h.mu.Lock()
	if _, ok := h.servers[listen]; ok {
		h.mu.Unlock()
		return nil, fmt.Errorf("该地址已在运行: %s", listen)
	}
	h.mu.Unlock()

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("监听 %s 失败: %w", listen, err)
	}
	actual := ln.Addr().String()
	srv := aria2.NewServer(h.eng, aria2.Config{Listen: actual, Secret: secret, StateDir: h.stateDir})
	ctx, cancel := context.WithCancel(context.Background())
	inst := &rpcServer{
		listen: actual, url: "http://" + actual + "/jsonrpc", secretSet: secret != "",
		started: time.Now(), srv: srv, cancel: cancel, done: make(chan error, 1),
	}
	h.mu.Lock()
	if _, ok := h.servers[actual]; ok {
		h.mu.Unlock()
		_ = ln.Close()
		cancel()
		return nil, fmt.Errorf("该地址已在运行: %s", actual)
	}
	h.servers[actual] = inst
	h.mu.Unlock()

	go func() {
		err := srv.Serve(ctx, ln)
		inst.done <- err
		h.mu.Lock()
		if h.servers[actual] == inst {
			delete(h.servers, actual)
		}
		h.mu.Unlock()
	}()
	return inst.info(), nil
}

// stop 停止指定端点（listen 为空或 "all" 时停止全部）。
func (h *rpcHub) stop(listen string) error {
	listen = strings.TrimSpace(listen)
	h.mu.Lock()
	var targets []*rpcServer
	if listen == "" || strings.EqualFold(listen, "all") {
		for _, s := range h.servers {
			targets = append(targets, s)
		}
		h.servers = map[string]*rpcServer{}
	} else {
		s, ok := h.servers[listen]
		if !ok {
			h.mu.Unlock()
			return fmt.Errorf("没有运行中的 RPC 端点: %s", listen)
		}
		targets = append(targets, s)
		delete(h.servers, listen)
	}
	h.mu.Unlock()

	for _, s := range targets {
		s.cancel()
		select {
		case <-s.done:
		case <-time.After(4 * time.Second):
		}
	}
	return nil
}

// status 返回当前运行中的端点（按 listen 排序；不含 secret 明文）。
func (h *rpcHub) status() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]map[string]any, 0, len(h.servers))
	for _, s := range h.servers {
		out = append(out, s.info())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i]["listen"].(string) < out[j]["listen"].(string)
	})
	return out
}

func (h *rpcHub) stopAll() {
	if h == nil {
		return
	}
	_ = h.stop("")
}

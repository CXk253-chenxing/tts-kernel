package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"tts-kernel/internal/engine"
)

// MCP（Model Context Protocol）stdio 服务：给 MCP 客户端直接使用内核能力。
// 插件的 NDJSON `serve` 协议保持原样，两者互不影响。

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpToolResult struct {
	Content           []mcpContent `json:"content"`
	IsError           bool         `json:"isError,omitempty"`
	StructuredContent any          `json:"structuredContent,omitempty"`
}

type mcpServer struct {
	eng          *engine.Engine
	allowedRoots []string
	defaultDir   string
	allowHTML    bool
	hub          *rpcHub
	stateDir     string
}

type mcpServerConfig struct {
	allowedRoots []string
	defaultDir   string
	allowHTML    bool
	hub          *rpcHub
	stateDir     string
}

func newMCPServer(eng *engine.Engine, cfg mcpServerConfig) *mcpServer {
	return &mcpServer{eng: eng, allowedRoots: cfg.allowedRoots, defaultDir: cfg.defaultDir, allowHTML: cfg.allowHTML, hub: cfg.hub, stateDir: cfg.stateDir}
}

func mcpToolText(s string) mcpToolResult {
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: s}}, IsError: true}
}

func mcpToolOK(value any) mcpToolResult {
	text := ""
	if value != nil {
		b, err := json.MarshalIndent(value, "", "  ")
		if err == nil {
			text = string(b)
		}
	}
	if text == "" {
		text = "{}"
	}
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: text}}, StructuredContent: value}
}

func (s *mcpServer) handleRequest(req mcpRequest) (any, *mcpRPCError) {
	switch req.Method {
	case "initialize":
		protocolVersion := "2025-03-26"
		if len(req.Params) > 0 {
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			if json.Unmarshal(req.Params, &p) == nil && strings.TrimSpace(p.ProtocolVersion) != "" {
				v := strings.TrimSpace(p.ProtocolVersion)
				switch v {
				case "2024-10-07", "2024-11-05", "2025-03-26", "2025-06-18":
					protocolVersion = v
				default:
					protocolVersion = "2025-03-26"
				}
			}
		}
		return map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities": map[string]any{
				"tools":     map[string]any{"listChanged": false},
				"resources": map[string]any{"listChanged": false},
				"prompts":   map[string]any{"listChanged": false},
				"logging":   map[string]any{},
			},
			"serverInfo":   map[string]any{"name": "tts-kernel", "version": kernelVersion},
			"instructions": "TTS Kernel MCP 服务：提供 download/status/wait/control/probe/resolve/bt/verify/extensions/config/rpc 工具；与插件使用的 NDJSON serve 协议相互独立。config 可切换 allowPrivateNetwork/blockPrivateNetwork/allowHTML/httpMode/muxMode/proxy/autoProxy/maxConcurrent/globalRate 等全局开关（SSRF 防护默认关闭）。",
		}, nil
	case "notifications/initialized", "notifications/cancelled", "notifications/roots/list_changed":
		return nil, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": mcpToolDefinitions()}, nil
	case "tools/call":
		return s.handleToolCall(req.Params)
	case "resources/list":
		return map[string]any{"resources": []any{}}, nil
	case "resources/templates/list":
		return map[string]any{"resourceTemplates": []any{}}, nil
	case "prompts/list":
		return map[string]any{"prompts": []any{}}, nil
	case "logging/setLevel":
		return map[string]any{}, nil
	default:
		if strings.HasPrefix(req.Method, "notifications/") {
			return nil, nil
		}
		return nil, &mcpRPCError{Code: -32601, Message: "Method not found: " + req.Method}
	}
}

func (s *mcpServer) handleToolCall(raw json.RawMessage) (any, *mcpRPCError) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if len(raw) == 0 {
		return nil, &mcpRPCError{Code: -32602, Message: "tools/call 需要 name"}
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, &mcpRPCError{Code: -32602, Message: "tools/call 参数无效: " + err.Error()}
	}
	name := strings.TrimSpace(params.Name)
	if alias, ok := mcpToolAliases[name]; ok {
		name = alias
	}
	args := map[string]json.RawMessage{}
	if len(params.Arguments) > 0 && string(params.Arguments) != "null" {
		if err := json.Unmarshal(params.Arguments, &args); err != nil {
			return nil, &mcpRPCError{Code: -32602, Message: "arguments 必须是 JSON 对象: " + err.Error()}
		}
	}
	switch name {
	case "download":
		return s.toolDownload(args), nil
	case "status":
		return s.toolStatus(args), nil
	case "wait":
		return s.toolWait(args), nil
	case "control":
		return s.toolControl(args), nil
	case "probe":
		return s.toolProbe(args), nil
	case "resolve":
		return s.toolResolve(args), nil
	case "bt":
		return s.toolBT(args), nil
	case "verify":
		return s.toolVerify(args), nil
	case "extensions":
		return s.toolExtensions(args), nil
	case "protocols":
		return mcpToolOK(map[string]any{"protocols": engine.Protocols()}), nil
	case "config":
		return s.toolConfig(args), nil
	case "rpc":
		return s.toolRPC(args), nil
	default:
		return nil, &mcpRPCError{Code: -32602, Message: "Unknown tool: " + params.Name}
	}
}

// ---- argument helpers ----

func mcpString(args map[string]json.RawMessage, key string) string {
	raw, ok := args[key]
	if !ok {
		return ""
	}
	var v string
	if json.Unmarshal(raw, &v) == nil {
		return strings.TrimSpace(v)
	}
	return ""
}

func mcpBool(args map[string]json.RawMessage, key string) (bool, bool) {
	raw, ok := args[key]
	if !ok {
		return false, false
	}
	var v bool
	if json.Unmarshal(raw, &v) == nil {
		return v, true
	}
	return false, false
}

func mcpInt64(args map[string]json.RawMessage, key string) (int64, bool) {
	raw, ok := args[key]
	if !ok {
		return 0, false
	}
	var v int64
	if json.Unmarshal(raw, &v) == nil {
		return v, true
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return int64(f), true
	}
	return 0, false
}

// mcpOptionsFromArgs 把 MCP 参数解析为 engine.Options：支持 arguments.options 对象，也支持直接写 options 字段
// （如 dir / connections / resolver / headers / sha256 / allowPrivateNetwork 等）。控制字段由调用方排除。
func (s *mcpServer) mcpOptionsFromArgs(args map[string]json.RawMessage, exclude map[string]bool) (engine.Options, error) {
	var opts engine.Options
	if raw, ok := args["options"]; ok {
		if err := json.Unmarshal(raw, &opts); err != nil {
			return opts, fmt.Errorf("options 参数无效: %w", err)
		}
	}
	direct := map[string]json.RawMessage{}
	for k, v := range args {
		if k == "options" || (exclude != nil && exclude[k]) {
			continue
		}
		if k == "filename" {
			direct["name"] = v
			continue
		}
		direct[k] = v
	}
	if len(direct) > 0 {
		raw, err := json.Marshal(direct)
		if err != nil {
			return opts, err
		}
		if err := json.Unmarshal(raw, &opts); err != nil {
			return opts, fmt.Errorf("参数无效: %w", err)
		}
	}
	if s.allowHTML {
		opts.AllowHTML = true
	}
	return opts, nil
}

func (s *mcpServer) prepareDir(opts *engine.Options) error {
	if strings.TrimSpace(opts.Dir) == "" {
		if len(s.allowedRoots) > 0 {
			opts.Dir = s.allowedRoots[0]
		} else if strings.TrimSpace(s.defaultDir) != "" {
			opts.Dir = s.defaultDir
		} else {
			opts.Dir = "."
		}
	}
	if len(s.allowedRoots) > 0 && !withinAllowedDir(opts.Dir, s.allowedRoots) {
		return fmt.Errorf("目录不在允许的 allow-dir 范围内: %s", opts.Dir)
	}
	return nil
}

// ---- tools ----

func (s *mcpServer) toolDownload(args map[string]json.RawMessage) mcpToolResult {
	opts, err := s.mcpOptionsFromArgs(args, map[string]bool{"url": true, "urls": true, "waitMs": true})
	if err != nil {
		return mcpToolText(err.Error())
	}
	if err := s.prepareDir(&opts); err != nil {
		return mcpToolText(err.Error())
	}
	var urls []string
	if u := mcpString(args, "url"); u != "" {
		urls = append(urls, u)
	}
	if raw, ok := args["urls"]; ok {
		var arr []string
		if err := json.Unmarshal(raw, &arr); err != nil {
			return mcpToolText("urls 必须是字符串数组")
		}
		for _, u := range arr {
			if strings.TrimSpace(u) != "" {
				urls = append(urls, strings.TrimSpace(u))
			}
		}
	}
	if len(urls) == 0 {
		return mcpToolText("需要 url 或 urls")
	}
	if len(urls) > 50 {
		return mcpToolText("too many urls (max 50)")
	}
	for _, u := range urls {
		if len(u) > 8192 {
			return mcpToolText("url too long (max 8192)")
		}
	}
	ids := make([]string, 0)
	tasks := make([]*engine.Task, 0)
	failed := make([]string, 0)
	errs := make([]string, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	for _, u := range urls {
		uCtx, uCancel := context.WithTimeout(ctx, 90*time.Second)
		ts, aerr := s.eng.AddAuto(uCtx, u, opts)
		uCancel()
		for _, t := range ts {
			if t != nil && t.ID != "" {
				ids = append(ids, t.ID)
				tasks = append(tasks, t)
			}
		}
		if aerr != nil {
			failed = append(failed, u)
			errs = append(errs, aerr.Error())
		}
	}
	result := map[string]any{"ids": ids, "tasks": tasks, "failed": failed, "errors": errs}
	waitMs, _ := mcpInt64(args, "waitMs")
	if waitMs > 0 && len(ids) > 0 {
		if waitMs > 600000 {
			waitMs = 600000
		}
		waited := make([]*engine.Task, 0, len(ids))
		waitErrs := make([]string, 0)
		for _, id := range ids {
			wctx, wcancel := context.WithTimeout(context.Background(), time.Duration(waitMs)*time.Millisecond)
			done, werr := s.eng.Wait(wctx, id)
			wcancel()
			if werr != nil {
				waitErrs = append(waitErrs, fmt.Sprintf("%s: %v", id, werr))
				continue
			}
			waited = append(waited, done)
		}
		result["tasks"] = waited
		result["waitErrors"] = waitErrs
		for _, t := range waited {
			if t != nil && t.Status == engine.StatusFailed {
				errs = append(errs, fmt.Sprintf("%s: %s", t.ID, t.Error))
			}
		}
		result["errors"] = errs
	}
	if len(ids) == 0 {
		msg := "下载任务创建失败"
		if len(errs) > 0 {
			msg = errs[0]
		}
		return mcpToolText(msg)
	}
	res := mcpToolOK(result)
	if len(errs) > 0 || len(failed) > 0 {
		// 部分失败（或等待后任务失败）：仍返回结构化结果，但标记 isError 让客户端知道不能当全部成功
		res.IsError = true
	}
	return res
}

func (s *mcpServer) toolStatus(args map[string]json.RawMessage) mcpToolResult {
	id := mcpString(args, "id")
	views := s.eng.ListViews()
	if id == "" {
		return mcpToolOK(map[string]any{"tasks": views})
	}
	for _, v := range views {
		if v.ID == id {
			return mcpToolOK(map[string]any{"task": v})
		}
	}
	return mcpToolText("task not found: " + id)
}

func (s *mcpServer) toolWait(args map[string]json.RawMessage) mcpToolResult {
	id := mcpString(args, "id")
	if id == "" {
		return mcpToolText("wait 需要 id")
	}
	timeoutMs, ok := mcpInt64(args, "timeoutMs")
	if !ok || timeoutMs <= 0 {
		timeoutMs = 120000
	}
	if timeoutMs > 600000 {
		timeoutMs = 600000
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()
	task, err := s.eng.Wait(ctx, id)
	if err != nil {
		return mcpToolText(fmt.Sprintf("等待任务 %s 失败: %v", id, err))
	}
	okResult := task.Status != engine.StatusFailed
	res := mcpToolOK(map[string]any{"task": task})
	res.IsError = !okResult
	return res
}

func (s *mcpServer) toolControl(args map[string]json.RawMessage) mcpToolResult {
	action := strings.ToLower(mcpString(args, "action"))
	id := mcpString(args, "id")
	if action == "" {
		return mcpToolText("control 需要 action")
	}
	var err error
	switch action {
	case "pause", "resume", "cancel", "retry":
		if id == "" {
			return mcpToolText("action " + action + " 需要 id")
		}
		switch action {
		case "pause":
			err = s.eng.Pause(id)
		case "resume":
			err = s.eng.Resume(id)
		case "cancel":
			err = s.eng.Cancel(id)
		case "retry":
			err = s.eng.Retry(id)
		}
	case "remove":
		if id == "" {
			return mcpToolText("remove 需要 id")
		}
		err = s.eng.RemoveResult(id)
	case "limit":
		rate, ok := mcpInt64(args, "rate")
		if !ok {
			return mcpToolText("limit 需要 rate（字节/秒，0 不限）")
		}
		if rate < 0 {
			return mcpToolText("rate 不能为负")
		}
		if id != "" {
			err = s.eng.SetTaskRate(id, rate)
		} else {
			s.eng.SetGlobalRate(rate)
		}
	case "pauseall":
		for _, v := range s.eng.ListViews() {
			if v.Status == engine.StatusDownloading || v.Status == engine.StatusQueued {
				if perr := s.eng.Pause(v.ID); perr != nil {
					err = perr
				}
			}
		}
	case "resumeall":
		s.eng.ResumeAll()
	case "clear":
		n := s.eng.PurgeResults()
		return mcpToolOK(map[string]any{"ok": true, "action": action, "removed": n})
	default:
		return mcpToolText("未知 action: " + action)
	}
	if err != nil {
		return mcpToolText(err.Error())
	}
	return mcpToolOK(map[string]any{"ok": true, "action": action, "id": id})
}

func (s *mcpServer) toolProbe(args map[string]json.RawMessage) mcpToolResult {
	rawURL := mcpString(args, "url")
	if rawURL == "" {
		return mcpToolText("probe 需要 url")
	}
	opts, err := s.mcpOptionsFromArgs(args, map[string]bool{"url": true})
	if err != nil {
		return mcpToolText(err.Error())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	info, err := s.eng.ProbeSummary(ctx, rawURL, opts)
	if err != nil {
		return mcpToolText("探测失败: " + err.Error())
	}
	return mcpToolOK(info)
}

func (s *mcpServer) toolResolve(args map[string]json.RawMessage) mcpToolResult {
	rawURL := mcpString(args, "url")
	if rawURL == "" {
		return mcpToolText("resolve 需要 url")
	}
	opts, err := s.mcpOptionsFromArgs(args, map[string]bool{"url": true, "options": false})
	if err != nil {
		return mcpToolText(err.Error())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	items, err := s.eng.ResolveOnly(ctx, rawURL, opts)
	if err != nil {
		return mcpToolText("解析失败: " + err.Error())
	}
	// 解析结果里的凭据头在 MCP 客户端/对话记录中脱敏；下载时内核会重新解析并带上真实头。
	for i := range items {
		for name := range items[i].Headers {
			if engine.IsSensitiveHeader(name) {
				items[i].Headers[name] = "<已脱敏>"
			}
		}
	}
	return mcpToolOK(map[string]any{"items": items, "count": len(items), "sharePage": engine.LooksLikeSharePage(rawURL)})
}

func (s *mcpServer) toolBT(args map[string]json.RawMessage) mcpToolResult {
	detail, _ := mcpBool(args, "detail")
	id := mcpString(args, "id")
	ids := []string{}
	if id != "" {
		ids = append(ids, id)
	} else {
		for _, v := range s.eng.ListViews() {
			if v.Protocol == "torrent" || v.Protocol == "magnet" {
				ids = append(ids, v.ID)
			}
		}
	}
	stats := make([]*engine.BTTaskInfo, 0, len(ids))
	for _, tid := range ids {
		info, err := s.eng.BTStats(tid, detail)
		if err != nil {
			if id != "" {
				return mcpToolText(err.Error())
			}
			continue
		}
		if info != nil {
			info.ID = tid
			stats = append(stats, info)
		}
	}
	return mcpToolOK(map[string]any{"stats": stats})
}

func (s *mcpServer) toolVerify(args map[string]json.RawMessage) mcpToolResult {
	pathArg := mcpString(args, "path")
	if pathArg == "" {
		return mcpToolText("verify 需要 path")
	}
	if len(s.allowedRoots) > 0 && !withinAllowedDir(pathArg, s.allowedRoots) {
		return mcpToolText("路径不在允许的 allow-dir 范围内: " + pathArg)
	}
	checksum := mcpString(args, "checksum")
	if checksum == "" {
		return mcpToolText("verify 需要 checksum（裸 hex / algo:hex / SRI）")
	}
	res, err := engine.VerifyFile(pathArg, checksum)
	if err != nil {
		return mcpToolText("校验失败: " + err.Error())
	}
	out := mcpToolOK(res)
	if !res.OK {
		out.IsError = true
	}
	return out
}

// toolRPC 启动/查看/停止进程内的 aria2 JSON-RPC 兼容端点。
func (s *mcpServer) toolRPC(args map[string]json.RawMessage) mcpToolResult {
	if s.hub == nil {
		return mcpToolText("rpc 不可用：当前 MCP 服务未启用 RPC 管理器")
	}
	action := strings.ToLower(mcpString(args, "action"))
	if action == "" {
		action = "status"
	}
	switch action {
	case "start":
		info, err := s.hub.start(mcpString(args, "listen"), mcpString(args, "secret"))
		if err != nil {
			return mcpToolText("rpc start 失败: " + err.Error())
		}
		return mcpToolOK(map[string]any{"ok": true, "action": "start", "server": info, "servers": s.hub.status()})
	case "status":
		return mcpToolOK(map[string]any{"ok": true, "action": "status", "servers": s.hub.status()})
	case "stop":
		if err := s.hub.stop(mcpString(args, "listen")); err != nil {
			return mcpToolText("rpc stop 失败: " + err.Error())
		}
		return mcpToolOK(map[string]any{"ok": true, "action": "stop", "servers": s.hub.status()})
	default:
		return mcpToolText("rpc action 仅支持 start/status/stop")
	}
}

// ---- tool definitions ----

// toolConfig 是 MCP 的运行时开关/默认值工具：get/set/unset/toggle/reset。
// toolExtensions 管理扩展：action=list（默认）/ install / uninstall / test / validate。
// install 会把扩展持久化到 <stateDir>/extensions.json（同 name 覆盖），下次启动自动加载。
func (s *mcpServer) toolExtensions(args map[string]json.RawMessage) mcpToolResult {
	action := strings.ToLower(strings.TrimSpace(mcpString(args, "action")))
	if action == "" {
		action = "list"
	}
	parseManifests := func() ([]engine.Extension, error) {
		raw, ok := args["manifest"]
		if !ok || len(raw) == 0 {
			return nil, fmt.Errorf("缺少 manifest（扩展清单 JSON 对象，或 {extensions:[...]}）")
		}
		trimmed := strings.TrimSpace(string(raw))
		if strings.HasPrefix(trimmed, "[") {
			var list []engine.Extension
			if err := json.Unmarshal(raw, &list); err != nil {
				return nil, fmt.Errorf("manifest 不是有效扩展数组: %w", err)
			}
			return list, nil
		}
		var m struct {
			Extensions []engine.Extension `json:"extensions"`
		}
		if err := json.Unmarshal(raw, &m); err == nil && len(m.Extensions) > 0 {
			return m.Extensions, nil
		}
		var one engine.Extension
		if err := json.Unmarshal(raw, &one); err != nil {
			return nil, fmt.Errorf("manifest 不是有效扩展对象: %w", err)
		}
		return []engine.Extension{one}, nil
	}
	switch action {
	case "list":
		return mcpToolOK(map[string]any{"extensions": engine.ListExtensions(), "features": engine.ListFeatures()})
	case "install":
		exts, err := parseManifests()
		if err != nil {
			return mcpToolText(err.Error())
		}
		installed := make([]engine.Extension, 0, len(exts))
		for _, ext := range exts {
			norm, ierr := engine.InstallExtension(s.stateDir, ext)
			if ierr != nil {
				return mcpToolText("安装扩展失败: " + ierr.Error())
			}
			installed = append(installed, norm)
		}
		return mcpToolOK(map[string]any{"ok": true, "installed": installed, "extensions": engine.ListExtensions()})
	case "uninstall":
		name := strings.TrimSpace(mcpString(args, "name"))
		if name == "" {
			return mcpToolText("uninstall 需要 name")
		}
		existed, err := engine.UninstallExtension(s.stateDir, name)
		if err != nil {
			return mcpToolText("卸载扩展失败: " + err.Error())
		}
		return mcpToolOK(map[string]any{"ok": true, "removed": existed, "extensions": engine.ListExtensions()})
	case "test":
		exts, err := parseManifests()
		if err != nil {
			// 允许按 name 测试已注册扩展
			name := strings.TrimSpace(mcpString(args, "name"))
			if name == "" {
				return mcpToolText(err.Error())
			}
			for _, ext := range engine.ListExtensions() {
				if ext.Name == name {
					exts = []engine.Extension{ext}
					err = nil
					break
				}
			}
			if err != nil {
				return mcpToolText("找不到扩展: " + name)
			}
		}
		results := make([]map[string]any, 0, len(exts))
		for _, ext := range exts {
			norm, terr := engine.TestExtension(ext)
			item := map[string]any{"name": norm.Name, "ok": terr == nil}
			if terr != nil {
				item["error"] = terr.Error()
			}
			results = append(results, item)
		}
		return mcpToolOK(map[string]any{"ok": true, "results": results})
	case "validate":
		exts, err := parseManifests()
		if err != nil {
			return mcpToolText(err.Error())
		}
		out := make([]map[string]any, 0, len(exts))
		for _, ext := range exts {
			norm, verr := engine.ValidateExtension(ext)
			item := map[string]any{"name": norm.Name, "ok": verr == nil}
			if verr != nil {
				item["error"] = verr.Error()
			} else {
				item["extension"] = norm
			}
			out = append(out, item)
		}
		return mcpToolOK(map[string]any{"ok": true, "results": out})
	default:
		return mcpToolText("不支持的动作: " + action + "（可用 list/install/uninstall/test/validate）")
	}
}

func (s *mcpServer) toolConfig(args map[string]json.RawMessage) mcpToolResult {
	action := strings.ToLower(mcpString(args, "action"))
	if action == "" {
		action = "get"
	}
	key := mcpString(args, "key")
	fail := func(format string, a ...any) mcpToolResult {
		return mcpToolText(fmt.Sprintf(format, a...))
	}
	okView := func() mcpToolResult {
		v := s.eng.SettingsView()
		v["ok"] = true
		return mcpToolOK(v)
	}
	switch action {
	case "get", "list":
		return mcpToolOK(s.eng.SettingsView())
	case "set":
		if key == "" {
			return fail("config set 需要 key")
		}
		raw, ok := args["value"]
		if !ok {
			return fail("config set 需要 value")
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return fail("value 不是合法 JSON：%v", err)
		}
		if err := s.eng.SetSetting(key, value); err != nil {
			return fail("config set 失败：%v", err)
		}
		return okView()
	case "unset":
		if key == "" {
			return fail("config unset 需要 key")
		}
		if err := s.eng.UnsetSetting(key); err != nil {
			return fail("config unset 失败：%v", err)
		}
		return okView()
	case "toggle":
		if key == "" {
			return fail("config toggle 需要 key")
		}
		spec, ok := engine.SupportedSettings()[key]
		if !ok {
			return fail("config toggle: 不支持的开关 %q", key)
		}
		if spec.Type != "bool" {
			return fail("config toggle 只支持布尔开关: %s 是 %s", key, spec.Type)
		}
		eff, _ := s.eng.SettingsView()["effective"].(map[string]any)
		cur, _ := eff[key].(bool)
		if err := s.eng.SetSetting(key, !cur); err != nil {
			return fail("config toggle 失败：%v", err)
		}
		return okView()
	case "reset":
		if err := s.eng.ResetSettings(); err != nil {
			return fail("config reset 失败：%v", err)
		}
		return okView()
	default:
		return fail("未知 config action %q（可用 get/set/unset/toggle/reset）", action)
	}
}

var mcpToolAliases = map[string]string{
	"chunk_download":         "download",
	"chunk_download_status":  "status",
	"chunk_download_wait":    "wait",
	"chunk_download_control": "control",
	"chunk_download_probe":   "probe",
	"chunk_download_resolve": "resolve",
	"chunk_download_bt":      "bt",
	"chunk_download_verify":  "verify",
	"list":                   "status",
	"settings":               "config",
	"chunk_download_config":  "config",
	"chunk_download_rpc":     "rpc",
	"aria2":                  "rpc",
}

func mcpToolDefinitions() []map[string]any {
	downloadSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url":                   map[string]any{"type": "string", "description": "下载地址（http/https/ftp/ftps/sftp/.meta4/.m3u8/.mpd/.torrent/magnet/ed2k）"},
			"urls":                  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "批量下载（最多 50 条）"},
			"waitMs":                map[string]any{"type": "integer", "description": ">0 时阻塞等待任务结束（毫秒，默认 0 立即返回）"},
			"options":               map[string]any{"type": "object", "additionalProperties": true, "description": "engine.Options 字段对象（dir/connections/headers/checksum/resolver/autoExtract/...）；也可把字段直接写在顶层"},
			"dir":                   map[string]any{"type": "string", "description": "保存目录（省略用 --dir/第一个 --allow-dir/当前目录）"},
			"filename":              map[string]any{"type": "string", "description": "文件名（等价于 options.name）"},
			"connections":           map[string]any{"type": "integer", "description": "并发连接数 1~64"},
			"minSegmentSize":        map[string]any{"type": "integer", "description": "最小分片大小（字节）"},
			"speedLimit":            map[string]any{"type": "integer", "description": "本任务限速（字节/秒）"},
			"sha256":                map[string]any{"type": "string", "description": "完成后校验 SHA-256"},
			"checksum":              map[string]any{"type": "string", "description": "裸 hex / algo:hex / SRI"},
			"mirrors":               map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "镜像 URL 列表"},
			"headers":               map[string]any{"type": "object", "additionalProperties": true, "description": "自定义请求头"},
			"proxy":                 map[string]any{"type": "string", "description": "代理 URL（http/https/socks5/socks5h）"},
			"autoProxy":             map[string]any{"type": "boolean", "description": "境外走代理、境内直连"},
			"resolver":              map[string]any{"type": "string", "enum": []string{"auto", "ytdlp", "js", "command", "none"}, "description": "解析器模式"},
			"resolverScript":        map[string]any{"type": "string", "description": "JS 解析脚本路径"},
			"resolverCommand":       map[string]any{"type": "string", "description": "自定义解析命令"},
			"resolverPath":          map[string]any{"type": "string", "description": "yt-dlp 路径"},
			"jsRuntime":             map[string]any{"type": "string", "enum": []string{"auto", "goja", "node"}, "description": "JS 解析运行环境"},
			"recursive":             map[string]any{"type": "boolean", "description": "递归展开 HTTP 页面 / FTP 目录树"},
			"maxDepth":              map[string]any{"type": "integer", "description": "递归深度（默认 2，上限 5）"},
			"maxFiles":              map[string]any{"type": "integer", "description": "递归/目录树最多文件数"},
			"includePattern":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "包含通配"},
			"excludePattern":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "排除通配"},
			"playlist":              map[string]any{"type": "boolean", "description": "按播放列表解析"},
			"netdisk":               map[string]any{"type": "boolean", "description": "按网盘分享链接解析"},
			"autoExtract":           map[string]any{"type": "boolean", "description": "下载后自动解压"},
			"extractDir":            map[string]any{"type": "string", "description": "解压子目录"},
			"category":              map[string]any{"type": "string", "description": "分类子目录"},
			"autoClassify":          map[string]any{"type": "boolean", "description": "按扩展名自动分类"},
			"postScript":            map[string]any{"type": "string", "description": "下载后脚本路径"},
			"webhooks":              map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "完成回调 URL"},
			"btSeed":                map[string]any{"type": "boolean", "description": "BT 下完做种"},
			"btUpload":              map[string]any{"type": "boolean", "description": "BT 下载期间允许上传（互惠；默认 false）"},
			"btFiles":               map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "BT 只下这些文件下标"},
			"allowPrivateNetwork":   map[string]any{"type": "boolean", "description": "允许内网/回环（默认 false）"},
			"allowHTML":             map[string]any{"type": "boolean", "description": "允许下载 HTML 页面（默认 false）"},
			"httpMode":              map[string]any{"type": "string", "enum": []string{"auto", "h1", "h2", "h3"}, "description": "HTTP 协议：auto（自动测速选 H1/H2）/ h1 / h2 / h3（优先 HTTP/3 QUIC，失败回退 h1/h2；需 HTTPS 且未配代理）"},
			"cookies":               map[string]any{"type": "string", "description": "Netscape/curl 格式 Cookie 文件路径（任务开始时读入私有 cookie jar）"},
			"stripeMirrors":         map[string]any{"type": "boolean", "description": "多源镜像条带化：Range 分片轮流分给多个镜像源并行下载（默认 false=主源优先、失败才换镜像）；要求各源 ETag 一致"},
			"subtitles":             map[string]any{"type": "string", "description": "HLS/DASH 字幕：空=不下载；all=全部字幕轨；或逗号分隔语言码（zh,en）；保存为 <name>.<lang>.vtt"},
			"audioLang":             map[string]any{"type": "string", "description": "DASH 音轨语言（空=最高码率；如 zh/en）"},
			"tlsCAFile":             map[string]any{"type": "string", "description": "自定义 CA 证书 PEM 文件（替代系统根证书）"},
			"tlsClientCert":         map[string]any{"type": "string", "description": "客户端证书 PEM（mTLS；需同时给 tlsClientKey）"},
			"tlsClientKey":          map[string]any{"type": "string", "description": "客户端私钥 PEM"},
			"tlsInsecureSkipVerify": map[string]any{"type": "boolean", "description": "显式跳过 TLS 证书校验（危险，仅测试/受控环境；默认 false）"},
			"netrc":                 map[string]any{"type": "boolean", "description": "使用 ~/.netrc（或 $NETRC）里的 host 凭据做 Basic Auth（请求未自带 Authorization 时）"},
			"netrcFile":             map[string]any{"type": "string", "description": "自定义 netrc 文件路径"},
			"startAt":               map[string]any{"type": "integer", "description": "定时开始时间（Unix 毫秒；0/省略=立即；到点前任务保持 queued）"},
			"saveCookies":           map[string]any{"type": "string", "description": "任务结束时把本次见到的 Cookie 写回该文件（0600；空=不保存）"},
			"h3Connections":         map[string]any{"type": "integer", "description": "HTTP/3 每 host 并行 QUIC 连接数（0/省略=自动 min(4,connections)，1=单连接，2..16=显式）"},
			"h3CongestionControl":   map[string]any{"type": "string", "enum": []string{"newreno", "prague"}, "description": "HTTP/3 拥塞控制（默认关闭=NewReno；prague 为实验性、需 ECN；quic-go 无 BBR）"},
			"h3MaxStreamWindow":     map[string]any{"type": "integer", "description": "HTTP/3 最大 stream 接收窗口（字节；0/省略=quic-go 默认 6MiB；默认关闭此项调优）"},
			"h3MaxConnWindow":       map[string]any{"type": "integer", "description": "HTTP/3 最大连接接收窗口（字节；0/省略=quic-go 默认 15MiB；默认关闭此项调优）"},
		},
		"additionalProperties": true,
	}
	statusSchema := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"id": map[string]any{"type": "string", "description": "任务 id；省略则返回全部任务"}},
		"additionalProperties": true,
	}
	waitSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id":        map[string]any{"type": "string"},
			"timeoutMs": map[string]any{"type": "integer", "description": "等待超时（默认 120000ms，上限 600000ms）"},
		},
		"required":             []string{"id"},
		"additionalProperties": true,
	}
	controlSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"pause", "resume", "cancel", "retry", "remove", "limit", "pauseAll", "resumeAll", "clear"}, "description": "控制动作"},
			"id":     map[string]any{"type": "string", "description": "任务 id（remove/pause/resume/cancel/retry/limit 按任务需要）"},
			"rate":   map[string]any{"type": "integer", "description": "limit 的速率（字节/秒，0 不限）"},
		},
		"required":             []string{"action"},
		"additionalProperties": true,
	}
	probeSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url":                 map[string]any{"type": "string"},
			"headers":             map[string]any{"type": "object", "additionalProperties": true},
			"userAgent":           map[string]any{"type": "string"},
			"allowPrivateNetwork": map[string]any{"type": "boolean", "description": "允许访问内网/回环（默认 false：SSRF 防护）"},
		},
		"required":             []string{"url"},
		"additionalProperties": true,
	}
	resolveSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url":     map[string]any{"type": "string"},
			"options": map[string]any{"type": "object", "additionalProperties": true, "description": "engine.Options 字段对象；也可把字段直接写在顶层"},
		},
		"required":             []string{"url"},
		"additionalProperties": true,
	}
	btSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id":     map[string]any{"type": "string"},
			"detail": map[string]any{"type": "boolean", "description": "true = 附 peer 与分片明细"},
		},
		"additionalProperties": true,
	}
	verifySchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":     map[string]any{"type": "string", "description": "本地文件路径"},
			"checksum": map[string]any{"type": "string", "description": "裸 hex / algo:hex / SRI（md5/sha1/sha256/sha512）"},
		},
		"required":             []string{"path", "checksum"},
		"additionalProperties": true,
	}
	extSchema := map[string]any{"type": "object", "properties": map[string]any{
		"action":   map[string]any{"type": "string", "enum": []string{"list", "install", "uninstall", "test", "validate"}, "description": "动作（默认 list）"},
		"manifest": map[string]any{"type": "object", "additionalProperties": true, "description": "扩展清单：单扩展对象 / 数组 / {extensions:[...]}"},
		"name":     map[string]any{"type": "string", "description": "uninstall / test 时的扩展名"},
	}, "additionalProperties": true}

	defs := []map[string]any{
		{"name": "download", "description": "创建下载任务（支持 HTTP/FTP/SFTP/Metalink/HLS/DASH/BT/ED2K、镜像、校验、解析器、递归、解压/分类/脚本/webhook、BT 做种）；默认立即返回任务 id，waitMs>0 等待完成。", "inputSchema": downloadSchema},
		{"name": "status", "description": "查询任务列表或单个任务状态（含进度、大小、错误、后处理/做种状态）。", "inputSchema": statusSchema},
		{"name": "wait", "description": "等待指定任务完成（含后处理），返回最终任务状态。", "inputSchema": waitSchema},
		{"name": "control", "description": "控制任务：pause/resume/cancel/retry/remove/limit/pauseAll/resumeAll/clear。", "inputSchema": controlSchema},
		{"name": "probe", "description": "协议探测：识别协议、大小、Range、ETag、文件名、Content-Type、是否 HTML。", "inputSchema": probeSchema},
		{"name": "resolve", "description": "只解析不下载：视频页/播放列表/网盘分享/FTP 目录树/递归网页；返回直链列表、relDir、sharePage 提示；敏感请求头脱敏。", "inputSchema": resolveSchema},
		{"name": "bt", "description": "查看 BT 任务的 tracker/peer/分片/流量/分享率统计。", "inputSchema": btSchema},
		{"name": "verify", "description": "校验本地文件摘要（md5/sha1/sha256/sha512）。", "inputSchema": verifySchema},
		{"name": "extensions", "description": "扩展管理：action=list（默认，列出扩展与功能）/ install（manifest 持久化到 stateDir/extensions.json）/ uninstall（name）/ test（校验 command 可执行）/ validate（仅校验不注册）。", "inputSchema": extSchema},
		{"name": "protocols", "description": "列出支持的协议及其实现状态。", "inputSchema": extSchema},
		{"name": "rpc", "description": "启动/查看/停止 aria2 JSON-RPC 兼容端点（供 AriaNg/aria2 脚本等客户端连接）。action=start 时默认监听 127.0.0.1:6800，可传 listen/secret；非回环监听必须提供 secret。status 查看运行中的端点；stop 停止（listen 省略或 all 停止全部）。", "inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"start", "status", "stop"}, "description": "动作（默认 status）"},
				"listen": map[string]any{"type": "string", "description": "监听地址（默认 127.0.0.1:6800；支持 :0 让系统选端口）"},
				"secret": map[string]any{"type": "string", "description": "aria2 --rpc-secret 风格的令牌（非回环监听必须提供；不会回显）"},
			},
			"additionalProperties": true,
		}},
		{"name": "config", "description": "运行时开关/默认值：get 查看；set/toggle/unset/reset 修改（持久化到 stateDir/settings.json，立即生效）；支持 allowPrivateNetwork/allowHTML/maxConcurrent/globalRate/hostLimit/connections/minSegmentSize/httpMode/muxMode/proxy/autoProxy/resolver/jsRuntime/githubMirrorAuto/verifyResume/fsync/autoExtract/autoClassify/autoSeed/btUpload/ftpsInsecure/autoMirror/githubMirror/category/scheduleWindows（分时计划：本地时间窗数组 [{start,end,days,rate,pause}]，窗口内限速或暂停，窗口外恢复基础全局限速）。", "inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"get", "set", "unset", "toggle", "reset"}, "description": "动作（默认 get）"},
				"key":    map[string]any{"type": "string", "description": "开关名（set/unset/toggle 需要）"},
				"value":  map[string]any{"description": "set 的值（bool/int/string；也可用字符串 true/false）"},
			},
			"additionalProperties": true,
		}},
	}
	// 兼容插件工具名的别名（tools/call 可直接用；tools/list 也列出；按名字排序保证输出稳定）
	aliases := make([]string, 0, len(mcpToolAliases))
	for alias := range mcpToolAliases {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		target := mcpToolAliases[alias]
		for _, d := range defs {
			if d["name"] == target {
				defs = append(defs, map[string]any{"name": alias, "description": fmt.Sprintf("（别名，等价于 %s）%v", target, d["description"]), "inputSchema": d["inputSchema"]})
				break
			}
		}
	}
	return defs
}

// cmdMCP 启动 MCP stdio 服务（JSON-RPC 2.0，行分隔）。与 serve（NDJSON）完全独立。
func cmdMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	stateDir := fs.String("state", defaultStateDir(), "state dir")
	defaultDir := fs.String("dir", "", "default download dir (default first --allow-dir or .)")
	maxConcurrent := fs.Int("max-concurrent", 0, "max concurrent tasks")
	globalRate := fs.Int64("global-rate", 0, "global rate limit")
	hostLimit := fs.Int("host-limit", 32, "per-host connection limit")
	resume := fs.Bool("resume", false, "resume paused tasks on start")
	httpListen := fs.String("http", "", "serve MCP over HTTP/SSE on this loopback address (e.g. 127.0.0.1:8090); empty = stdio")
	allowPrivate := fs.Bool("allow-private", false, "allow private/loopback network targets (default: blocked by SSRF guard)")
	allowHTML := fs.Bool("allow-html", false, "allow downloading HTML responses as files")
	allowDirs := mirrorFlag{}
	fs.Var(&allowDirs, "allow-dir", "restrict download dirs to these roots (repeatable; empty = unrestricted)")
	mirrorPrefixes := mirrorFlag{}
	fs.Var(&mirrorPrefixes, "mirror-prefix", "mirror prefix for autoMirror (repeatable)")
	overseasHosts := mirrorFlag{}
	fs.Var(&overseasHosts, "overseas-host", "host suffix routed via proxy when autoProxy (repeatable)")
	extensions := mirrorFlag{}
	fs.Var(&extensions, "extension", "extension manifest JSON (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	roots, rerr := resolveAllowedDirs([]string(allowDirs))
	if rerr != nil {
		fmt.Fprintln(os.Stderr, "allow-dir 配置无效:", rerr)
		return 2
	}
	for _, msg := range loadExtensions([]string(extensions)) {
		fmt.Fprintln(os.Stderr, "扩展加载失败:", msg)
	}
	var rpcHubPtr atomic.Pointer[rpcHub]
	eng := engine.NewWithConfig(*stateDir, engine.Config{
		MaxConcurrent: *maxConcurrent, GlobalRate: *globalRate, HostLimit: *hostLimit,
		MirrorPrefixes: []string(mirrorPrefixes), OverseasHosts: []string(overseasHosts),
		AllowPrivateNetwork: *allowPrivate,
		AllowedDirRoots:     roots,
	}, func(ev engine.Event) {
		// MCP 当前不发送主动事件通知（客户端用 status/wait 查询）；避免向 stdout 写非 JSON-RPC 行。
		// 但进程内启动的 aria2 RPC 端点需要引擎事件来维护实时速度。
		if h := rpcHubPtr.Load(); h != nil {
			h.handleEvent(ev)
		}
	})
	if *resume {
		eng.ResumeAll()
	}
	hub := newRPCHub(eng, *stateDir)
	rpcHubPtr.Store(hub)
	defer hub.stopAll()
	for _, msg := range engine.LoadInstalledExtensions(*stateDir) {
		fmt.Fprintln(os.Stderr, "已安装扩展加载失败:", msg)
	}
	srv := newMCPServer(eng, mcpServerConfig{allowedRoots: roots, defaultDir: *defaultDir, allowHTML: *allowHTML, hub: hub, stateDir: *stateDir})
	if addr := strings.TrimSpace(*httpListen); addr != "" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		fmt.Fprintf(os.Stderr, "tts-kernel mcp: HTTP/SSE listening on http://%s/sse (loopback only)\n", addr)
		if err := runMCPHTTP(ctx, srv, addr); err != nil {
			fmt.Fprintln(os.Stderr, "mcp http:", err)
			return 1
		}
		return 0
	}

	var outMu sync.Mutex
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)
	write := func(v any) {
		outMu.Lock()
		defer outMu.Unlock()
		_ = encoder.Encode(v)
	}
	writeError := func(id json.RawMessage, err *mcpRPCError) {
		if len(id) == 0 || string(id) == "null" {
			id = json.RawMessage("null")
		}
		write(mcpResponse{JSONRPC: "2.0", ID: id, Error: err})
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req mcpRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			writeError(nil, &mcpRPCError{Code: -32700, Message: "Parse error: " + err.Error()})
			continue
		}
		isNotification := len(req.ID) == 0 || string(req.ID) == "null"
		result, rpcErr := srv.handleRequest(req)
		if isNotification {
			continue
		}
		if rpcErr != nil {
			writeError(req.ID, rpcErr)
			continue
		}
		write(mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "mcp stdin:", err)
		return 1
	}
	return 0
}

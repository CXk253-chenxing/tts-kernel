package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tts-kernel/internal/engine"
)

func TestMCPHTTPSSEInitializeAndToolList(t *testing.T) {
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	srv := newMCPServer(eng, mcpServerConfig{})
	tr := newMCPHTTPTransport(srv)
	hs := httptest.NewServer(tr.handler())
	defer hs.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, hs.URL+"/sse", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /sse: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(resp.Body)
	// 读 endpoint 事件
	event, data := readSSEEvent(t, reader)
	if event != "endpoint" || !strings.HasPrefix(data, "/messages?sessionId=") {
		t.Fatalf("unexpected endpoint event: %q %q", event, data)
	}
	endpoint := hs.URL + data

	post := func(body string) {
		pr, err := http.Post(endpoint, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		defer pr.Body.Close()
		if pr.StatusCode != http.StatusAccepted {
			t.Fatalf("POST status=%d", pr.StatusCode)
		}
	}
	post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	ev, payload := readSSEEvent(t, reader)
	if ev != "message" {
		t.Fatalf("expected message event, got %q", ev)
	}
	var initResp map[string]any
	if err := json.Unmarshal([]byte(payload), &initResp); err != nil {
		t.Fatalf("bad init json: %v (%s)", err, payload)
	}
	if initResp["result"] == nil {
		t.Fatalf("initialize response missing result: %s", payload)
	}
	post(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	_, payload2 := readSSEEvent(t, reader)
	var listResp map[string]any
	_ = json.Unmarshal([]byte(payload2), &listResp)
	res, _ := listResp["result"].(map[string]any)
	tools, _ := res["tools"].([]any)
	if len(tools) < 5 {
		t.Fatalf("tools/list too short: %s", payload2)
	}
}

func readSSEEvent(t *testing.T, r *bufio.Reader) (string, string) {
	t.Helper()
	var event, data string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if event != "" || data != "" {
				return event, data
			}
			continue
		}
		if strings.HasPrefix(line, "event: ") {
			event = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			data = strings.TrimPrefix(line, "data: ")
		}
	}
}

func TestMCPHTTPRejectsNonLoopback(t *testing.T) {
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	srv := newMCPServer(eng, mcpServerConfig{})
	err := runMCPHTTP(context.Background(), srv, "0.0.0.0:0")
	if err == nil || !strings.Contains(err.Error(), "回环") {
		t.Fatalf("非回环监听应被拒绝: %v", err)
	}
}

func TestMCPHTTPHealth(t *testing.T) {
	eng := engine.NewWithConfig(t.TempDir(), engine.Config{}, nil)
	srv := newMCPServer(eng, mcpServerConfig{})
	tr := newMCPHTTPTransport(srv)
	hs := httptest.NewServer(tr.handler())
	defer hs.Close()
	resp, err := http.Get(hs.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("health status=%d", resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out["ok"] != true {
		t.Fatalf("health body=%v", out)
	}
	_ = fmt.Sprint(out)
}

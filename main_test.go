package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// NDJSON 顶层字段 / options 白名单校验。
func TestValidateServeRequest(t *testing.T) {
	ok := map[string]json.RawMessage{"op": json.RawMessage(`"list"`)}
	if msg := validateServeRequest(ok); msg != "" {
		t.Fatalf("valid request rejected: %s", msg)
	}
	if msg := validateServeRequest(map[string]json.RawMessage{"op": json.RawMessage(`"add"`), "data": json.RawMessage(`"abc"`)}); !strings.Contains(msg, "内联二进制") {
		t.Fatalf("binary field not rejected: %s", msg)
	}
	if msg := validateServeRequest(map[string]json.RawMessage{"op": json.RawMessage(`"add"`), "evil": json.RawMessage(`1`)}); !strings.Contains(msg, "unknown field") {
		t.Fatalf("unknown field not rejected: %s", msg)
	}
	if msg := validateServeRequest(map[string]json.RawMessage{"op": json.RawMessage(`"add"`), "options": json.RawMessage(`{"foo":1}`)}); !strings.Contains(msg, "unknown option") {
		t.Fatalf("unknown option not rejected: %s", msg)
	}
	if msg := validateServeRequest(map[string]json.RawMessage{"op": json.RawMessage(`"add"`), "options": json.RawMessage(`{"dir":"/tmp","connections":4}`)}); msg != "" {
		t.Fatalf("valid options rejected: %s", msg)
	}
}

// TestServeLongOpsDoNotBlockOthers：add / resolve 是长操作，必须放到 goroutine 里，
// 否则它们执行期间（最长 100~120s）list / pause / cancel / remove 全部被串行阻塞，
// UI 轮询会卡死、暂停/取消也点不动。这里用慢 JS 解析器制造 1.5s 的 resolve，验证 list 回执先到。
func TestServeLongOpsDoNotBlockOthers(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "slow.mjs")
	if err := os.WriteFile(script, []byte("setTimeout(() => console.log(JSON.stringify({ url: 'https://example.com/x.bin' })), 1500)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = inR, outW
	defer func() { os.Stdin, os.Stdout = oldIn, oldOut }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmdServe([]string{"--state", filepath.Join(dir, "state")})
		_ = inR.Close()
		_ = outW.Close()
	}()

	// 先发长操作 resolve，再立刻发 list
	if _, err := fmt.Fprintf(inW, `{"op":"resolve","rid":"r1","url":"https://share.example/x","options":{"resolver":"js","resolverScript":%q}}`+"\n", script); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(inW, `{"op":"list","rid":"r2"}`+"\n"); err != nil {
		t.Fatal(err)
	}

	type reply struct {
		rid string
		ev  string
	}
	replies := make(chan reply, 8)
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue
			}
			rid, _ := m["rid"].(string)
			ev, _ := m["ev"].(string)
			if rid != "" && (ev == "list" || ev == "resolved" || ev == "error") {
				replies <- reply{rid: rid, ev: ev}
			}
		}
	}()

	var order []string
	timeout := time.After(10 * time.Second)
	for len(order) < 2 {
		select {
		case r := <-replies:
			order = append(order, r.rid+":"+r.ev)
		case <-timeout:
			t.Fatalf("等待回执超时，已收到 %v", order)
		}
	}
	if order[0] != "r2:list" || order[1] != "r1:resolved" {
		t.Fatalf("长操作 resolve 期间 list 应能先返回（实际顺序 %v）", order)
	}
	_ = inW.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("serve 未退出")
	}
}

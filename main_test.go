package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"tts-kernel/internal/engine"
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
	if msg := validateServeRequest(map[string]json.RawMessage{"op": json.RawMessage(`"add"`), "options": json.RawMessage(`{"blockPrivateNetwork":true,"allowPrivateNetwork":false}`)}); msg != "" {
		t.Fatalf("blockPrivateNetwork option rejected: %s", msg)
	}
	if msg := validateServeRequest(map[string]json.RawMessage{"op": json.RawMessage(`"add"`), "options": json.RawMessage(`{"digestAuth":true,"ntlmAuth":true,"audioLang":"zh","subtitles":"all","startAt":1700000000000,"cookies":"c.txt","saveCookies":"s.txt","stripeMirrors":true,"tlsCAFile":"ca.pem","netrc":true}`)}); msg != "" {
		t.Fatalf("新任务选项被白名单拒绝: %s", msg)
	}
}

// TestOptionsAllowlistCoversEngineOptions 防止 engine.Options 新增字段后忘记同步 NDJSON 白名单
// （插件通过 NDJSON add 传选项，漏加会报 unknown option）。
func TestOptionsAllowlistCoversEngineOptions(t *testing.T) {
	typ := reflect.TypeOf(engine.Options{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.PkgPath != "" { // 未导出字段不会出现在 JSON
			continue
		}
		tag := strings.Split(f.Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		if !optionsAllowedFields[tag] {
			t.Errorf("engine.Options 字段 %s 的 json 标签 %q 未加入 optionsAllowedFields（NDJSON add 会拒绝该选项）", f.Name, tag)
		}
	}
}

// TestServeLongOpsDoNotBlockOthers：add / resolve 是长操作，必须放到 goroutine 里，
// 否则它们执行期间（最长 100~120s）list / pause / cancel / remove 全部被串行阻塞，
// UI 轮询会卡死、暂停/取消也点不动。这里用慢 JS 解析器制造 1.5s 的 resolve，验证 list 回执先到。
func TestServeLongOpsDoNotBlockOthers(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "slow.mjs")
	// 默认 jsRuntime 是内置 goja 沙箱（没有 setTimeout）：用忙等制造 1.5s 的慢解析
	if err := os.WriteFile(script, []byte("const end = Date.now() + 1500; while (Date.now() < end) {} console.log(JSON.stringify({ url: 'https://example.com/x.bin' }))\n"), 0o644); err != nil {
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

// TestServeExtensionRegistry：NDJSON 扩展注册通道（register/extensions/unregister）。
func TestServeExtensionRegistry(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "ext.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho '{}'\n"), 0o755); err != nil {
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

	reqs := []string{
		`{"op":"register","rid":"r1","extension":{"name":"demo","command":` + fmt.Sprintf("%q", script) + `,"schemes":["myproto"]}}`,
		`{"op":"register","rid":"r2","feature":{"name":"demo-feature","version":"1.0.0"}}`,
		`{"op":"extensions","rid":"r3"}`,
		`{"op":"unregister","rid":"r4","name":"demo"}`,
		`{"op":"extensions","rid":"r5"}`,
	}
	for _, r := range reqs {
		if _, err := fmt.Fprintln(inW, r); err != nil {
			t.Fatal(err)
		}
	}
	replies := map[string]map[string]any{}
	sc := bufio.NewScanner(outR)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	deadline := time.After(10 * time.Second)
	got := make(chan map[string]any, 16)
	go func() {
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil && m["rid"] != nil {
				got <- m
			}
		}
	}()
	for len(replies) < len(reqs) {
		select {
		case m := <-got:
			replies[fmt.Sprint(m["rid"])] = m
		case <-deadline:
			t.Fatalf("等待扩展注册回执超时，已收到 %v", replies)
		}
	}
	for _, rid := range []string{"r1", "r2", "r4"} {
		if replies[rid]["ev"] != "ok" {
			t.Errorf("%s 应成功: %v", rid, replies[rid])
		}
	}
	exts, _ := replies["r3"]["extensions"].([]any)
	if len(exts) != 1 {
		t.Fatalf("r3 应看到 1 个扩展: %v", replies["r3"])
	}
	if f, _ := replies["r3"]["features"].([]any); len(f) != 1 {
		t.Fatalf("r3 应看到 1 个功能: %v", replies["r3"])
	}
	exts5, _ := replies["r5"]["extensions"].([]any)
	if len(exts5) != 0 {
		t.Fatalf("unregister 后不应再有扩展: %v", replies["r5"])
	}
	_ = inW.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("serve 未退出")
	}
}

// 白名单 fail-closed：显式 --allow-dir 全为空/非法时必须报错，不能退化为不限制。
func TestAllowDirFailClosed(t *testing.T) {
	if roots, err := resolveAllowedDirs([]string{"", "   "}); err == nil || len(roots) != 0 {
		t.Fatalf("空 allow-dir 应报错，got roots=%v err=%v", roots, err)
	}
	roots, err := resolveAllowedDirs([]string{"/tmp/allow-a", "/tmp/allow-b"})
	if err != nil || len(roots) != 2 {
		t.Fatalf("合法 allow-dir 失败：%v %v", roots, err)
	}
	if !withinAllowedDir("/tmp/allow-a/sub", roots) || withinAllowedDir("/etc", roots) {
		t.Fatalf("withinAllowedDir 判定异常")
	}
	// 未配置 --allow-dir（roots 为空）时仍是不限制；显式配置但解析为空会先在 resolveAllowedDirs 报错。
	if !withinAllowedDir("/tmp/anything", nil) {
		t.Fatalf("未配置白名单时应允许任意目录")
	}
	if _, err := resolveAllowedDirs([]string{"relative-ok"}); err != nil {
		t.Fatalf("相对路径应转成绝对路径：%v", err)
	}
}

// TestServeRPCStartStatusStop：NDJSON serve 也能按需启停 aria2 JSON-RPC 兼容端点。
func TestServeRPCStartStatusStop(t *testing.T) {
	dir := t.TempDir()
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

	replies := make(chan map[string]any, 32)
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				replies <- m
			}
		}
	}()
	waitReply := func(rid string) map[string]any {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case m := <-replies:
				if m["rid"] != rid {
					continue
				}
				if m["ev"] == "error" {
					t.Fatalf("%s 返回错误: %v", rid, m["message"])
				}
				if m["ev"] == "rpc" {
					return m
				}
			case <-deadline:
				t.Fatalf("等待 %s 回执超时", rid)
			}
		}
	}

	if _, err := fmt.Fprintln(inW, `{"op":"rpc-start","rid":"r1","listen":"127.0.0.1:0","secret":"s3cret"}`); err != nil {
		t.Fatal(err)
	}
	started := waitReply("r1")
	server, _ := started["server"].(map[string]any)
	url, _ := server["url"].(string)
	listen, _ := server["listen"].(string)
	if url == "" || listen == "" {
		t.Fatalf("rpc-start 回执缺少端点: %v", started)
	}
	if _, leaked := server["secret"]; leaked {
		t.Fatalf("rpc-start 回执不应包含 secret 明文: %v", server)
	}

	// 通过 aria2 JSON-RPC 调用 getVersion（带 token）。
	body := `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion","params":["token:s3cret"]}`
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST rpc: %v", err)
	}
	var rpcResp map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
		t.Fatalf("decode rpc: %v", err)
	}
	_ = resp.Body.Close()
	if rpcResp["error"] != nil {
		t.Fatalf("aria2.getVersion 失败: %v", rpcResp["error"])
	}
	ver, _ := rpcResp["result"].(map[string]any)
	if ver["version"] == "" || ver["version"] == nil {
		t.Fatalf("getVersion 缺少 version: %v", rpcResp)
	}

	if _, err := fmt.Fprintln(inW, `{"op":"rpc-status","rid":"r2"}`); err != nil {
		t.Fatal(err)
	}
	status := waitReply("r2")
	if servers, _ := status["servers"].([]any); len(servers) != 1 {
		t.Fatalf("rpc-status 应有 1 个端点: %v", status)
	}

	if _, err := fmt.Fprintf(inW, `{"op":"rpc-stop","rid":"r3","listen":%q}`+"\n", listen); err != nil {
		t.Fatal(err)
	}
	stopped := waitReply("r3")
	if servers, _ := stopped["servers"].([]any); len(servers) != 0 {
		t.Fatalf("rpc-stop 后应无端点: %v", stopped)
	}
	// 停止后端口应拒绝连接
	if _, err := http.Post(url, "application/json", strings.NewReader(body)); err == nil {
		t.Fatal("rpc-stop 后仍可连接")
	}

	if _, err := fmt.Fprintln(inW, `{"op":"shutdown","rid":"r4"}`); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("serve 未退出")
	}
}

// TestCmdDetectAllowPrivate：detect 子命令支持 --state 与 --allow-private（与 fetch/resolve 一致）。
func TestCmdDetectAllowPrivate(t *testing.T) {
	payload := bytes.Repeat([]byte("d"), 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		if rng := r.Header.Get("Range"); rng != "" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(payload)))
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:1])
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	code := cmdDetect([]string{"--state", t.TempDir(), "--allow-private", srv.URL + "/x.bin"})
	_ = w.Close()
	os.Stdout = old
	raw, _ := io.ReadAll(r)
	_ = r.Close()
	if code != 0 {
		t.Fatalf("detect 退出码=%d out=%s", code, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("detect 输出不是 JSON: %v %s", err, raw)
	}
	if out["protocol"] != "http" || out["total"] != float64(len(payload)) {
		t.Fatalf("detect 结果不对: %v", out)
	}
}

// allow-dir 按真实路径校验：白名单内的符号链接目录（及父级符号链接）指向外部时必须拒绝。
func TestWithinAllowedDirRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "allowed")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	roots := []string{allowed}
	link := filepath.Join(allowed, "downloads")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink 不可用: %v", err)
	}
	if withinAllowedDir(link, roots) {
		t.Fatalf("白名单内指向外部的符号链接目录应被拒绝")
	}
	if withinAllowedDir(filepath.Join(link, "sub"), roots) {
		t.Fatalf("符号链接目录下的子目录同样应被拒绝")
	}
	// 父级是符号链接（parent-link -> outside）时也应拒绝
	parentLink := filepath.Join(root, "parent-link")
	if err := os.Symlink(outside, parentLink); err != nil {
		t.Fatal(err)
	}
	if withinAllowedDir(filepath.Join(parentLink, "x"), roots) {
		t.Fatalf("父级符号链接应被拒绝")
	}
	// 白名单内普通目录与尚不存在的子目录仍允许
	if !withinAllowedDir(filepath.Join(allowed, "sub", "deep"), roots) {
		t.Fatalf("白名单内普通子目录应允许")
	}
	// 符号链接指向白名单内部时应允许
	inner := filepath.Join(allowed, "real")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	innerLink := filepath.Join(root, "inner-link")
	if err := os.Symlink(inner, innerLink); err != nil {
		t.Fatal(err)
	}
	if !withinAllowedDir(innerLink, roots) {
		t.Fatalf("解析后位于白名单内的符号链接应允许")
	}
}

// NDJSON setdir：白名单外路径必须拒绝且不在磁盘上提前创建目录；空 dir 重置默认目录也不能绕过白名单。
func TestServeSetDirAllowDirSideEffects(t *testing.T) {
	base := t.TempDir()
	allowed := filepath.Join(base, "allowed")
	outside := filepath.Join(base, "outside")
	_ = os.MkdirAll(allowed, 0o755)
	_ = os.MkdirAll(outside, 0o755)
	t.Setenv("TTS_DIR", outside) // defaultDownloadDir() 指向白名单外
	t.Setenv("TTS_CONFIG", filepath.Join(base, "cfg", "config.json"))
	t.Setenv("TTS_ALLOW_PRIVATE_NETWORK", "")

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
		_ = cmdServe([]string{"--state", filepath.Join(base, "state"), "--dir", allowed, "--allow-dir", allowed})
		_ = inR.Close()
		_ = outW.Close()
	}()
	defer func() {
		_, _ = inW.Write([]byte(`{"op":"shutdown","rid":"bye"}` + "\n"))
		_ = inW.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		_ = outR.Close()
	}()

	replies := make(chan map[string]any, 16)
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				replies <- m
			}
		}
	}()
	call := func(rid, line string) map[string]any {
		t.Helper()
		if _, err := inW.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
		deadline := time.After(5 * time.Second)
		for {
			select {
			case m := <-replies:
				if m["rid"] == rid {
					return m
				}
			case <-deadline:
				t.Fatalf("等待 %s 回执超时", rid)
			}
		}
	}

	target := filepath.Join(outside, "should-not-exist", "sub")
	m1 := call("s1", `{"op":"setdir","dir":`+strconv.Quote(target)+`,"rid":"s1"}`)
	if m1["ev"] != "error" {
		t.Fatalf("白名单外 setdir 应返回 error：%v", m1)
	}
	if _, serr := os.Stat(filepath.Join(outside, "should-not-exist")); !os.IsNotExist(serr) {
		t.Fatalf("被拒绝的白名单外目录不应在磁盘上被创建：serr=%v", serr)
	}
	// 空 dir 重置默认目录（TTS_DIR=outside 在白名单外）也应被拒，不能悄悄改成白名单外
	m2 := call("s2", `{"op":"setdir","dir":"","rid":"s2"}`)
	if m2["ev"] != "error" {
		t.Fatalf("默认目录在白名单外时 setdir 空值应拒绝：%v", m2)
	}
	// getdir 仍是启动时的 allowed
	m3 := call("s3", `{"op":"getdir","rid":"s3"}`)
	gotDir, _ := filepath.Abs(m3["dir"].(string))
	wantDir, _ := filepath.Abs(allowed)
	if gotDir != wantDir {
		t.Fatalf("setdir 失败后默认目录不应改变：got %s want %s", gotDir, wantDir)
	}
}

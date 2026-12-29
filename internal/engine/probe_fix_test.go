package engine

import (
	"bytes"
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// 自动测速选出的协议只写 AppliedHTTPMode，不持久化到 Options.HTTPMode。
func TestHTTPAutoProtocolNotPersistedToOptions(t *testing.T) {
	oldMin := http2ProbeMinSize
	http2ProbeMinSize = 1 << 20
	defer func() { http2ProbeMinSize = oldMin }()
	payload := makePayload(2 << 20)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f.bin", time.Time{}, bytes.NewReader(payload))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	tr2 := httpClient.Transport.(*http.Transport)
	old2 := tr2.TLSClientConfig
	tr2.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}}
	old1 := http1Transport.TLSClientConfig
	http1Transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}}
	defer func() {
		tr2.TLSClientConfig = old2
		http1Transport.TLSClientConfig = old1
	}()

	stateDir := t.TempDir()
	eng := New(stateDir, nil)
	task, err := eng.Add(srv.URL+"/f.bin", Options{Dir: t.TempDir(), Connections: 4, MinSegmentSize: 256 << 10})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Options.HTTPMode != "" {
		t.Fatalf("Options.HTTPMode 应保持空/auto，实际 %q", done.Options.HTTPMode)
	}
	if done.AppliedHTTPMode != "h1" && done.AppliedHTTPMode != "h2" {
		t.Fatalf("AppliedHTTPMode 应记录本次选用协议，实际 %q", done.AppliedHTTPMode)
	}
	eng.saveState(eng.get(task.ID))
	// 重启后加载持久化状态，Options.HTTPMode 仍是空/auto
	eng2 := New(stateDir, nil)
	v, ok := eng2.ListViews()[0], len(eng2.ListViews()) > 0
	if !ok {
		t.Fatal("重启后应能加载任务")
	}
	if v.Options.HTTPMode != "" {
		t.Fatalf("持久化任务恢复后 Options.HTTPMode 被固化为 %q", v.Options.HTTPMode)
	}
}

// 测速两路都失败（服务器 500）时 chooseHTTPMode 返回 ok=false，且不污染 host 缓存与任务 Options。
func TestChooseHTTPModeAllFailedReturnsFalse(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	tr2 := httpClient.Transport.(*http.Transport)
	old2 := tr2.TLSClientConfig
	tr2.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}}
	defer func() { tr2.TLSClientConfig = old2 }()

	eng := New(t.TempDir(), nil)
	ts := &taskState{task: Task{URL: srv.URL + "/f.bin"}}
	chosen, ok := eng.chooseHTTPMode(context.Background(), ts, Options{}, 64<<20, srv.URL+"/f.bin")
	if ok || chosen != "" {
		t.Fatalf("测速全部失败应返回 ok=false，got chosen=%q ok=%v", chosen, ok)
	}
	if len(eng.h2Prefs) != 0 {
		t.Fatalf("失败测速不应写入 h2Prefs：%v", eng.h2Prefs)
	}
}

// http:// 302 跳转到 https:// 的大文件仍会对重定向后的 HTTPS 地址做测速。
func TestHTTPToHTTPSRedirectStillProbesH2(t *testing.T) {
	oldMin := http2ProbeMinSize
	http2ProbeMinSize = 1 << 20
	defer func() { http2ProbeMinSize = oldMin }()

	payload := makePayload(2 << 20)
	var h2Conns int32
	// TLS 回调里按 ALPN 协议类型统计 H2 连接数
	httpsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			atomic.AddInt32(&h2Conns, 1)
		}
		http.ServeContent(w, r, "f.bin", time.Time{}, bytes.NewReader(payload))
	}))
	httpsSrv.EnableHTTP2 = true
	httpsSrv.StartTLS()
	defer httpsSrv.Close()
	tr2 := httpClient.Transport.(*http.Transport)
	old2 := tr2.TLSClientConfig
	tr2.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}}
	old1 := http1Transport.TLSClientConfig
	http1Transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}}
	defer func() {
		tr2.TLSClientConfig = old2
		http1Transport.TLSClientConfig = old1
	}()

	httpEntry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpsSrv.URL+r.URL.Path, http.StatusFound)
	}))
	defer httpEntry.Close()

	eng := New(t.TempDir(), nil)
	task, err := eng.Add(httpEntry.URL+"/f.bin", Options{Dir: t.TempDir(), Connections: 4, MinSegmentSize: 256 << 10})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.AppliedHTTPMode != "h1" && done.AppliedHTTPMode != "h2" {
		t.Fatalf("http->https 302 大文件应完成测速，applied=%q", done.AppliedHTTPMode)
	}
	if done.ProbeMs <= 0 {
		t.Fatalf("probeMs 应记录测速耗时：%d", done.ProbeMs)
	}
}

// h2Prefs 缓存容量严格不超过 256（即使所有项都未过期也会淘汰最旧项）。
func TestH2PrefsCapStrictlyBounded(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-32767/64000000")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, 64<<10))
	}))
	defer srv.Close()
	tr2 := httpClient.Transport.(*http.Transport)
	old2 := tr2.TLSClientConfig
	tr2.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}}
	defer func() { tr2.TLSClientConfig = old2 }()

	eng := New(t.TempDir(), nil)
	eng.h2Prefs = map[string]h2Pref{}
	for i := 0; i < 256; i++ {
		eng.h2Prefs["host-"+itoa(i)] = h2Pref{useH2: false, at: time.Now()}
	}
	ts := &taskState{task: Task{URL: srv.URL + "/f.bin"}}
	_, _ = eng.chooseHTTPMode(context.Background(), ts, Options{}, 64<<20, srv.URL+"/f.bin")
	if len(eng.h2Prefs) > 256 {
		t.Fatalf("h2Prefs 超过 256 上限：%d", len(eng.h2Prefs))
	}
}

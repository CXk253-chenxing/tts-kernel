package engine

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSettingsDefaultsAndPersistence(t *testing.T) {
	dir := t.TempDir()
	eng := New(dir, nil)
	if err := eng.SetSetting("connections", 6); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("minSegmentSize", "131072"); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("httpMode", "h2"); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("muxMode", "none"); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("resolver", "none"); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("jsRuntime", "node"); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("verifyResume", "true"); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("allowHTML", true); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("githubMirrorAuto", true); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("proxy", "http://127.0.0.1:8888"); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("autoProxy", true); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("fsync", false); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]any{
		"autoExtract": true, "autoClassify": true, "autoSeed": true, "btUpload": true,
		"ftpsInsecure": true, "autoMirror": true, "githubMirror": "https://gh-proxy.com/", "category": "Videos",
	} {
		if err := eng.SetSetting(k, v); err != nil {
			t.Fatalf("SetSetting(%s): %v", k, err)
		}
	}

	// 全局默认填充到新任务 Options；任务显式给出的值优先
	opts := eng.applyDefaultOptions(Options{})
	if opts.Connections != 6 || opts.MinSegmentSize != 131072 || opts.HTTPMode != "h2" || opts.MuxMode != "none" ||
		opts.Resolver != "none" || opts.JSRuntime != "node" || !opts.VerifyResume || !opts.AllowHTML ||
		!opts.GithubMirrorAuto || opts.Proxy != "http://127.0.0.1:8888" || !opts.AutoProxy ||
		!opts.AutoExtract || !opts.AutoClassify || !opts.AutoSeed || !opts.BTUpload || !opts.FTPSInsecure ||
		!opts.AutoMirror || opts.GithubMirror != "https://gh-proxy.com/" || opts.Category != "Videos" {
		t.Fatalf("默认值未应用到 Options: %+v", opts)
	}
	explicit := eng.applyDefaultOptions(Options{Connections: 3, HTTPMode: "h1", Proxy: "http://127.0.0.1:9999"})
	if explicit.Connections != 3 || explicit.HTTPMode != "h1" || explicit.Proxy != "http://127.0.0.1:9999" {
		t.Fatalf("任务显式值被默认值覆盖: %+v", explicit)
	}

	// 持久化：同一 stateDir 新建引擎应读回
	eng2 := New(dir, nil)
	eff, _ := eng2.SettingsView()["effective"].(map[string]any)
	if eff["connections"] != 6 || eff["minSegmentSize"] != int64(131072) || eff["httpMode"] != "h2" ||
		eff["muxMode"] != "none" || eff["resolver"] != "none" || eff["jsRuntime"] != "node" ||
		eff["allowHTML"] != true || eff["verifyResume"] != true || eff["githubMirrorAuto"] != true ||
		eff["autoProxy"] != true || eff["proxy"] != "http://127.0.0.1:8888" || eff["fsync"] != false {
		t.Fatalf("持久化设置未生效: %+v", eff)
	}
	if err := eng2.UnsetSetting("fsync"); err != nil {
		t.Fatal(err)
	}
	if err := eng2.UnsetSetting("connections"); err != nil {
		t.Fatal(err)
	}
	if got := eng2.applyDefaultOptions(Options{}).Connections; got != 0 {
		t.Fatalf("unset connections 后应回退默认（未填充）: %d", got)
	}
	if err := eng2.ResetSettings(); err != nil {
		t.Fatal(err)
	}
	if raw := eng2.SettingsView()["settings"].(map[string]any); len(raw) != 0 {
		t.Fatalf("reset 后 settings 应为空: %v", raw)
	}
}

func TestSettingsRuntimeSwitchesAndAllowHTML(t *testing.T) {
	t.Setenv(envAllowPrivateNetwork, "")
	stateDir := t.TempDir()
	eng := New(stateDir, nil)
	if err := eng.SetSetting("maxConcurrent", 2); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("globalRate", 1000); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("hostLimit", 5); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("blockPrivateNetwork", true); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSetting("allowPrivateNetwork", true); err != nil {
		t.Fatal(err)
	}
	if eng.MaxConcurrent() != 2 || eng.GlobalRate() != 1000 || eng.HostLimit() != 5 || !allowPrivateNetwork(eng, Options{}) {
		t.Fatalf("运行时开关未生效: max=%d rate=%d host=%d priv=%v", eng.MaxConcurrent(), eng.GlobalRate(), eng.HostLimit(), allowPrivateNetwork(eng, Options{}))
	}
	for _, key := range []string{"maxConcurrent", "globalRate", "hostLimit", "allowPrivateNetwork", "blockPrivateNetwork"} {
		if err := eng.UnsetSetting(key); err != nil {
			t.Fatal(err)
		}
	}
	if eng.MaxConcurrent() != 0 || eng.GlobalRate() != 0 || eng.HostLimit() != 32 || !allowPrivateNetwork(eng, Options{}) {
		t.Fatalf("unset 后应回退默认（SSRF 防护关闭）: max=%d rate=%d host=%d priv=%v", eng.MaxConcurrent(), eng.GlobalRate(), eng.HostLimit(), allowPrivateNetwork(eng, Options{}))
	}
	for _, tc := range []struct {
		key string
		val any
	}{
		{"noSuchKey", true},
		{"maxConcurrent", -1},
		{"hostLimit", 0},
		{"connections", 100},
		{"minSegmentSize", 1},
		{"httpMode", "h4"},
		{"muxMode", "bad"},
		{"proxy", "socks4://x"},
		{"allowHTML", "maybe"},
	} {
		if err := eng.SetSetting(tc.key, tc.val); err == nil {
			t.Errorf("SetSetting(%q=%v) 应报错", tc.key, tc.val)
		}
	}

	html := []byte("<html><body>share page not a file</body></html>")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(html)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	task, _ := eng.Add(srv.URL+"/page.bin", Options{Dir: dir, Connections: 1})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusFailed {
		t.Fatalf("allowHTML 默认关闭时应拒绝 HTML: status=%s err=%s", done.Status, done.Error)
	}
	if err := eng.SetSetting("allowHTML", true); err != nil {
		t.Fatal(err)
	}
	task2, _ := eng.Add(srv.URL+"/page2.bin", Options{Dir: dir, Connections: 1})
	done2, err := eng.Wait(ctx, task2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done2.Status != StatusCompleted {
		t.Fatalf("allowHTML=true 应允许 HTML: status=%s err=%s", done2.Status, done2.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done2.Name))
	if !bytes.Equal(got, html) {
		t.Fatalf("HTML 内容不匹配: %q", got)
	}
}

func TestSettingsAllowsSOCKS5Proxy(t *testing.T) {
	eng := New(t.TempDir(), nil)
	for _, p := range []string{"socks5://127.0.0.1:1080", "socks5h://user:pass@127.0.0.1:1080"} {
		if err := eng.SetSetting("proxy", p); err != nil {
			t.Fatalf("SetSetting(proxy=%q): %v", p, err)
		}
	}
}

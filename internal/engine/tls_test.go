package engine

import (
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tlsRangeServer(payload []byte) *httptest.Server {
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		var start, end int
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			start, end = 0, len(payload)-1
		}
		if end >= len(payload) || end < start {
			end = len(payload) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
}

func runTLSProbe(t *testing.T, url string, opts Options) error {
	t.Helper()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	task, err := eng.Add(url, opts)
	if err != nil {
		return err
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		return err
	}
	if done.Status != StatusCompleted {
		return fmt.Errorf("status=%s err=%s", done.Status, done.Error)
	}
	return nil
}

func TestTLSInsecureSkipVerifyExplicit(t *testing.T) {
	payload := makePayload(128 << 10)
	srv := tlsRangeServer(payload)
	defer srv.Close()

	// 默认应校验失败（自签证书）
	if err := runTLSProbe(t, srv.URL+"/f.bin", Options{Dir: t.TempDir(), Name: "f.bin", Connections: 1}); err == nil {
		t.Fatal("默认应拒绝自签证书")
	}
	// 显式跳过校验应成功
	if err := runTLSProbe(t, srv.URL+"/f.bin", Options{
		Dir: t.TempDir(), Name: "f.bin", Connections: 1, TLSInsecureSkipVerify: true,
	}); err != nil {
		t.Fatalf("tlsInsecureSkipVerify 应放行: %v", err)
	}
}

func TestTLSCustomCAFile(t *testing.T) {
	payload := makePayload(64 << 10)
	srv := tlsRangeServer(payload)
	defer srv.Close()
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runTLSProbe(t, srv.URL+"/f.bin", Options{
		Dir: t.TempDir(), Name: "f.bin", Connections: 1, TLSCAFile: caFile,
	}); err != nil {
		t.Fatalf("自定义 CA 应通过校验: %v", err)
	}
	// 无效 CA 文件应在创建任务时就被拒绝
	badCA := filepath.Join(t.TempDir(), "bad.pem")
	_ = os.WriteFile(badCA, []byte("not a cert"), 0o600)
	eng := New(t.TempDir(), nil)
	if _, err := eng.Add(srv.URL+"/f.bin", Options{Dir: t.TempDir(), Name: "f.bin", TLSCAFile: badCA}); err == nil || !strings.Contains(err.Error(), "CA") {
		t.Fatalf("无效 CA 文件应报错: %v", err)
	}
	// 只给证书不给私钥应报错
	if _, err := eng.Add(srv.URL+"/f.bin", Options{Dir: t.TempDir(), Name: "f.bin", TLSClientCert: caFile}); err == nil {
		t.Fatal("只给客户端证书不给私钥应报错")
	}
}

func TestNetrcBasicAuth(t *testing.T) {
	payload := makePayload(64 << 10)
	needAuth := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if needAuth {
			u, p, ok := r.BasicAuth()
			if !ok || u != "alice" || p != "s3cret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		var start, end int
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			start, end = 0, len(payload)-1
		}
		if end >= len(payload) || end < start {
			end = len(payload) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
	defer srv.Close()
	netrc := filepath.Join(t.TempDir(), "netrc")
	if err := os.WriteFile(netrc, []byte("machine 127.0.0.1 login alice password s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 无 netrc：应 401 失败
	if err := runTLSProbe(t, srv.URL+"/f.bin", Options{Dir: t.TempDir(), Name: "f.bin", Connections: 1, Retries: 0}); err == nil {
		t.Fatal("无凭据应 401 失败")
	}
	// 带 netrc：应成功
	if err := runTLSProbe(t, srv.URL+"/f.bin", Options{
		Dir: t.TempDir(), Name: "f.bin", Connections: 1, NetrcFile: netrc, Retries: 0,
	}); err != nil {
		t.Fatalf("netrc Basic Auth 应成功: %v", err)
	}
	// 显式 Authorization 头优先于 netrc（应失败：错误 token）
	if err := runTLSProbe(t, srv.URL+"/f.bin", Options{
		Dir: t.TempDir(), Name: "f.bin", Connections: 1, NetrcFile: netrc, Retries: 0,
		Headers: map[string]string{"Authorization": "Basic d3Jvbmc6d3Jvbmc="},
	}); err == nil {
		t.Fatal("显式 Authorization 应优先于 netrc")
	}
	// netrc 文件缺失应在创建任务时报错
	eng := New(t.TempDir(), nil)
	if _, err := eng.Add(srv.URL+"/f.bin", Options{Dir: t.TempDir(), Name: "f.bin", NetrcFile: filepath.Join(t.TempDir(), "nope")}); err == nil {
		t.Fatal("缺失 netrc 文件应报错")
	}
}

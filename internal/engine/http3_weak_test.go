package engine

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go/http3"
)

// 这个文件是 HTTP/3 弱网对比基准（默认跳过，避免拖慢日常 go test）：
//
//	TTS_H3_BENCH=1 go test -count=1 -run TestHTTP3WeakNetworkBenchmark -v ./internal/engine
//
// 容器内没有 CAP_NET_ADMIN/tc，因此用用户态方式模拟弱网：
//   - 带宽：源站 handler 对所有响应体共享一个 500KB/s 的限速器（h1/h2/h3 同一条链路）；
//   - 延迟：TCP/UDP 代理每个方向增加 oneWay 延迟；
//   - 丢包：h3 是真实 UDP 包按概率丢弃；TCP 没有 raw socket 权限，用近似模型——
//     按 1200B 分段、按同样概率给该段增加一个 RTO 停顿（模拟 TCP 重传 + 队头阻塞），
//     比真实内核 TCP 更简化，但能体现 h1/h2 的单连接队头阻塞与 h3 多 stream 的差异。
//
// 测量的是内核真实 download() 路径（含 probe、TLS/QUIC 握手、分片下载），每轮新建 Engine/Client。

type tcpImpairment struct {
	oneWay time.Duration // 单程延迟
}

type udpImpairment struct {
	oneWay time.Duration
	loss   float64
}

// sharedRate 是源站响应体的共享限速器：h1 的 4 条连接、h2/h3 的 4 条 stream 共用同一份带宽。
type sharedRate struct {
	mu   sync.Mutex
	rate int64 // 字节/秒；0 不限
	next time.Time
}

// tcpLossModel 在源站按 TCP 连接模拟丢包：h1 的 4 条连接各有独立状态；
// h2 的 4 条 stream 共用同一 TCP 连接（同一个 RemoteAddr），一次丢包停顿会阻塞全部 stream。
// 这是用户态近似（无 raw socket 权限），不是真实内核 TCP 拥塞控制。
type tcpLossModel struct {
	mu      sync.Mutex
	loss    float64 // 每个 1200B 包的丢包概率
	rto     time.Duration
	blocked map[string]time.Time
	gates   map[string]*sync.Mutex
	stalls  atomic.Int64
}

func (m *tcpLossModel) reset(loss float64, rto time.Duration) {
	m.mu.Lock()
	m.loss = loss
	m.rto = rto
	m.blocked = map[string]time.Time{}
	m.gates = map[string]*sync.Mutex{}
	m.stalls.Store(0)
	m.mu.Unlock()
}

// gate 让同一 TCP 连接上的所有写共享一个门：一次丢包停顿会阻塞该连接上的全部
// stream（h2 的单连接队头阻塞）；h1 的 4 条连接各有独立门。
func (m *tcpLossModel) gate(remote string, n int, write func() error) error {
	m.mu.Lock()
	if m.loss <= 0 {
		m.mu.Unlock()
		return write()
	}
	g := m.gates[remote]
	if g == nil {
		g = &sync.Mutex{}
		m.gates[remote] = g
	}
	m.mu.Unlock()
	g.Lock()
	defer g.Unlock()
	m.mu.Lock()
	until := m.blocked[remote]
	if n > 0 {
		p := 1 - math.Pow(1-m.loss, float64(n)/1200)
		if rand.Float64() < p {
			until = time.Now().Add(m.rto)
			m.blocked[remote] = until
			m.stalls.Add(1)
		}
	}
	m.mu.Unlock()
	if wait := time.Until(until); wait > 0 {
		time.Sleep(wait)
	}
	return write()
}

func (s *sharedRate) reset(rate int64) {
	s.mu.Lock()
	s.rate = rate
	s.next = time.Time{}
	s.mu.Unlock()
}

func (s *sharedRate) wait(n int) {
	s.mu.Lock()
	if s.rate <= 0 {
		s.mu.Unlock()
		return
	}
	now := time.Now()
	if s.next.Before(now) {
		s.next = now
	}
	s.next = s.next.Add(time.Duration(float64(n) / float64(s.rate) * float64(time.Second)))
	due := s.next
	s.mu.Unlock()
	if wait := time.Until(due); wait > 0 {
		time.Sleep(wait)
	}
}

func benchRangeHandler(payload []byte, limiter *sharedRate, tcpLoss *tcpLossModel) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, end := 0, len(payload)-1
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.WriteHeader(http.StatusOK)
		} else {
			var s, e int
			if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &s, &e); err != nil {
				s, e = 0, len(payload)-1
			}
			if e >= len(payload) || e < s {
				e = len(payload) - 1
			}
			start, end = s, e
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
			w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
			w.WriteHeader(http.StatusPartialContent)
		}
		const chunk = 32 << 10
		for off := start; off <= end; off += chunk {
			n := chunk
			if off+n-1 > end {
				n = end - off + 1
			}
			data := payload[off : off+n]
			// h3 的丢包由 UDP 代理真实丢包；h1/h2 用源站连接级近似模型：
			// 同一 TCP 连接的写共用 gate（先过 gate 再预约限速槽位），一次丢包停顿
			// 会阻塞该连接上的全部 stream 且期间不占用共享带宽；h1 的 4 条连接各自独立。
			if r.ProtoMajor != 3 {
				if err := tcpLoss.gate(r.RemoteAddr, n, func() error {
					limiter.wait(n)
					_, werr := w.Write(data)
					return werr
				}); err != nil {
					return
				}
			} else {
				limiter.wait(n)
				if _, err := w.Write(data); err != nil {
					return
				}
			}
		}
	})
}

func startDualOrigin(t *testing.T, handler http.Handler) (string, int) {
	t.Helper()
	for attempt := 0; attempt < 30; attempt++ {
		srv := httptest.NewUnstartedServer(handler)
		srv.EnableHTTP2 = true
		srv.StartTLS()
		port := srv.Listener.Addr().(*net.TCPAddr).Port
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err != nil {
			srv.Close()
			continue
		}
		h3srv := &http3.Server{Handler: handler, TLSConfig: &tls.Config{Certificates: srv.TLS.Certificates}}
		go func() { _ = h3srv.Serve(pc) }()
		t.Cleanup(func() {
			_ = h3srv.Close()
			_ = pc.Close()
			srv.Close()
		})
		return "127.0.0.1", port
	}
	t.Fatal("无法在同一端口同时监听 TCP 与 UDP")
	return "", 0
}

func enableBenchInsecureTLS(t *testing.T) {
	t.Helper()
	oldH3 := h3TLSConfig
	h3TLSConfig = &tls.Config{InsecureSkipVerify: true}
	t.Cleanup(func() { h3TLSConfig = oldH3 })

	h2tr := httpClient.Transport.(*http.Transport)
	oldH2 := h2tr.TLSClientConfig
	h2tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	t.Cleanup(func() { h2tr.TLSClientConfig = oldH2 })

	oldH1 := http1Transport.TLSClientConfig
	http1Transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}}
	t.Cleanup(func() { http1Transport.TLSClientConfig = oldH1 })
}

type tcpChunk struct {
	data []byte
	due  time.Time
}

func startTCPProxy(t *testing.T, target string, imp tcpImpairment) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				s, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer s.Close()
				done := make(chan struct{})
				finished := make(chan struct{}, 2)
				go func() { relayStream(s, c, imp, true, done); finished <- struct{}{} }()
				go func() { relayStream(c, s, imp, false, done); finished <- struct{}{} }()
				<-finished
				close(done)
			}(c)
		}
	}()
	return ln.Addr().String()
}

// relayStream 读端持续读、写端按 due 调度写，避免把单程延迟叠加到每个分块上。
func relayStream(src, dst net.Conn, imp tcpImpairment, downlink bool, done <-chan struct{}) {
	ch := make(chan tcpChunk, 512)
	go func() {
		defer close(ch)
		buf := make([]byte, 1200)
		for {
			n, rerr := src.Read(buf)
			if n > 0 {
				data := append([]byte(nil), buf[:n]...)
				due := time.Now().Add(imp.oneWay)
				select {
				case ch <- tcpChunk{data: data, due: due}:
				case <-done:
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()
	var last time.Time
	for c := range ch {
		due := c.due
		if last.After(due) {
			due = last
		}
		last = due
		if wait := time.Until(due); wait > 0 {
			select {
			case <-time.After(wait):
			case <-done:
				return
			}
		}
		if _, werr := dst.Write(c.data); werr != nil {
			return
		}
	}
}

type udpPkt struct {
	data []byte
	to   *net.UDPAddr
	due  time.Time
}

func startUDPProxy(t *testing.T, target *net.UDPAddr, imp udpImpairment) string {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	down := make(chan udpPkt, 4096)
	up := make(chan udpPkt, 4096)
	var client atomic.Pointer[net.UDPAddr]
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, from, err := pc.ReadFromUDP(buf)
			if err != nil {
				close(down)
				close(up)
				return
			}
			data := append([]byte(nil), buf[:n]...)
			if from.IP.Equal(target.IP) && from.Port == target.Port {
				cl := client.Load()
				if cl == nil {
					continue
				}
				if imp.loss > 0 && rand.Float64() < imp.loss {
					continue
				}
				select {
				case down <- udpPkt{data: data, to: cl, due: time.Now().Add(imp.oneWay)}:
				default:
				}
			} else {
				client.Store(from)
				// 与 TCP 模型对齐：只在下行（服务端→客户端）丢包，避免额外惩罚上行 ACK；
				// 真实网络 ACK 也可能丢，这里是为了让两种协议按同一口径比较。
				select {
				case up <- udpPkt{data: data, to: target, due: time.Now().Add(imp.oneWay)}:
				default:
				}
			}
		}
	}()
	go udpWriter(pc, down)
	go udpWriter(pc, up)
	return pc.LocalAddr().String()
}

func udpWriter(pc *net.UDPConn, ch <-chan udpPkt) {
	for p := range ch {
		if wait := time.Until(p.due); wait > 0 {
			time.Sleep(wait)
		}
		_, _ = pc.WriteToUDP(p.data, p.to)
	}
}

func runWeakBenchTask(t *testing.T, url, mode string, h3Conns int, payload []byte) (time.Duration, *Task, error) {
	t.Helper()
	eng := New(t.TempDir(), nil)
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	start := time.Now()
	task, err := eng.Add(url, Options{
		Dir: dir, Name: "f.bin", Connections: 4, MinSegmentSize: 128 << 10,
		HTTPMode: mode, H3Connections: h3Conns, Retries: 2,
	})
	if err != nil {
		return 0, nil, err
	}
	done, err := eng.Wait(ctx, task.ID)
	elapsed := time.Since(start)
	if err != nil {
		return elapsed, nil, err
	}
	if done.Status != StatusCompleted {
		return elapsed, done, fmt.Errorf("status=%s err=%s", done.Status, done.Error)
	}
	got, rerr := os.ReadFile(filepath.Join(dir, "f.bin"))
	if rerr != nil {
		return elapsed, done, rerr
	}
	if !bytes.Equal(got, payload) {
		return elapsed, done, fmt.Errorf("payload mismatch")
	}
	return elapsed, done, nil
}

func medianDuration(ds []time.Duration) time.Duration {
	cp := append([]time.Duration(nil), ds...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	return cp[len(cp)/2]
}

func TestHTTP3WeakNetworkBenchmark(t *testing.T) {
	if os.Getenv("TTS_H3_BENCH") == "" {
		t.Skip("设置 TTS_H3_BENCH=1 运行 HTTP/3 弱网基准")
	}
	enableBenchInsecureTLS(t)
	const size = 2 << 20
	payload := makePayload(size)
	limiter := &sharedRate{}
	tcpLoss := &tcpLossModel{}
	host, port := startDualOrigin(t, benchRangeHandler(payload, limiter, tcpLoss))
	originTCP := fmt.Sprintf("%s:%d", host, port)
	originUDP := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}

	const runs = 3
	type profile struct {
		name string
		weak bool
		loss bool
		rate int64
		imp  tcpImpairment
		uimp udpImpairment
	}
	profiles := []profile{
		{name: "baseline"},
		{name: "rtt80-4mbps", weak: true, rate: 500_000, imp: tcpImpairment{oneWay: 40 * time.Millisecond}, uimp: udpImpairment{oneWay: 40 * time.Millisecond}},
		{name: "rtt80-4mbps-1%loss", weak: true, loss: true, rate: 500_000, imp: tcpImpairment{oneWay: 40 * time.Millisecond}, uimp: udpImpairment{oneWay: 40 * time.Millisecond, loss: 0.01}},
	}
	type benchMode struct {
		name     string
		httpMode string
		h3Conns  int
	}
	modes := []benchMode{
		{name: "h1", httpMode: "h1"},
		{name: "h2", httpMode: "h2"},
		{name: "h3-1conn", httpMode: "h3", h3Conns: 1},
		{name: "h3-4conn", httpMode: "h3", h3Conns: 4},
	}

	fmt.Printf("\nHTTP/3 弱网基准：文件 %.1f MiB，connections=4，minSegmentSize=128KiB，每格 %d 次取中位数\n", float64(size)/(1<<20), runs)
	fmt.Printf("%-22s %-8s %10s %10s %10s %10s  %s\n", "profile", "mode", "wall", "downloadMs", "probeMs", "MiB/s", "applied")
	for _, p := range profiles {
		tcpAddr := originTCP
		udpAddr := originTCP
		if p.weak {
			tcpAddr = startTCPProxy(t, originTCP, p.imp)
			udpAddr = startUDPProxy(t, originUDP, p.uimp)
		}
		for _, m := range modes {
			url := "https://" + tcpAddr + "/f.bin"
			if m.httpMode == "h3" {
				url = "https://" + udpAddr + "/f.bin"
			}
			var walls, dls, probes []time.Duration
			var applied string
			for i := 0; i < runs; i++ {
				limiter.reset(p.rate)
				if p.loss {
					tcpLoss.reset(0.01, 100*time.Millisecond)
				} else {
					tcpLoss.reset(0, 0)
				}
				var elapsed time.Duration
				var done *Task
				var err error
				for attempt := 0; attempt < 3; attempt++ {
					elapsed, done, err = runWeakBenchTask(t, url, m.httpMode, m.h3Conns, payload)
					if err == nil {
						break
					}
					if m.httpMode == "h3" {
						// 弱网丢包可能让 QUIC 握手失败；重试一次该轮，不计入中位数。
						time.Sleep(200 * time.Millisecond)
						continue
					}
					break
				}
				if err != nil {
					t.Fatalf("profile=%s mode=%s run=%d: %v", p.name, m.name, i, err)
				}
				walls = append(walls, elapsed)
				dls = append(dls, time.Duration(done.DownloadMs)*time.Millisecond)
				probes = append(probes, time.Duration(done.ProbeMs)*time.Millisecond)
				applied = done.AppliedHTTPMode
			}
			wall := medianDuration(walls)
			dl := medianDuration(dls)
			pr := medianDuration(probes)
			mibps := float64(size) / (1 << 20) / wall.Seconds()
			fmt.Printf("%-22s %-8s %9.2fs %9dms %9dms %9.2f  %s  tcpStalls=%d\n", p.name, m.name, wall.Seconds(), dl.Milliseconds(), pr.Milliseconds(), mibps, applied, tcpLoss.stalls.Load())
		}
	}
}

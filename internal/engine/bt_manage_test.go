package engine

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

func TestFetchTrackerSubscription(t *testing.T) {
	longURL := "http://" + strings.Repeat("a", 2050) + ".example/announce"
	mux := http.NewServeMux()
	mux.HandleFunc("/list.txt", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("# comment line\r\n\r\nudp://tracker.example.com:1337/announce\r\n" +
			"http://tracker.example.com:8080/announce\n" +
			"https://secure.example.com/announce\n" +
			"wss://ws.example.com/announce\n" +
			"udp://tracker.example.com:1337/announce\n" + // 重复
			"ftp://bad.example.com/announce\n" +
			"ws://ws-bad.example.com/announce\n" +
			"not a url\n" +
			longURL + "\n"))
	})
	mux.HandleFunc("/arr.json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`["udp://j1.example:80/announce", "udp://j1.example:80/announce", "ftp://no.example", "https://j2.example/ann"]`))
	})
	mux.HandleFunc("/obj.json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"trackers":["http://o1.example/announce", "udp://o2.example:6969/announce"], "other":"ignore-or-collect"}`))
	})
	mux.HandleFunc("/list.ben", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := bencode.Marshal(map[string]any{"trackers": []string{"udp://b1.example:6969/announce", "http://b2.example/ann"}})
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("/500", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	got, err := FetchTrackerSubscription(ctx, srv.URL+"/list.txt", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"udp://tracker.example.com:1337/announce",
		"http://tracker.example.com:8080/announce",
		"https://secure.example.com/announce",
		"wss://ws.example.com/announce",
	}
	if len(got) != len(want) {
		t.Fatalf("text trackers got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("text trackers[%d]=%q want %q (all=%v)", i, got[i], want[i], got)
		}
	}

	for path, minLen := range map[string]int{"/arr.json": 2, "/obj.json": 2, "/list.ben": 2} {
		l, err := FetchTrackerSubscription(ctx, srv.URL+path, srv.Client())
		if err != nil || len(l) != minLen {
			t.Fatalf("%s got %v err=%v (want len %d)", path, l, err, minLen)
		}
	}

	if _, err := FetchTrackerSubscription(ctx, srv.URL+"/500", srv.Client()); err == nil {
		t.Fatal("expected error for HTTP 500")
	}
	if _, err := FetchTrackerSubscription(ctx, "ftp://bad.example.com/list", nil); err == nil {
		t.Fatal("expected error for non-http scheme")
	}
}

func TestCollectTrackersDedupAndMagnet(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/sub", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("udp://sub.example:1/announce\nudp://custom.example:1/announce\n"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	got := CollectTrackers(ctx, "magnet:?xt=urn:btih:0000000000000000000000000000000000000000&tr="+
		"udp%3A%2F%2Fmagnet.example%3A1%2Fannounce", Options{
		Trackers:             []string{"udp://custom.example:1/announce"},
		TrackerSubscriptions: []string{srv.URL + "/sub"},
	}, srv.Client())
	if len(got) != 3 {
		t.Fatalf("CollectTrackers got %v, want 3 unique trackers", got)
	}
}

// startManageTestSeeder 启动一个本地 seeder，返回 .torrent HTTP URL、手动 peer 地址与清理函数。
func startManageTestSeeder(t *testing.T) (torrentURL, peerAddr string) {
	t.Helper()
	payload := makePayload(256 << 10)
	info := metainfo.Info{PieceLength: 32 << 10}
	src := filepath.Join(t.TempDir(), "manage-payload.bin")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := info.BuildFromFilePath(src); err != nil {
		t.Fatal(err)
	}
	ib, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := &metainfo.MetaInfo{InfoBytes: ib}

	seedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(seedDir, "manage-payload.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	scfg := torrent.NewDefaultClientConfig()
	scfg.DataDir = seedDir
	scfg.Seed = true
	scfg.NoDHT = true
	scfg.DisableTrackers = true
	scfg.NoDefaultPortForwarding = true
	scfg.ListenPort = 0 // 用临时端口，避免默认 42069 与其它测试/进程冲突
	seeder, err := torrent.NewClient(scfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { seeder.Close() })
	st, err := seeder.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	<-st.GotInfo()
	if err := st.VerifyDataContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st.BytesCompleted() != st.Length() {
		t.Fatalf("seeder incomplete: %d/%d", st.BytesCompleted(), st.Length())
	}
	peerAddr = peerAddrOf(seeder)
	if peerAddr == "" {
		t.Skip("no seeder listen addr")
	}
	tb, _ := bencode.Marshal(mi)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(tb) }))
	t.Cleanup(srv.Close)
	return srv.URL + "/manage.torrent", peerAddr
}

func TestBTStatsWithLocalSeeder(t *testing.T) {
	torrentURL, peerAddr := startManageTestSeeder(t)

	subSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("# sub\nudp://sub-tracker.example:6969/announce\n"))
	}))
	defer subSrv.Close()

	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	task, err := eng.Add(torrentURL, Options{
		Dir:                  dir,
		BTPeers:              []string{peerAddr},
		Trackers:             []string{"udp://custom-tracker.example:6969/announce"},
		TrackerSubscriptions: []string{subSrv.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}

	// 订阅拉取在后台进行，轮询等 track 合并完成（最多 5s）
	var sum *BTTaskInfo
	for i := 0; i < 50; i++ {
		sum, err = eng.BTStats(task.ID, false)
		if err == nil && containsStr(sum.Trackers, "udp://sub-tracker.example:6969/announce") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if sum == nil {
		t.Fatal("BTStats summary is nil")
	}
	if sum.PieceCount <= 0 || sum.CompletedPieces != sum.PieceCount {
		t.Fatalf("piece summary: count=%d completed=%d", sum.PieceCount, sum.CompletedPieces)
	}
	if sum.PieceStates == "" || len(sum.PieceStates) > 1024 {
		t.Fatalf("bad PieceStates len=%d", len(sum.PieceStates))
	}
	if sum.Downloaded <= 0 {
		t.Fatalf("expected Downloaded > 0, got %d", sum.Downloaded)
	}
	if !containsStr(sum.Trackers, "udp://custom-tracker.example:6969/announce") ||
		!containsStr(sum.Trackers, "udp://sub-tracker.example:6969/announce") {
		t.Fatalf("missing trackers in summary: %v", sum.Trackers)
	}

	det, err := eng.BTStats(task.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(det.PiecesDetail) != det.PieceCount || len(det.PiecesDetail) == 0 {
		t.Fatalf("PiecesDetail len=%d want PieceCount=%d", len(det.PiecesDetail), det.PieceCount)
	}
	if !det.PiecesDetail[0].Done || det.PiecesDetail[0].Size <= 0 {
		t.Fatalf("unexpected first piece detail: %+v", det.PiecesDetail[0])
	}

	eng.CleanupBTTask(task.ID)
	if _, err := eng.BTStats(task.ID, false); err == nil {
		t.Fatal("expected BTStats error after CleanupBTTask")
	}
}

func TestBTAutoSeedTaskCompletesIndependently(t *testing.T) {
	torrentURL, peerAddr := startManageTestSeeder(t)

	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	start := time.Now()
	task, err := eng.Add(torrentURL, Options{
		Dir:          dir,
		BTPeers:      []string{peerAddr},
		AutoSeed:     true,
		BTSeedTimeMs: 2000,
		BTSeedRatio:  100, // 分享率很难达到，确保靠 2s 时长结束后台做种
	})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	elapsed := time.Since(start)
	// AutoSeed 任务本身应立即完成，而不是等 2s+ 做种（给下载与调度留足余量，但要远小于旧阻塞式做种/24h 默认）
	if elapsed > 8*time.Second {
		t.Fatalf("download task took too long (should not block on seeding): %v", elapsed)
	}

	// 后台做种到期后应把 SeedingDone 置 true、Seeding 置 false
	deadline := time.Now().Add(15 * time.Second)
	sawSeedingOrDone := false
	for time.Now().Before(deadline) {
		cur := eng.List()
		for _, tk := range cur {
			if tk.ID != task.ID {
				continue
			}
			if tk.Seeding || (tk.SeedingDone != nil && *tk.SeedingDone) {
				sawSeedingOrDone = true
			}
			if tk.SeedingDone != nil && *tk.SeedingDone && !tk.Seeding {
				st, serr := eng.BTStats(task.ID, false)
				if serr != nil || st == nil {
					t.Fatalf("BTStats during/after seeding failed: %v", serr)
				}
				eng.CleanupBTTask(task.ID)
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("background seeding did not finish in time (sawSeedingOrDone=%v)", sawSeedingOrDone)
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

var _ = net.IPv4len

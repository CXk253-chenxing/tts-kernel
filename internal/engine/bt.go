package engine

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/time/rate"
)

// parseBTPeers 把 "host:port" 转成 torrent.PeerInfo。
func parseBTPeers(peers []string) []torrent.PeerInfo {
	out := make([]torrent.PeerInfo, 0, len(peers))
	for _, p := range peers {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		host, portStr, err := net.SplitHostPort(p)
		if err != nil {
			continue
		}
		port, perr := strconv.Atoi(portStr)
		if perr != nil || port <= 0 {
			continue
		}
		ip := net.ParseIP(host)
		if ip == nil {
			continue
		}
		out = append(out, torrent.PeerInfo{Addr: &net.TCPAddr{IP: ip, Port: port}})
	}
	return out
}

// downloadTorrent 用 anacrolix/torrent 下载 BT（.torrent 文件 / magnet），完成后关闭客户端（不做种）。
func (e *Engine) downloadTorrent(ctx context.Context, ts *taskState, opts Options) error {
	ts.mu.Lock()
	rawURL := ts.task.URL
	dir := ts.task.Dir
	name := ts.task.Name
	ts.mu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = dir
	cfg.NoDHT = false
	cfg.DisableTrackers = false
	// 提高单种并发与未验证缓冲，改善热门种子的吞吐（默认 50 连接 / 64MiB）。
	// 未验证缓冲仍有限（128MiB），避免高带宽下被分片校验拖住。
	cfg.EstablishedConnsPerTorrent = 80
	cfg.HalfOpenConnsPerTorrent = 40
	cfg.TotalHalfOpenConns = 160
	cfg.MaxUnverifiedBytes = 128 << 20
	// 默认 10 次/秒的拨号速率在 peer 很多时会拖慢建连；提高到 50 次/秒加快找 peer。
	cfg.DialRateLimiter = rate.NewLimiter(50, 50)
	cfg.NoUpload = !(opts.BTSeed || opts.AutoSeed || opts.SeedOnly || opts.BTUpload)
	// 限速：优先任务级；否则用引擎级共享 BT limiter（全局 --global-rate / serve limit）
	if opts.SpeedLimit > 0 {
		burst := opts.SpeedLimit / 4
		if burst < 64<<10 {
			burst = 64 << 10
		}
		cfg.DownloadRateLimiter = rate.NewLimiter(rate.Limit(opts.SpeedLimit), int(burst))
	} else {
		e.mu.Lock()
		cfg.DownloadRateLimiter = e.btGlobal
		e.mu.Unlock()
	}
	// anacrolix 的 seeding() 要求 cfg.Seed=true 才会上传：AutoSeed / SeedOnly 同样要做种，
	// 只设 NoUpload=false 而 Seed=false 时后台「做种」其实一个字节都不会上传。
	cfg.Seed = opts.BTSeed || opts.AutoSeed || opts.SeedOnly
	cfg.NoDefaultPortForwarding = true
	cfg.ListenPort = opts.BTListenPort
	client, err := torrent.NewClient(cfg)
	if err != nil {
		return err
	}
	// 关闭可能阻塞（DHT/tracker 收尾），放到后台，避免取消/结束时卡住
	var closeOnce sync.Once
	closeClient := func() { closeOnce.Do(func() { go client.Close() }) }
	closed := make(chan struct{})
	var keepClient bool // 后台做种接管 client 所有权时置 true，跳过 defer 关闭
	go func() {
		select {
		case <-ctx.Done():
			closeClient()
		case <-closed:
		}
	}()
	defer func() {
		close(closed)
		if !keepClient {
			closeClient()
		}
	}()

	rt := registerBTTask(ts.task.ID, opts)

	proto := DetectProtocol(rawURL)
	var t *torrent.Torrent
	switch proto {
	case ProtocolMagnet:
		t, err = client.AddMagnet(rawURL)
		if err != nil {
			return err
		}
	case ProtocolTorrent:
		var data []byte
		var derr error
		if p, ok := localPath(rawURL); ok {
			// 本地 .torrent（file:// 或绝对路径）：避免把种子二进制通过 JSON/base64 传递
			data, derr = os.ReadFile(p)
		} else {
			btClient, finishCookies, cerr := e.clientWithCookies(opts)
			if cerr != nil {
				return cerr
			}
			data, derr = e.fetchSmall(ctx, rawURL, opts, btClient)
			finishCookies()
		}
		if derr != nil {
			return derr
		}
		mi, merr := metainfo.Load(bytes.NewReader(data))
		if merr != nil {
			return fmt.Errorf("invalid .torrent: %w", merr)
		}
		t, err = client.AddTorrent(mi)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("downloadTorrent called for protocol %q", proto)
	}

	// 自定义 tracker 在等 metadata 之前就加入（magnet 也能靠 tracker 找 peer）。
	customTrackers := make([]string, 0, len(opts.Trackers))
	for _, tr := range opts.Trackers {
		if tr = strings.TrimSpace(tr); validTrackerURL(tr) {
			customTrackers = append(customTrackers, tr)
		}
	}
	customTrackers = dedupeStrings(customTrackers)
	if len(customTrackers) > 0 {
		announce := make([][]string, 0, len(customTrackers))
		for _, tr := range customTrackers {
			announce = append(announce, []string{tr})
		}
		t.AddTrackers(announce)
	}

	// 手动 peer 必须在等 metadata 之前加入：magnet 没有 peer 就永远拿不到 metadata（GotInfo 卡住）。
	if peers := parseBTPeers(opts.BTPeers); len(peers) > 0 {
		t.AddPeers(peers)
	}
	select {
	case <-t.GotInfo():
	case <-ctx.Done():
		return ctx.Err()
	}
	rt.bindTorrent(t, customTrackers)
	// 订阅 tracker 后台并发拉取（单订阅最多 10s，总计 15s），失败只忽略、不阻塞下载。
	if len(opts.TrackerSubscriptions) > 0 {
		go func() {
			subCtx, subCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer subCancel()
			subs := fetchSubscriptionsConcurrently(subCtx, opts.TrackerSubscriptions, e.clientFor(opts), 10*time.Second, 15*time.Second)
			if len(subs) == 0 {
				return
			}
			// 任务已被 remove 移除（client 已关闭）：不要再操作它的 torrent
			if e.get(ts.task.ID) == nil {
				return
			}
			announce := make([][]string, 0, len(subs))
			for _, tr := range subs {
				announce = append(announce, []string{tr})
			}
			t.AddTrackers(announce)
			rt.mu.Lock()
			rt.trackers = dedupeStrings(append(append([]string(nil), customTrackers...), subs...))
			rt.mu.Unlock()
		}()
	}
	if name == "" {
		// seedName：seedOnly / 后台做种时用户显式指定的种子（文件/目录）名，优先于 torrent 自带名
		name = opts.SeedName
	}
	if name == "" {
		name = t.Name()
	}
	name = sanitizeName(name)
	if name == "" {
		name = "download.bin"
	}

	// 下载已完整、处于做种阶段时被暂停/取消，恢复时直接校验已有数据后继续做种，
	// 不要重新下载整个种子（BT 没有断点状态，重新下载会重下一遍）。
	if opts.BTSeed && ts.task.Seeded && !opts.SeedOnly {
		_ = t.VerifyDataContext(ctx)
		total := t.Length()
		ts.mu.Lock()
		ts.task.Total = total
		ts.done = total
		ts.mu.Unlock()
		return e.seedTorrent(ctx, ts, t, opts, total)
	}

	if opts.SeedOnly {
		// 校验已有本地文件后直接做种（不重新下载）。
		_ = t.VerifyDataContext(ctx)
		total := t.Length()
		ts.mu.Lock()
		ts.task.Total = total
		ts.task.Name = name
		ts.done = total // 已有文件直接做种：进度直接按 100% 显示
		ts.mu.Unlock()
		if opts.AutoSeed {
			keepClient = true
			e.startBackgroundSeed(ts.task.ID, t, opts, closeClient)
			return nil
		}
		return e.seedTorrent(ctx, ts, t, opts, total)
	}

	// 选择性下载：只下指定下标的文件；没指定就下全部
	var selected []*torrent.File
	total := t.Length()
	if len(opts.BTFiles) > 0 {
		all := t.Files()
		sel := map[int]bool{}
		for _, i := range opts.BTFiles {
			if i >= 0 && i < len(all) {
				sel[i] = true
			}
		}
		if len(sel) > 0 {
			selectedTotal := int64(0)
			for i, f := range all {
				if sel[i] {
					f.Download()
					selected = append(selected, f)
					selectedTotal += f.Length()
				} else {
					f.SetPriority(torrent.PiecePriorityNone)
				}
			}
			total = selectedTotal
		} else {
			t.DownloadAll()
		}
	} else {
		t.DownloadAll()
	}

	ts.mu.Lock()
	ts.task.Name = name
	ts.task.Total = total
	ts.task.Protocol = string(proto)
	ts.mu.Unlock()

	if peers := parseBTPeers(opts.BTPeers); len(peers) > 0 {
		t.AddPeers(peers)
	}

	doneFn := func() int64 {
		if len(selected) > 0 {
			var d int64
			for _, f := range selected {
				d += f.BytesCompleted()
			}
			return d
		}
		return t.BytesCompleted()
	}

	stop := e.startProgressTicker(ts)
	defer stop()

	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			done := doneFn()
			ts.mu.Lock()
			ts.done = done
			if total > 0 && ts.task.Total != total {
				ts.task.Total = total
			}
			ts.mu.Unlock()
			if total > 0 && done >= total {
				// 等所有分片完成存储层标记（PieceState.Marking=false）再关闭 client：
				// 否则可能刚看到 BytesCompleted==total 就 Close，storage MarkComplete 被中断，
				// 测试/调用方会看到文件未落盘（历史 flaky：error marking piece complete: closed）。
				markDeadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(markDeadline) {
					marking := false
					for pi := 0; pi < t.NumPieces(); pi++ {
						if t.PieceState(pi).Marking {
							marking = true
							break
						}
					}
					if !marking {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if opts.AutoSeed {
					// 下载任务正常结束，不阻塞在做种里；torrent/client 所有权交给后台做种 goroutine。
					keepClient = true
					e.startBackgroundSeed(ts.task.ID, t, opts, closeClient)
					return nil
				}
				if !opts.BTSeed && !opts.SeedOnly {
					return nil
				}
				return e.seedTorrent(ctx, ts, t, opts, total)
			}
		}
	}
}

// seedTorrent 下载完成后做种，直到 分享率 / 时长 达到要求或 ctx 取消。
func (e *Engine) seedTorrent(ctx context.Context, ts *taskState, t *torrent.Torrent, opts Options, total int64) error {
	id := ts.task.ID
	ts.mu.Lock()
	ts.task.Seeding = true
	ts.task.Seeded = true
	ts.mu.Unlock()
	e.saveState(ts)
	doneTrue := true
	defer func() {
		// 任务可能已被 remove：setTaskSeedingState 内部会忽略不存在的任务
		e.setTaskSeedingState(id, false, &doneTrue)
	}()
	ratio := opts.BTSeedRatio
	if ratio <= 0 {
		ratio = 1.0
	}
	var deadline time.Time
	if opts.BTSeedTimeMs > 0 {
		deadline = time.Now().Add(time.Duration(opts.BTSeedTimeMs) * time.Millisecond)
	}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			if !deadline.IsZero() && time.Now().After(deadline) {
				return nil
			}
			st := t.Stats()
			up := st.BytesWrittenData.Int64()
			if total > 0 && float64(up)/float64(total) >= ratio {
				return nil
			}
		}
	}
}

var _ = signal.Notify

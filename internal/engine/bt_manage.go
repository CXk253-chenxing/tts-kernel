package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
)

const (
	trackerSubMaxBody     = 4 << 20 // 4 MiB
	trackerSubTimeout     = 15 * time.Second
	maxTrackerURLLen      = 2048
	btSummaryCacheTTL     = 1500 * time.Millisecond
	defaultAutoSeedMaxAge = 24 * time.Hour
)

var trackerURLPrefixes = []string{"udp://", "http://", "https://", "wss://"}

// validTrackerURL 过滤合法的 tracker announce 地址。
func validTrackerURL(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxTrackerURLLen {
		return false
	}
	okPrefix := false
	lower := strings.ToLower(s)
	for _, p := range trackerURLPrefixes {
		if strings.HasPrefix(lower, p) {
			okPrefix = true
			break
		}
	}
	if !okPrefix {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return false
	}
	return true
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// collectStringsRecursive 从 JSON / bencode 解码出的任意嵌套结构里收集字符串。
func collectStringsRecursive(v any, out *[]string) {
	switch x := v.(type) {
	case string:
		*out = append(*out, x)
	case []byte:
		*out = append(*out, string(x))
	case []string:
		*out = append(*out, x...)
	case []any:
		for _, item := range x {
			collectStringsRecursive(item, out)
		}
	case map[string]any:
		for _, item := range x {
			collectStringsRecursive(item, out)
		}
	}
}

// parseTrackerSubscriptionBody 支持纯文本、JSON（数组或对象）与 bencoded 列表/字典。
func parseTrackerSubscriptionBody(body []byte) ([]string, error) {
	trimmed := strings.TrimSpace(string(body))
	var candidates []string

	parsed := false
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var v any
		if err := json.Unmarshal([]byte(trimmed), &v); err == nil {
			collectStringsRecursive(v, &candidates)
			parsed = true
		}
	}
	if !parsed {
		if strings.HasPrefix(trimmed, "d") || strings.HasPrefix(trimmed, "l") {
			var v any
			if err := bencode.Unmarshal([]byte(trimmed), &v); err == nil {
				collectStringsRecursive(v, &candidates)
				parsed = true
			}
		}
	}
	if !parsed {
		// 纯文本：每行一个，忽略 # 注释与空行，去掉 \r 和首尾空白。
		for _, line := range strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n") {
			line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			candidates = append(candidates, line)
		}
	}

	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if validTrackerURL(c) {
			out = append(out, c)
		}
	}
	return dedupeStrings(out), nil
}

// FetchTrackerSubscription 拉取并解析一个 tracker 订阅链接。
// 支持纯文本、JSON 与 bencode；超时 15s，响应体最大 4MB，非 2xx 报错。
func FetchTrackerSubscription(ctx context.Context, subURL string, client *http.Client) ([]string, error) {
	subURL = strings.TrimSpace(subURL)
	u, err := url.Parse(subURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid tracker subscription url %q", subURL)
	}
	ctx, cancel := context.WithTimeout(ctx, trackerSubTimeout)
	defer cancel()

	var hc http.Client
	if client != nil {
		hc = *client
		if hc.Timeout <= 0 || hc.Timeout > trackerSubTimeout {
			hc.Timeout = trackerSubTimeout
		}
	} else {
		hc.Timeout = trackerSubTimeout
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, subURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/plain, application/json, application/x-bittorrent, */*")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("tracker subscription %s returned HTTP %d", subURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, trackerSubMaxBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > trackerSubMaxBody {
		return nil, fmt.Errorf("tracker subscription %s exceeds 4MiB limit", subURL)
	}
	return parseTrackerSubscriptionBody(body)
}

// fetchSubscriptionsConcurrently 并发拉取多个订阅：单个订阅最多 perSub 超时，整体不超过 totalTimeout。
// 失败的订阅直接忽略；返回结果按订阅顺序去重合并。
func fetchSubscriptionsConcurrently(ctx context.Context, subs []string, client *http.Client, perSub, totalTimeout time.Duration) []string {
	if len(subs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, totalTimeout)
	defer cancel()

	results := make([][]string, len(subs))
	var wg sync.WaitGroup
	for i, sub := range subs {
		sub = strings.TrimSpace(sub)
		if sub == "" {
			continue
		}
		wg.Add(1)
		go func(idx int, urlStr string) {
			defer wg.Done()
			sctx, scancel := context.WithTimeout(ctx, perSub)
			defer scancel()
			list, err := FetchTrackerSubscription(sctx, urlStr, client)
			if err == nil {
				results[idx] = list
			}
		}(i, sub)
	}
	wg.Wait()

	var all []string
	for _, r := range results {
		all = append(all, r...)
	}
	return dedupeStrings(all)
}

// CollectTrackers 合并自定义 tracker、订阅 tracker 以及 magnet 链接自带的 tr 参数（去重、保持顺序）。
func CollectTrackers(ctx context.Context, rawTorrentURL string, opts Options, client *http.Client) []string {
	var out []string
	for _, tr := range opts.Trackers {
		if tr = strings.TrimSpace(tr); validTrackerURL(tr) {
			out = append(out, tr)
		}
	}
	// magnet 链接中的 &tr= 参数（anacrolix 也会处理，这里合并去重无副作用）
	if strings.HasPrefix(strings.ToLower(rawTorrentURL), "magnet:") {
		if idx := strings.IndexByte(rawTorrentURL, '?'); idx >= 0 {
			if vals, err := url.ParseQuery(rawTorrentURL[idx+1:]); err == nil {
				for _, tr := range vals["tr"] {
					if validTrackerURL(tr) {
						out = append(out, tr)
					}
				}
			}
		}
	}
	out = append(out, fetchSubscriptionsConcurrently(ctx, opts.TrackerSubscriptions, client, 10*time.Second, 15*time.Second)...)
	return dedupeStrings(out)
}

// ---------------------------------------------------------------------------
// BT 运行时统计注册表
// ---------------------------------------------------------------------------

// btRuntime 保存一个 BT 任务的运行时对象与轻量汇总缓存。
// Engine 结构体不能改，所以放在包级 btInfoStore 里，由 CleanupBTTask 清理。
type btRuntime struct {
	mu              sync.Mutex
	t               *torrent.Torrent
	opts            Options
	trackers        []string
	cache           *BTTaskInfo
	cacheAt         time.Time
	seeding         bool // 后台做种阶段标志
	seedingDone     bool
	stopSeed        context.CancelFunc
	seedClientClose func()
}

var btInfoStore sync.Map // map[string]*btRuntime

func registerBTTask(id string, opts Options) *btRuntime {
	rt := &btRuntime{opts: opts}
	btInfoStore.Store(id, rt)
	return rt
}

func getBTRuntime(id string) *btRuntime {
	if v, ok := btInfoStore.Load(id); ok {
		if rt, ok := v.(*btRuntime); ok {
			return rt
		}
	}
	return nil
}

func (rt *btRuntime) bindTorrent(t *torrent.Torrent, trackers []string) {
	rt.mu.Lock()
	rt.t = t
	if len(trackers) > 0 {
		rt.trackers = append([]string(nil), trackers...)
	}
	rt.cacheAt = time.Time{}
	rt.mu.Unlock()
}

// BTStats 返回 BT 任务的实时统计；detail=false 时读取 1.5s 缓存的轻量汇总，detail=true 时附带分片与 peer 明细。
func (e *Engine) BTStats(id string, detail bool) (*BTTaskInfo, error) {
	rt := getBTRuntime(id)
	if rt == nil {
		return nil, fmt.Errorf("bt stats for task %s not found", id)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.t == nil {
		return nil, fmt.Errorf("bt task %s has no torrent metadata yet", id)
	}
	if !detail && rt.cache != nil && time.Since(rt.cacheAt) < btSummaryCacheTTL {
		cp := *rt.cache
		cp.Trackers = append([]string(nil), rt.cache.Trackers...)
		return &cp, nil
	}
	info := computeBTInfoLocked(rt, detail)
	if !detail {
		cp := *info
		rt.cache = &cp
		rt.cacheAt = time.Now()
	}
	return info, nil
}

// CleanupBTTask 清理任务的 BT 统计缓存；若仍在后台做种，则停止做种并关闭其 torrent client。
func (e *Engine) CleanupBTTask(id string) {
	if v, ok := btInfoStore.LoadAndDelete(id); ok {
		if rt, ok := v.(*btRuntime); ok {
			rt.mu.Lock()
			stop := rt.stopSeed
			closeFn := rt.seedClientClose
			rt.stopSeed = nil
			rt.seedClientClose = nil
			rt.mu.Unlock()
			if stop != nil {
				stop()
			}
			if closeFn != nil {
				closeFn()
			}
		}
	}
}

// setTaskSeedingState 更新 Task 上的 Seeding / SeedingDone 字段并持久化。
func (e *Engine) setTaskSeedingState(id string, seeding bool, done *bool) {
	ts := e.get(id)
	if ts == nil {
		return
	}
	ts.mu.Lock()
	ts.task.Seeding = seeding
	if done != nil {
		d := *done
		ts.task.SeedingDone = &d
	}
	ts.mu.Unlock()
	e.saveState(ts)
}

func pieceStateChar(complete bool, completed, size int64) byte {
	if complete {
		return 'f'
	}
	if size <= 0 || completed <= 0 {
		return '0'
	}
	r := float64(completed) / float64(size)
	n := int(r*9.0) + 1
	if n < 1 {
		n = 1
	}
	if n > 9 {
		n = 9
	}
	return byte('0' + n)
}

// compactPieceStates 生成紧凑分片状态串；原始长度 >2048 时均匀采样压缩到 <=1024 字符。
func compactPieceStates(raw string) string {
	if len(raw) <= 2048 {
		return raw
	}
	const outLen = 1024
	out := make([]byte, outLen)
	for i := 0; i < outLen; i++ {
		idx := int(int64(i) * int64(len(raw)) / outLen)
		if idx >= len(raw) {
			idx = len(raw) - 1
		}
		out[i] = raw[idx]
	}
	return string(out)
}

func computeBTInfoLocked(rt *btRuntime, detail bool) *BTTaskInfo {
	t := rt.t
	info := &BTTaskInfo{
		Trackers: append([]string(nil), rt.trackers...),
		Seeding:  rt.seeding || t.Seeding(),
	}
	if len(info.Trackers) == 0 {
		// 兜底：从 magnet 参数或 announce 拿不到时保持空即可；anacrolix 未导出全部 trackers 列表。
	}

	n := t.NumPieces()
	info.PieceCount = n
	var stateBuf strings.Builder
	stateBuf.Grow(n)
	var pl int64
	var totalLen int64
	if mi := t.Info(); mi != nil {
		pl = mi.PieceLength
		totalLen = mi.Length
	}
	if detail {
		info.PiecesDetail = make([]BTPieceInfo, 0, n)
	}
	for i := 0; i < n; i++ {
		ps := t.PieceState(i)
		size := pl
		if i == n-1 && totalLen > 0 && pl > 0 {
			size = totalLen - int64(n-1)*pl
			if size <= 0 {
				size = pl
			}
		}
		done := ps.Complete
		completed := size
		if !done {
			missing := t.PieceBytesMissing(i)
			completed = size - missing
			if completed < 0 {
				completed = 0
			}
			if completed > size && size > 0 {
				completed = size
			}
		}
		if done {
			info.CompletedPieces++
		} else if ps.Partial || completed > 0 {
			info.PartialPieces++
		}
		stateBuf.WriteByte(pieceStateChar(done, completed, size))
		if detail {
			prio := int(ps.Priority)
			info.PiecesDetail = append(info.PiecesDetail, BTPieceInfo{
				Index:     i,
				Size:      size,
				Completed: completed,
				Done:      done,
				Priority:  prio,
			})
		}
	}
	info.PieceStates = compactPieceStates(stateBuf.String())

	// Peer / 连接统计
	known := t.KnownSwarm()
	info.PeerCount = len(known)
	conns := t.PeerConns()
	info.ConnectedPeers = len(conns)
	connectedAddrs := make(map[string]struct{}, len(conns))
	if detail {
		info.PeersDetail = make([]BTPeerInfo, 0, len(conns)+len(known))
	}
	for _, pc := range conns {
		cs := pc.Stats()
		connStats := cs.ConnStats.Copy()
		if cs.DownloadRate > 0 {
			info.DownloadingPeers++
		}
		if cs.LastWriteUploadRate > 0 {
			info.UploadingPeers++
		}
		addr := ""
		if pc.RemoteAddr != nil {
			addr = pc.RemoteAddr.String()
		}
		if addr != "" {
			connectedAddrs[addr] = struct{}{}
		}
		if detail {
			info.PeersDetail = append(info.PeersDetail, BTPeerInfo{
				Addr:       addr,
				Client:     pc.String(),
				Downloaded: connStats.BytesReadData.Int64(),
				Uploaded:   connStats.BytesWrittenData.Int64(),
				Connected:  true,
			})
		}
	}
	if detail {
		for _, p := range known {
			if p.Addr == nil {
				continue
			}
			addr := p.Addr.String()
			if _, ok := connectedAddrs[addr]; ok {
				continue
			}
			info.PeersDetail = append(info.PeersDetail, BTPeerInfo{Addr: addr, Connected: false})
		}
	}

	info.Downloaded = t.BytesCompleted()
	st := t.Stats()
	connCopy := st.AllConnStats.Copy()
	info.Uploaded = connCopy.BytesWrittenData.Int64()
	denom := info.Downloaded
	if denom <= 0 {
		denom = t.Length()
	}
	if denom <= 0 {
		denom = 1
	}
	info.Ratio = float64(info.Uploaded) / float64(denom)
	return info
}

// ---------------------------------------------------------------------------
// 后台自动做种（AutoSeed）
// ---------------------------------------------------------------------------

// startBackgroundSeed 接管已下载完成的 torrent 与 client 的所有权，在独立 goroutine 里做种。
// 下载任务本身立即返回（变 completed），不受原 ctx 取消影响。
func (e *Engine) startBackgroundSeed(id string, t *torrent.Torrent, opts Options, closeClient func()) {
	seedCtx, cancel := context.WithCancel(context.Background())
	rt := getBTRuntime(id)
	if rt != nil {
		rt.mu.Lock()
		rt.seeding = true
		rt.seedingDone = false
		rt.stopSeed = cancel
		rt.seedClientClose = closeClient
		rt.cacheAt = time.Time{}
		rt.mu.Unlock()
	}
	e.setTaskSeedingState(id, true, nil)

	total := t.Length()
	seedTimeMs := opts.BTSeedTimeMs
	var deadline time.Time
	if seedTimeMs > 0 {
		deadline = time.Now().Add(time.Duration(seedTimeMs) * time.Millisecond)
	} else {
		// 防止永久泄漏：未指定时长时默认 24h（ratio>0 时达到分享率也可提前结束）
		deadline = time.Now().Add(defaultAutoSeedMaxAge)
	}

	go func() {
		defer func() {
			cancel()
			closeClient()
			if rt != nil {
				rt.mu.Lock()
				rt.seeding = false
				rt.seedingDone = true
				rt.stopSeed = nil
				rt.seedClientClose = nil
				rt.cacheAt = time.Time{}
				rt.mu.Unlock()
			}
			doneTrue := true
			e.setTaskSeedingState(id, false, &doneTrue)
		}()

		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-seedCtx.Done():
				return
			case now := <-tick.C:
				if now.After(deadline) {
					return
				}
				if opts.BTSeedRatio > 0 {
					st := t.Stats()
					cs := st.AllConnStats.Copy()
					up := cs.BytesWrittenData.Int64()
					if total > 0 && float64(up)/float64(total) >= opts.BTSeedRatio {
						return
					}
				}
				// 任务已被 Remove（但 Lead 尚未调 CleanupBTTask）时自动停止，避免泄漏。
				if e.get(id) == nil {
					return
				}
			}
		}
	}()
}

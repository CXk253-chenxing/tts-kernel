package engine

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jlaffaye/ftp"
)

const ftpSegmentBufSize = 1 << 20

// ftpRestSupported 通过一条独立连接探测 FTP 服务器是否支持 REST（断点/分片偏移下载）。
// 只用 REST 从偏移 1 读取 1 个字节，失败/异常时回退单连接（不影响主连接状态）。
func (e *Engine) ftpRestSupported(ctx context.Context, u *url.URL, opts Options, remotePath string, size int64) bool {
	if size < 2 {
		return false
	}
	allowPrivate, allowLoopback := e.ftpSSRFPolicy(opts)
	conn, err := dialFTPWithTLS(ctx, u, opts.FTPSInsecure, allowPrivate, allowLoopback)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Quit() }()
	resp, err := conn.RetrFrom(remotePath, 1)
	if err != nil {
		return false
	}
	buf := make([]byte, 1)
	_, rerr := io.ReadFull(resp, buf)
	// 故意只读 1 字节后关闭：服务器可能回 426（传输中止），忽略 Close 错误
	_ = resp.Close()
	return rerr == nil
}

// downloadFTPSegmented 多连接并行下载 FTP 文件：每个 worker 一条独立 FTP 控制连接，
// 用 REST 从各自分片偏移 RetrFrom 并只读该分片长度后关闭数据连接。
// 进度/完成状态写入 ts.task.Segments，可随状态文件持久化、支持中断后按段续传。
func (e *Engine) downloadFTPSegmented(ctx context.Context, ts *taskState, opts Options, u *url.URL, remotePath, proto string, fh *os.File, size int64, conns int) error {
	if conns < 1 {
		conns = 1
	}
	ts.mu.Lock()
	if len(ts.task.Segments) == 0 {
		// 分片队列取 2× 连接数：worker 下完一段会继续领取下一段（动态调度），
		// 慢连接不会拖住整体，也无需在传输中动态拆分/缩小分片（避免与进行中的连接竞态）。
		segCount := conns
		if conns > 1 {
			segCount = conns * 2
			if segCount > 256 {
				segCount = 256
			}
		}
		ts.task.Segments = PlanSegments(size, segCount, opts.MinSegmentSize)
	}
	var sum int64
	for i := range ts.task.Segments {
		seg := &ts.task.Segments[i]
		total := seg.SegmentTotal()
		if total < 0 {
			total = 0
		}
		if seg.Done < 0 {
			seg.Done = 0
		}
		if seg.Complete || seg.Done >= total {
			seg.Done = total
			seg.Complete = true
		}
		sum += seg.Done
	}
	ts.done = sum
	ts.task.Total = size
	ts.task.Protocol = proto
	ts.mu.Unlock()
	if _, err := fh.Stat(); err == nil {
		_ = fh.Truncate(size)
	}
	stop := e.startProgressTicker(ts)
	defer stop()

	var next int64 = -1
	var failed atomic.Bool
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
		failed.Store(true)
	}
	workers := conns
	if n := len(ts.task.Segments); workers > n {
		workers = n
	}
	if workers < 1 {
		workers = 1
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if failed.Load() || ctx.Err() != nil {
					return
				}
				i := int(atomic.AddInt64(&next, 1))
				ts.mu.Lock()
				if i >= len(ts.task.Segments) {
					ts.mu.Unlock()
					return
				}
				seg := ts.task.Segments[i]
				ts.mu.Unlock()
				if seg.Complete || seg.Done >= seg.SegmentTotal() {
					continue
				}
				if err := e.ftpSegmentOnce(ctx, ts, opts, u, remotePath, i, fh); err != nil {
					fail(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if firstErr != nil {
		return firstErr
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for i := range ts.task.Segments {
		seg := &ts.task.Segments[i]
		if !seg.Complete || seg.Done < seg.SegmentTotal() {
			return fmt.Errorf("ftp segment %d incomplete", i)
		}
	}
	ts.done = size
	return nil
}

// ftpSegmentOnce 用一条独立 FTP 连接下载一个分片（从 Begin+Done 到 End）。
func (e *Engine) ftpSegmentOnce(ctx context.Context, ts *taskState, opts Options, u *url.URL, remotePath string, idx int, fh *os.File) error {
	ts.mu.Lock()
	seg := ts.task.Segments[idx]
	ts.mu.Unlock()
	total := seg.SegmentTotal()
	start := seg.Begin + seg.Done
	if start > seg.End {
		ts.mu.Lock()
		ts.task.Segments[idx].Done = total
		ts.task.Segments[idx].Complete = true
		ts.mu.Unlock()
		return nil
	}
	remaining := seg.End - start + 1
	allowPrivate, allowLoopback := e.ftpSSRFPolicy(opts)
	conn, err := dialFTPWithTLS(ctx, u, opts.FTPSInsecure, allowPrivate, allowLoopback)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Quit() }()
	var resp *ftp.Response
	if start > 0 {
		resp, err = conn.RetrFrom(remotePath, uint64(start))
	} else {
		resp, err = conn.Retr(remotePath)
	}
	if err != nil {
		return err
	}
	var closeOnce sync.Once
	closeResp := func() { closeOnce.Do(func() { _ = resp.Close() }) }
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			closeResp()
		case <-done:
		}
	}()
	cerr := e.copyFTPSegment(ctx, ts, idx, fh, resp, start, remaining)
	close(done)
	closeResp()
	return cerr
}

// copyFTPSegment 从 r 读取恰好 remaining 字节写入 fh 的 start 偏移；带限速与批量进度。
func (e *Engine) copyFTPSegment(ctx context.Context, ts *taskState, idx int, fh *os.File, r io.Reader, start, remaining int64) error {
	if remaining <= 0 {
		ts.mu.Lock()
		ts.task.Segments[idx].Done = ts.task.Segments[idx].SegmentTotal()
		ts.task.Segments[idx].Complete = true
		ts.mu.Unlock()
		return nil
	}
	buf := make([]byte, ftpSegmentBufSize)
	pos := start
	var got int64
	var pending int64
	pendingAt := time.Now()
	flush := func() {
		if pending == 0 {
			return
		}
		ts.mu.Lock()
		ts.task.Segments[idx].Done += pending
		ts.done += pending
		ts.mu.Unlock()
		pending = 0
		pendingAt = time.Now()
	}
	defer flush()
	for got < remaining {
		want := remaining - got
		if want > int64(len(buf)) {
			want = int64(len(buf))
		}
		n, rerr := r.Read(buf[:int(want)])
		if n > 0 {
			if err := e.throttle(ctx, ts, int64(n)); err != nil {
				return err
			}
			if _, werr := fh.WriteAt(buf[:n], pos); werr != nil {
				return werr
			}
			pos += int64(n)
			got += int64(n)
			pending += int64(n)
			if pending >= segmentProgressBytes || time.Since(pendingAt) >= segmentProgressInterval {
				flush()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	flush()
	if got < remaining {
		return fmt.Errorf("ftp segment incomplete: got %d want %d", got, remaining)
	}
	ts.mu.Lock()
	seg := &ts.task.Segments[idx]
	seg.Done = seg.SegmentTotal()
	seg.Complete = true
	ts.mu.Unlock()
	return nil
}

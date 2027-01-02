package engine

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jlaffaye/ftp"
)

// dialFTPWithTLS 建立 FTP / FTPS（含 FTPES，显式 AUTH TLS + PROT P）连接。
// insecureSkipVerify 仅在用户显式开启 ftpsInsecure（自签证书场景）时跳过证书链校验。
// SSRF 防护启用（allowPrivate=false）时先解析并过滤目标主机，只拨号允许的公网 IP（与 HTTP 一致）。
func dialFTPWithTLS(ctx context.Context, u *url.URL, insecureSkipVerify, allowPrivate, allowLoopback bool) (*ftp.ServerConn, error) {
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		port = "21"
	}
	ips, serr := ssrfAllowedIPs(ctx, host, allowPrivate, allowLoopback)
	if serr != nil {
		return nil, serr
	}
	user := "anonymous"
	pass := "anonymous@"
	if u.User != nil {
		user = u.User.Username()
		if p, ok := u.User.Password(); ok {
			pass = p
		}
	}
	opts := []ftp.DialOption{ftp.DialWithTimeout(20 * time.Second), ftp.DialWithContext(ctx)}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "ftps" || scheme == "ftpes" {
		opts = append(opts, ftp.DialWithExplicitTLS(&tls.Config{ServerName: host, InsecureSkipVerify: insecureSkipVerify}))
	}
	dialAndLogin := func(addr string) (*ftp.ServerConn, error) {
		conn, err := ftp.Dial(addr, opts...)
		if err != nil {
			return nil, err
		}
		if err := conn.Login(user, pass); err != nil {
			_ = conn.Quit()
			return nil, fmt.Errorf("ftp login: %w", err)
		}
		return conn, nil
	}
	if len(ips) == 0 {
		// SSRF 防护未启用：保持原样按 URL 主机拨号
		return dialAndLogin(net.JoinHostPort(host, port))
	}
	var lastErr error
	for _, ip := range ips {
		conn, err := dialAndLogin(net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("无法连接 FTP 主机 %s", host)
	}
	return nil, lastErr
}

// ftpSSRFPolicy 返回当前任务对 FTP/FTPS/SFTP 目标的 SSRF 策略（与 HTTP 一致）。
func (e *Engine) ftpSSRFPolicy(opts Options) (allowPrivate, allowLoopback bool) {
	allowPrivate = allowPrivateNetwork(e, opts)
	allowLoopback = allowPrivate || originLoopback(opts.originHost)
	return
}

// copyToFile 把 r 从 offset 起顺序写入 fh 并更新进度。
// 与 HTTP 分片读路径一致：256KiB 缓冲 + 批量进度落账，减少 read/WriteAt 系统调用
// 与 ts.mu 锁次数；FTP/SFTP 在 proot/弱设备上尤其受益。
func (e *Engine) copyToFile(ctx context.Context, ts *taskState, fh *os.File, r io.Reader, offset int64) (int64, error) {
	// SFTP 的 pkg/sftp File.Read 会把 >32KiB 的读拆成多个并发请求（最多 64 个在途）；
	// 1MiB 缓冲能让高延迟链路上同时有 ~33 个读请求在途，显著提升 SFTP 吞吐。
	// FTP 单连接也受益于更少的 read/WriteAt 系统调用。每任务常驻 1MiB。
	buf := make([]byte, 1<<20)
	pos := offset
	var pending int64
	pendingAt := time.Now()
	flush := func() {
		if pending == 0 {
			return
		}
		ts.mu.Lock()
		ts.done += pending
		pending = 0
		ts.mu.Unlock()
		pendingAt = time.Now()
	}
	// 无论正常结束还是出错，已写入的字节都要落账，保证续传进度准确。
	defer flush()
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if err := e.throttle(ctx, ts, int64(n)); err != nil {
				return pos, err
			}
			if _, werr := fh.WriteAt(buf[:n], pos); werr != nil {
				return pos, werr
			}
			pos += int64(n)
			pending += int64(n)
			if pending >= segmentProgressBytes || time.Since(pendingAt) >= segmentProgressInterval {
				flush()
			}
		}
		if rerr == io.EOF {
			return pos, nil
		}
		if rerr != nil {
			return pos, rerr
		}
	}
}

// downloadFTP 通过 FTP/FTPS 下载（单连接 + REST 断点续传）。
func (e *Engine) downloadFTP(ctx context.Context, ts *taskState, opts Options) error {
	ts.mu.Lock()
	rawURL := ts.task.URL
	dir := ts.task.Dir
	name := ts.task.Name
	ts.mu.Unlock()
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	allowPrivate, allowLoopback := e.ftpSSRFPolicy(opts)
	conn, err := dialFTPWithTLS(ctx, u, opts.FTPSInsecure, allowPrivate, allowLoopback)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Quit() }()

	// 目录树/递归展开时子任务带 RelDir：安全落到 Dir 的子目录（绝不逃逸 Dir）
	if opts.RelDir != "" {
		sub, serr := SafeSubDir(dir, opts.RelDir)
		if serr != nil {
			return serr
		}
		// RelDir 可由外部 Options.relDir 传入：除词法 SafeSubDir 外，再按真实路径校验白名单与符号链接链，
		// 防止白名单内的子符号链接（allowed/rel -> /outside）把 FTP 落盘引到白名单之外。
		if cerr := e.CheckAllowedDir(sub); cerr != nil {
			return cerr
		}
		if cerr := checkNoSymlinkChain(dir, filepath.Join(sub, "x")); cerr != nil {
			return cerr
		}
		if mkerr := os.MkdirAll(sub, 0o755); mkerr != nil {
			return mkerr
		}
		dir = sub
		ts.mu.Lock()
		ts.task.Dir = dir
		ts.mu.Unlock()
	}

	remotePath := u.Path
	if remotePath == "" || remotePath == "/" {
		return fmt.Errorf("ftp url has no path")
	}
	if name == "" {
		name = sanitizeName(path.Base(strings.TrimRight(remotePath, "/")))
		if name == "" {
			name = "download.bin"
		}
	}
	ts.mu.Lock()
	ts.task.Name = name
	ts.mu.Unlock()
	name = e.reserveName(ts)
	finalPath := filepath.Join(dir, name)
	partPath := finalPath + ".part"
	if err := checkNoSymlink(partPath, finalPath); err != nil {
		return err
	}

	size, sizeErr := conn.FileSize(remotePath)
	ts.mu.Lock()
	ts.task.Name = name
	ts.task.Protocol = string(DetectProtocol(rawURL))
	if sizeErr == nil && size >= 0 {
		ts.task.Total = size
	}
	ts.mu.Unlock()

	fh, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer fh.Close()

	// 只有本任务之前确实下过数据（Downloaded>0，说明是暂停/失败后的续传）才复用 .part；
	// 新任务若遇到同名残留 .part（旧任务或其它来源留下的），不能直接 append —— 否则会把不同文件拼在一起。
	ts.mu.Lock()
	resuming := ts.task.Downloaded > 0
	segResume := resuming && len(ts.task.Segments) > 0
	totalKnown := ts.task.Total
	ts.mu.Unlock()
	// 多连接分片任务的 .part 会预分配（Truncate 到全长），文件大小不再能代表已下载字节；
	// 但 .part 缺失/被截断时旧的分片进度同样不可信（例如取消/清理后重试、手动删了 .part），
	// 必须整体重下，不能沿用 Segments 跳过“已完成”分片写出稀疏损坏文件。
	if segResume && ftpPartResumeInvalid(partPath, totalKnown) {
		ts.mu.Lock()
		ts.task.Segments = nil
		ts.task.Downloaded = 0
		ts.done = 0
		ts.mu.Unlock()
		resuming = false
		segResume = false
	}
	var offset int64
	if resuming && !segResume {
		if fi, ferr := fh.Stat(); ferr == nil {
			offset = fi.Size()
		}
	}
	if segResume {
		// 多连接分片任务：进度以 Segments 为准，不能按 .part 文件大小判断完成（分段文件提前 Truncate 到全长）
		ts.mu.Lock()
		var sum int64
		for i := range ts.task.Segments {
			seg := &ts.task.Segments[i]
			total := seg.SegmentTotal()
			if seg.Done < 0 {
				seg.Done = 0
			}
			if seg.Done > total {
				seg.Done = total
			}
			if seg.Done == total {
				seg.Complete = true
			}
			sum += seg.Done
		}
		ts.done = sum
		ts.mu.Unlock()
	} else {
		if offset == 0 {
			_ = fh.Truncate(0)
		}
		if sizeErr == nil && size >= 0 && offset > size {
			offset = 0
			_ = fh.Truncate(0)
		}
		ts.mu.Lock()
		ts.done = offset
		ts.mu.Unlock()
	}

	// 多连接分片任务续传时如果服务器这次 FileSize 失败（size<=0），无法按段规划：
	// 清空分段状态回退单连接，避免文件大小未知时与稀疏 .part 混淆。
	if segResume && (sizeErr != nil || size <= 0) {
		ts.mu.Lock()
		ts.task.Segments = nil
		ts.task.Downloaded = 0
		ts.done = 0
		ts.mu.Unlock()
		_ = fh.Truncate(0)
		offset = 0
		segResume = false
	}

	// 多连接分片下载：仅在支持 REST 且文件足够大时启用；否则回退现有单连接逻辑。
	segmentedDone := false
	if sizeErr == nil && size > 0 && opts.Connections > 1 && size >= opts.MinSegmentSize*2 && (segResume || offset == 0) {
		if e.ftpRestSupported(ctx, u, opts, remotePath, size) {
			// 多连接用独立 worker 连接；关闭主连接，避免占用服务器的额外连接配额（defer 会再次 Quit，忽略错误）
			_ = conn.Quit()
			if serr := e.downloadFTPSegmented(ctx, ts, opts, u, remotePath, string(DetectProtocol(rawURL)), fh, size, opts.Connections); serr != nil {
				return serr
			}
			segmentedDone = true
		} else if segResume {
			// 服务器不支持 REST：已有分片进度无法按段续传，清空后回退单连接重下
			ts.mu.Lock()
			ts.task.Segments = nil
			ts.task.Downloaded = 0
			ts.done = 0
			ts.mu.Unlock()
			_ = fh.Truncate(0)
			offset = 0
		}
	}

	complete := segmentedDone || (sizeErr == nil && size >= 0 && offset == size && size > 0)
	if !complete {
		stop := e.startProgressTicker(ts)
		var r *ftp.Response
		if offset > 0 {
			r, err = conn.RetrFrom(remotePath, uint64(offset))
			if err != nil {
				// 服务器不支持 REST：退回首部下重
				offset = 0
				ts.mu.Lock()
				ts.done = 0
				ts.mu.Unlock()
				_ = fh.Truncate(0)
				r, err = conn.Retr(remotePath)
			}
		} else {
			r, err = conn.Retr(remotePath)
		}
		if err != nil {
			stop()
			return err
		}
		// ctx 取消时关闭数据流，避免服务器卡住时 Read 永远阻塞
		streamDone := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				_ = r.Close()
			case <-streamDone:
			}
		}()
		_, cerr := e.copyToFile(ctx, ts, fh, r, offset)
		close(streamDone)
		_ = r.Close()
		stop()
		if cerr != nil {
			return cerr
		}
	}

	ts.mu.Lock()
	if ts.task.Total == 0 {
		ts.task.Total = ts.done
	}
	total := ts.task.Total
	done := ts.done
	ts.mu.Unlock()
	if total > 0 && done != total {
		return fmt.Errorf("ftp incomplete: got %d want %d", done, total)
	}
	return e.finalizeFile(ts, fh, opts, partPath, finalPath)
}

var _ = strconv.Itoa

// ftpPartResumeInvalid 判断 .part 是否已缺失/被截断（多连接分片续传前校验）。
// 注意：分片任务的 .part 会被预分配到全长，因此这里只把「缺失/非普通文件/小于 Total」判为失效，
// 不能反过来用「大小 == Total」判断已完成——完成与否始终以 Segments 的 Done/Complete 为准。
func ftpPartResumeInvalid(partPath string, total int64) bool {
	fi, err := os.Stat(partPath)
	if err != nil || !fi.Mode().IsRegular() {
		return true
	}
	if total > 0 && fi.Size() < total {
		return true
	}
	return false
}

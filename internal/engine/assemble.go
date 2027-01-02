package engine

import (
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
)

// assembleSegmentsToFile 将已下载到本地的分片文件按顺序拼接到 outPath。
//
// 优化：先统计各分片长度并 Truncate 预分配输出文件，再并发 pwrite 到各自偏移
// （不再顺序 io.Copy，充分利用 copy 并发；预分配也避免文件系统反复扩展）。
// 注意：预分配后输出文件大小会提前等于全长，完成与否必须由本函数正常返回
// （全部分片都已复制成功）判断，不能按「文件大小 == total」判断，否则会假阳性。
func assembleSegmentsToFile(segPaths []string, outPath string) (int64, error) {
	if len(segPaths) == 0 {
		return 0, fmt.Errorf("empty segment list")
	}
	sizes := make([]int64, len(segPaths))
	offsets := make([]int64, len(segPaths))
	var total int64
	for i, p := range segPaths {
		fi, err := os.Stat(p)
		if err != nil {
			return 0, err
		}
		if !fi.Mode().IsRegular() {
			return 0, fmt.Errorf("segment %d is not a regular file: %s", i, p)
		}
		sizes[i] = fi.Size()
		offsets[i] = total
		total += fi.Size()
	}
	out, err := os.OpenFile(outPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	ok := false
	defer func() {
		_ = out.Close()
		if !ok {
			_ = os.Remove(outPath)
		}
	}()
	if err := out.Truncate(total); err != nil {
		return 0, err
	}
	workers := len(segPaths)
	if workers > 8 {
		workers = 8
	}
	var next int64 = -1
	var errMu sync.Mutex
	var firstErr error
	setErr := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}
	hasErr := func() bool {
		errMu.Lock()
		defer errMu.Unlock()
		return firstErr != nil
	}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 256<<10)
			for {
				i := int(atomic.AddInt64(&next, 1))
				if i >= len(segPaths) {
					return
				}
				if hasErr() {
					return
				}
				if sizes[i] == 0 {
					continue
				}
				src, oerr := os.Open(segPaths[i])
				if oerr != nil {
					setErr(oerr)
					return
				}
				w := io.NewOffsetWriter(out, offsets[i])
				_, cerr := io.CopyBuffer(w, src, buf)
				_ = src.Close()
				if cerr != nil {
					setErr(cerr)
					return
				}
			}
		}()
	}
	wg.Wait()
	errMu.Lock()
	ferr := firstErr
	errMu.Unlock()
	if ferr != nil {
		return 0, ferr
	}
	if err := out.Close(); err != nil {
		return 0, err
	}
	ok = true
	return total, nil
}

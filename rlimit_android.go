//go:build android

package main

import (
	"bufio"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// setSandboxMemoryLimit 给 __js-sandbox 子进程设置虚拟内存上限（RLIMIT_AS）。
//
// Android（CGO/bionic）二进制在 Go 运行时启动阶段就会预留约 12GB 虚拟地址空间（远高于 Linux 的 ~1.3GB），
// 直接设 4GiB 会让子进程在运行时分配阶段失败（runtime: cannot allocate memory）。
// 这里读取当前 VmSize，在“已映射 + 1GiB”处设置上限：既能容纳 goja 的正常解析，
// 又能把恶意脚本的内存炸弹限制在约 1GiB 额外空间内（超限分配失败/进程退出，父进程存活）。
func setSandboxMemoryLimit() {
	const headroom = 1 << 30 // 1 GiB
	current := int64(0)
	if f, err := os.Open("/proc/self/status"); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "VmSize:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
						current = kb << 10
					}
				}
				break
			}
		}
	}
	limit := uint64(current) + uint64(headroom)
	if limit < 2<<30 {
		limit = 2 << 30
	}
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_AS, &lim); err != nil {
		return
	}
	if lim.Cur != unix.RLIM_INFINITY && lim.Cur < limit {
		return // 已有更严格的限制，保留
	}
	lim.Cur = limit
	_ = unix.Setrlimit(unix.RLIMIT_AS, &lim)
}

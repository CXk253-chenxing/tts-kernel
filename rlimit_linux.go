//go:build linux && !android

package main

import (
	"golang.org/x/sys/unix"
)

// setSandboxMemoryLimit 给 __js-sandbox 子进程设置虚拟内存上限（RLIMIT_AS），
// 防止恶意 JS 脚本分配超大内存拖垮/打死内核主进程。
func setSandboxMemoryLimit() {
	const limit = 4 << 30 // 4 GiB：Go 运行时启动就预留约 1.3 GiB 虚拟地址空间，留足 goja 的余量
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_AS, &lim); err != nil {
		return
	}
	if lim.Cur != unix.RLIM_INFINITY && lim.Cur < limit {
		return // 已有更严格的限制
	}
	lim.Cur = limit
	_ = unix.Setrlimit(unix.RLIMIT_AS, &lim)
}

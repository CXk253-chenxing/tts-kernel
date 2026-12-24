//go:build linux || android

package main

import (
	"os"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// armParentDeathSignal 让 serve 进程在父进程（宿主 Web）退出/被强杀时自动收到 SIGKILL。
// 这样即使宿主没有走插件 dispose（例如强制结束），内核子进程也不会残留并拖住旧 Web / 容器退出。
// 注意：
//  1. PR_SET_PDEATHSIG 是「线程级」属性：绑定的是调用它的 OS 线程。Go 调度器可能让主 goroutine
//     迁移到别的 M，那个设置过的 M 也可能被回收，导致父进程退出时收不到信号。这里用
//     runtime.LockOSThread 把主 goroutine 钉在设置 PDEATHSIG 的线程上，保证整个进程生命周期有效。
//  2. fork 之后、prctl 之前的微窗口：若父进程已死，getppid() 会变成 1（被 init 收养）或不同于调用前记录的 ppid。
//     此时直接退出，不进入 serve 循环 —— 否则会成为孤儿进程，而孤儿内核会拖住旧 Web / 容器的退出，
//     表现为「重启 Web 时卡住、又没有报错原因」（有概率发生，取决于父进程被杀的时机）。
func armParentDeathSignal() {
	runtime.LockOSThread()
	before := syscall.Getppid()
	_ = unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(syscall.SIGKILL), 0, 0, 0)
	after := syscall.Getppid()
	// 仅在 prctl 前后父进程发生变化、且变为 init（ppid=1）时判定为「fork 后父进程已死」。
	// 若一开始父进程就是 pid 1（例如直接由 init 托管启动），before==1 && after==1，不应误杀。
	if before != after && after == 1 {
		os.Exit(0)
	}
}

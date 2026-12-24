//go:build !linux && !android

package main

// setSandboxMemoryLimit 在非 Linux 平台为空操作（没有 RLIMIT_AS 可用）。
func setSandboxMemoryLimit() {}

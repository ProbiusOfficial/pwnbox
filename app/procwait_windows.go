//go:build windows

package main

import (
	"time"

	"golang.org/x/sys/windows"
)

// waitPIDGone 等到目标进程退出或超时。超时就照常继续——总比永远起不来好。
func waitPIDGone(pid uint32, timeout time.Duration) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return // 进程已经不在了
	}
	defer windows.CloseHandle(h)
	ms := uint32(timeout / time.Millisecond)
	_, _ = windows.WaitForSingleObject(h, ms)
}

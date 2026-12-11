//go:build !windows

package main

import (
	"errors"
	"syscall"
	"time"
)

// waitPIDGone 等到目标进程退出或超时。超时就照常继续——总比永远起不来好。
func waitPIDGone(pid uint32, timeout time.Duration) {
	if pid == 0 {
		return
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		err := syscall.Kill(int(pid), 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

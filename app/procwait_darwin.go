//go:build darwin

package main

import (
	"syscall"
	"time"
)

// waitPIDGone 等到目标进程退出或超时。超时就照常继续——总比永远起不来好。
//
// 类 Unix 下用 kill(pid, 0) 探测存在性；每次 100ms 轮询，比 kqueue 简单，
// 而且这里只等一次更新后的重启，开销可以忽略。
func waitPIDGone(pid uint32, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(int(pid), 0); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

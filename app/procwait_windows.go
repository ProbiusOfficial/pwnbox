//go:build windows

package main

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// waitPIDGone 等到目标进程退出或超时。超时就照常继续——总比永远起不来好。
func waitPIDGone(pid uint32, timeout time.Duration) {
	_ = waitPIDGoneOK(pid, timeout)
}

// waitPIDGoneOK 与 waitPIDGone 相同，但返回目标进程是否已确认退出。
// Windows 上 Process.Signal(0) 不成立，必须用 WaitForSingleObject 才算真的「等到退出」。
func waitPIDGoneOK(pid uint32, timeout time.Duration) bool {
	if pid == 0 || pid == uint32(os.Getpid()) {
		// 等自己退出必然死等到超时；PID 0 不是有效用户进程。
		return true
	}
	if timeout < 0 {
		timeout = 0
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		// OpenProcess 对不存在的 PID 返回 ERROR_INVALID_PARAMETER；其它错误（如权限不足）
		// 不能证明进程已退出，返回 false 让调用方决定是否继续。
		return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(h)
	ms := uint32(timeout / time.Millisecond)
	ret, err := windows.WaitForSingleObject(h, ms)
	return err == nil && ret == windows.WAIT_OBJECT_0
}

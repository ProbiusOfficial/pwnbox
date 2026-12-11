//go:build windows

package main

import "syscall"

// procAttrs 返回子进程属性：hidden 时隐藏控制台窗口。
// 0x08000000 = CREATE_NO_WINDOW，0x00000008 = DETACHED_PROCESS。
func procAttrs(hidden bool) *syscall.SysProcAttr {
	if !hidden {
		return &syscall.SysProcAttr{CreationFlags: 0x00000008}
	}
	return &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}

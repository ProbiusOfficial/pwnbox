//go:build !windows

package main

import "syscall"

// procAttrs 返回子进程属性。类 Unix 下没有「隐藏控制台」的概念，
// 后台进程用独立进程组启动，避免 Ctrl+C / 终端关闭时被一起带走。
func procAttrs(hidden bool) *syscall.SysProcAttr {
	if !hidden {
		return nil
	}
	return &syscall.SysProcAttr{Setpgid: true}
}

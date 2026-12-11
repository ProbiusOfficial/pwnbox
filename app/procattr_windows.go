//go:build windows

package main

import "syscall"

// Win32 CreateProcess 的 dwCreationFlags（winbase.h）。
const (
	detachedProcess       = 0x00000008 // DETACHED_PROCESS
	createNewProcessGroup = 0x00000200 // CREATE_NEW_PROCESS_GROUP
	createNoWindow        = 0x08000000 // CREATE_NO_WINDOW
)

// procAttrs 返回子进程属性：
//   - hidden=true（daemon / qemu 探测等后台子进程）：不创建控制台窗口，并放入独立进程组，
//     避免从终端（wails dev / go run）启动时父进程收到 Ctrl+C 连带打断 vm stop 等清理流程。
//   - hidden=false（安装完成后拉起新的 GUI 实例）：脱离父进程控制台，但不设置 HideWindow，
//     否则 STARTUPINFO.wShowWindow=SW_HIDE 可能把新实例的主窗口一并隐藏。
func procAttrs(hidden bool) *syscall.SysProcAttr {
	if !hidden {
		return &syscall.SysProcAttr{CreationFlags: detachedProcess}
	}
	return &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow | createNewProcessGroup,
	}
}

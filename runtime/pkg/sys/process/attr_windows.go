//go:build windows

package process

import (
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

// SetHidden 设置 Windows 隐藏窗口属性。
func SetHidden(cmd *exec.Cmd) {
	cmd.SysProcAttr = DaemonAttr()
}

// DaemonAttr 返回 Windows 隐藏窗口的 SysProcAttr。
func DaemonAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}

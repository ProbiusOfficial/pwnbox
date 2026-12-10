//go:build !windows

package process

import (
	"os/exec"
	"syscall"
)

// SetHidden 非 Windows 上无操作。
func SetHidden(cmd *exec.Cmd) {}

// DaemonAttr 返回 daemon 进程的 SysProcAttr（Unix: 新会话）。
func DaemonAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}

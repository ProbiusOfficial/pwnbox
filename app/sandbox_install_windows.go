//go:build windows

package main

import (
	"errors"
	"fmt"
	"syscall"
)

// componentInstallNeedsSandboxStop：Windows 不允许覆盖运行中的 exe 与已映射的 DLL，
// 组件落盘前必须先把持锁进程停掉。Unix 侧 rename / O_TRUNC 对运行中的文件成立，不需要。
func componentInstallNeedsSandboxStop() bool { return true }

// sandboxProcessesRunning 只认当前 PWNBOX_HOME 的 daemon PID 和 VM 状态文件，
// 不把指定地址上的任意 TCP listener 当成自己的进程。
func sandboxProcessesRunning() bool {
	return sandboxProcessesRunningAt(currentDataDir())
}

func sandboxProcessesRunningAt(home string) bool {
	return daemonOwnedAndRunningAt(home) || len(pwnboxQEMUPIDsForHome(home)) > 0
}

func sandboxDaemonOwnedForInstall() bool { return currentDaemonOwnedAndRunning() }

func stopSandboxDaemon() error {
	return stopDaemonUsingRuntime(currentDataDir(), daemonAddress())
}

// forceStopSandboxProcesses 是最后手段，只结束已经通过当前 home/状态文件核实的 PID。
func forceStopSandboxProcesses() error { return stopSandboxProcesses() }

// componentInstallBusyError 把内核的 sharing / lock violation 翻译成用户能照做的提示，
// 而不是把 Go 的原始 PathError 原样丢到界面上。
func componentInstallBusyError(err error) error {
	if err == nil {
		return nil
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && (errno == 32 /* ERROR_SHARING_VIOLATION */ || errno == 33 /* ERROR_LOCK_VIOLATION */) {
		return fmt.Errorf("%w（组件文件正被本地服务或虚拟机占用，请先关闭虚拟机后重试）", err)
	}
	return err
}

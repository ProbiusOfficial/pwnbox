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

// sandboxProcessesRunning 做廉价判断：daemon 端口还在监听，或状态文件里的 QEMU 还活着。
// 这里不调 pwnboxQEMUPIDs()——它会额外拉 PowerShell 扫命令行，放进轮询里太贵。
func sandboxProcessesRunning() bool {
	if daemonAddrInUseAt(daemonAddress()) {
		return true
	}
	return len(pwnboxStateQEMUPIDs()) > 0
}

// forceStopSandboxProcesses 是最后手段，直接复用卸载侧的精确结束逻辑。
func forceStopSandboxProcesses() { stopSandboxProcesses() }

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

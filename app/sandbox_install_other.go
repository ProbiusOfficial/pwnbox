//go:build !windows

package main

// Unix 允许 rename / O_TRUNC 运行中的二进制（inode 换名，进程继续用旧 inode），
// 组件升级不需要先停沙箱；这三个函数保持空实现，避免平台分支散落各处。

func componentInstallNeedsSandboxStop() bool    { return false }
func sandboxProcessesRunning() bool             { return false }
func forceStopSandboxProcesses()                {}
func componentInstallBusyError(err error) error { return err }

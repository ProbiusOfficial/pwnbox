//go:build !windows

package main

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Unix 允许 rename / O_TRUNC 运行中的二进制（inode 换名，进程继续用旧 inode），
// 组件升级不需要先停沙箱；平台函数保持边界，避免差异散落各处。
func componentInstallNeedsSandboxStop() bool         { return false }
func sandboxProcessesRunning() bool                  { return false }
func sandboxProcessesRunningAt(_ string) bool        { return false }
func sandboxDaemonOwnedForInstall() bool             { return true }
func stopSandboxDaemon() error                       { return nil }
func stopSandboxProcessesAt(home, addr string) error { return stopDaemonUsingRuntime(home, addr) }
func forceStopSandboxProcesses() error               { return nil }
func componentInstallBusyError(err error) error      { return err }

func stopDaemonUsingRuntime(home, addr string) error {
	runtime, err := runtimePath()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, runtime, "daemon", "stop")
	cmd.Env = runtimeEnvFor(map[string]string{"PWNBOX_HOME": home, "PWNBOX_ADDR": addr})
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return fmt.Errorf("daemon stop 超时：%w", ctx.Err())
	}
	if err != nil && !strings.Contains(strings.ToLower(string(out)), "daemon not running") {
		return fmt.Errorf("daemon stop: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

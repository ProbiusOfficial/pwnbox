//go:build !windows

package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	sysprocess "pwnbox/runtime/pkg/sys/process"
)

func recoverKillDaemonCascade(pid int) {
	pidFile := daemonPIDPath()
	if !daemonPIDFileMatches(pid, pidFile) {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGINT)
	time.Sleep(200 * time.Millisecond)
	if processRunning(pid) && daemonPIDFileMatches(pid, pidFile) {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		time.Sleep(300 * time.Millisecond)
	}
	if processRunning(pid) && daemonPIDFileMatches(pid, pidFile) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	time.Sleep(200 * time.Millisecond)
}

// processIdentity 返回进程可执行名与启动时间（ps comm/etime）。
// comm 与 etime 分两次查询：同行多列时 macOS ps 会按固定列宽截断 comm 路径。
func processIdentity(pid int) (string, time.Time, bool) {
	if pid <= 0 {
		return "", time.Time{}, false
	}
	name := ""
	// Linux ps 的 comm 最多 15 字节，会把 runtime_linux_amd64 截断。
	// /proc/<pid>/exe 返回完整路径；macOS 没有 procfs 时继续使用 ps。
	if executable, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe"); err == nil {
		name = strings.TrimSpace(executable)
	}
	if name == "" {
		nameOut, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			return "", time.Time{}, false
		}
		name = strings.TrimSpace(string(nameOut))
	}
	start, ok := sysprocess.ProcessStartTime(pid)
	if !ok {
		return "", time.Time{}, false
	}
	return name, start, true
}

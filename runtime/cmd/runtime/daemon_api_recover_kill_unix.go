//go:build !windows

package main

import (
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
	nameOut, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", time.Time{}, false
	}
	start, ok := sysprocess.ProcessStartTime(pid)
	if !ok {
		return "", time.Time{}, false
	}
	return strings.TrimSpace(string(nameOut)), start, true
}

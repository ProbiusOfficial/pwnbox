//go:build windows

package main

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	sysprocess "pwnbox/runtime/pkg/sys/process"
)

func recoverKillDaemonCascade(pid int) {}

// processIdentity 返回进程可执行名与启动时间（tasklist + powershell）
func processIdentity(pid int) (string, time.Time, bool) {
	if pid <= 0 {
		return "", time.Time{}, false
	}
	listCmd := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/NH", "/FO", "CSV")
	sysprocess.SetHidden(listCmd)
	out, err := listCmd.Output()
	if err != nil {
		return "", time.Time{}, false
	}
	line := strings.TrimSpace(string(out))
	if !strings.HasPrefix(line, "\"") {
		return "", time.Time{}, false
	}
	name := strings.Trim(strings.SplitN(line, ",", 2)[0], "\"")
	start, ok := sysprocess.ProcessStartTime(pid)
	if !ok {
		return "", time.Time{}, false
	}
	return name, start, true
}

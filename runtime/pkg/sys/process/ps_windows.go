//go:build windows

package process

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ProcessStartTime 返回进程启动时间（Windows: powershell）。
func ProcessStartTime(pid int) (time.Time, bool) {
	if pid <= 0 {
		return time.Time{}, false
	}
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command",
		fmt.Sprintf("[int64]([datetimeoffset](Get-Process -Id %d).StartTime).ToUnixTimeSeconds()", pid))
	SetHidden(cmd)
	output, err := cmd.Output()
	if err != nil {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(strings.TrimSpace(string(output)), 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}

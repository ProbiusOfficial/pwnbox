//go:build !windows

package process

import (
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ProcessStartTime 返回进程启动时间（由 ps etime 推算）。
func ProcessStartTime(pid int) (time.Time, bool) {
	if pid <= 0 {
		return time.Time{}, false
	}
	out, err := exec.Command("ps", "-o", "etime=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return time.Time{}, false
	}
	elapsed, ok := parsePSElapsed(strings.TrimSpace(string(out)))
	if !ok {
		return time.Time{}, false
	}
	return time.Now().Add(-elapsed), true
}

// parsePSElapsed 解析 ps etime 输出：[[dd-]hh:]mm:ss
func parsePSElapsed(s string) (time.Duration, bool) {
	if s == "" {
		return 0, false
	}
	var days int64
	if i := strings.Index(s, "-"); i >= 0 {
		d, err := strconv.ParseInt(s[:i], 10, 64)
		if err != nil {
			return 0, false
		}
		days = d
		s = s[i+1:]
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	nums := make([]int64, 0, 3)
	for _, p := range parts {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return 0, false
		}
		nums = append(nums, n)
	}
	var hours, minutes, seconds int64
	if len(nums) == 2 {
		minutes, seconds = nums[0], nums[1]
	} else {
		hours, minutes, seconds = nums[0], nums[1], nums[2]
	}
	return time.Duration(days*24*3600+hours*3600+minutes*60+seconds) * time.Second, true
}

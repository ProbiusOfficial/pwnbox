//go:build darwin

package config

import "golang.org/x/sys/unix"

func detectTotalMemoryMB() int64 {
	mem, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 4096
	}
	return int64(mem / (1024 * 1024))
}

//go:build !windows && !darwin

package vm

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// listQEMUProcesses 在类 Unix 上扫 /proc。
// comm 会被内核截到 15 字符，但 "qemu-system-x86" 仍然保留得住 qemu-system- 前缀。
func listQEMUProcesses() []QEMUProcess {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil // darwin 没有 /proc：交给状态文件那一路
	}
	var out []QEMUProcess
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		if err != nil {
			continue
		}
		name := strings.TrimSpace(string(raw))
		if !strings.HasPrefix(strings.ToLower(name), "qemu-system-") {
			continue
		}
		exe, _ := os.Readlink(filepath.Join("/proc", e.Name(), "exe"))
		out = append(out, QEMUProcess{PID: pid, Exe: exe, Name: name})
	}
	return out
}

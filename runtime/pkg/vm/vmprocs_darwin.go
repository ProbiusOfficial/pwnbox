//go:build darwin

package vm

import (
	"bytes"
	"strings"

	"golang.org/x/sys/unix"
)

// listQEMUProcesses 在 macOS 上通过 sysctl kern.proc 枚举进程（无 /proc，也不起 ps 子进程）。
func listQEMUProcesses() []QEMUProcess {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc", 0)
	if err != nil {
		return nil
	}
	var out []QEMUProcess
	for _, p := range procs {
		pid := int(p.Proc.P_pid)
		if pid <= 0 {
			continue
		}
		name := string(bytes.TrimRight(p.Proc.P_comm[:], "\x00"))
		if !strings.HasPrefix(strings.ToLower(name), "qemu-system-") {
			continue
		}
		startedAt, _ := p.Proc.P_starttime.Unix()
		out = append(out, QEMUProcess{
			PID:       pid,
			Exe:       darwinProcessPath(pid),
			Name:      name,
			StartedAt: startedAt,
		})
	}
	return out
}

// darwinProcessPath 通过 kern.procargs2 取可执行文件路径；受 SIP/权限限制时返回空串。
func darwinProcessPath(pid int) string {
	buf, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(buf) <= 4 {
		return ""
	}
	// 前 4 字节是 argc，其后第一个 NUL 结尾的字符串是可执行文件路径。
	rest := buf[4:]
	end := bytes.IndexByte(rest, 0)
	if end <= 0 {
		return ""
	}
	path := string(rest[:end])
	if !strings.HasPrefix(path, "/") {
		return ""
	}
	return path
}

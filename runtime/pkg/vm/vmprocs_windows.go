//go:build windows

package vm

import (
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// listQEMUProcesses 用 toolhelp 快照枚举进程。
// 不用 PowerShell / tasklist：面板每次刷新都要跑一遍，起子进程要几百毫秒。
func listQEMUProcesses() []QEMUProcess {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snap)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))

	var out []QEMUProcess
	for err = windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		name := windows.UTF16ToString(entry.ExeFile[:])
		if !strings.HasPrefix(strings.ToLower(name), "qemu-system-") {
			continue
		}
		pid := int(entry.ProcessID)
		exe, _ := processImageName(pid)
		out = append(out, QEMUProcess{
			PID:       pid,
			Exe:       exe,
			Name:      filepath.Base(name),
			StartedAt: processStartUnix(pid),
		})
	}
	return out
}

// processStartUnix 取进程创建时间（Win32 GetProcessTimes，微秒级）。
func processStartUnix(pid int) int64 {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(h)
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return 0
	}
	return time.Unix(0, creation.Nanoseconds()).Unix()
}

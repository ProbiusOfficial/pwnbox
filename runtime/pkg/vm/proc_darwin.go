//go:build darwin

package vm

import "golang.org/x/sys/unix"

// XNU bsd/sys/proc.h: SZOMB = 5（x/sys/unix 未导出该常量）。
const darwinSZOMB = 5

// isZombieProcess 通过 kern.proc.pid 检查进程是否已被终止但尚未被父进程 waitpid 回收。
func isZombieProcess(pid int) bool {
	if pid <= 0 {
		return false
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc", 1, pid) // KERN_PROC_PID = 1
	if err != nil || len(procs) != 1 {
		return false
	}
	return procs[0].Proc.P_stat == darwinSZOMB
}

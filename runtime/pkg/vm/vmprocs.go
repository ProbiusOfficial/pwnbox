package vm

// QEMU 进程管理：给桌面端「运行中的虚拟机」面板提供数据。
//
// 两个来源合并才完整：
//   - 状态文件（<home>/vms/*.json）：知道 VM 名字、架构、agent 端口，属于本数据目录；
//   - 系统进程扫描：能抓到「状态已丢但进程还在」的残留（daemon 被杀、目录被删、
//     上一次安装留下的孤儿），这类只能看到 PID 与可执行文件路径。
//
// 只认 qemu-system-* 前缀的进程：PID 复用和同名进程都可能骗人，名字这一层过滤是最低门槛。

import "fmt"

// QEMUProcess 是系统里跑着的一个 QEMU 进程。
type QEMUProcess struct {
	PID       int    `json:"pid"`
	Exe       string `json:"exe,omitempty"`
	Name      string `json:"name,omitempty"` // 进程映像名，如 qemu-system-x86_64.exe
	StartedAt int64  `json:"startedAt,omitempty"`
}

// ListQEMUProcesses 列出本机所有 qemu-system-* 进程（不含判断归属）。
func ListQEMUProcesses() []QEMUProcess {
	procs := listQEMUProcesses()
	if procs == nil {
		return []QEMUProcess{}
	}
	return procs
}

// KillQEMUProcess 结束一个 QEMU 进程。调用方负责先确认这确实是要关的那台。
// 先校验映像名：宁可不杀，也不误杀一个被复用了 PID 的普通进程。
func KillQEMUProcess(pid int) error {
	if pid <= 0 {
		return fmt.Errorf("invalid pid %d", pid)
	}
	if !isProcessAlive(pid) || isZombieProcess(pid) {
		return nil // 已经退出（含待父进程回收的僵尸），按成功处理
	}
	if !isQEMUProcess(pid) {
		return fmt.Errorf("process %d is not a qemu-system process", pid)
	}
	return killProcess(pid)
}

//go:build !windows

package vm

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	sysprocess "pwnbox/runtime/pkg/sys/process"
)

// killProcess 优雅停止进程（Unix: SIGTERM → 等待 → SIGKILL）
func killProcess(pid int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}

	if err := proc.Signal(syscall.SIGTERM); err != nil && !hasProcessExited(pid) {
		return fmt.Errorf("send SIGTERM to process %d: %w", pid, err)
	}
	for i := 0; i < 50; i++ {
		if hasProcessExited(pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}

	if err := proc.Kill(); err != nil && !hasProcessExited(pid) {
		return fmt.Errorf("kill process %d: %w", pid, err)
	}
	for i := 0; i < 50; i++ {
		if hasProcessExited(pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("process %d did not exit after SIGKILL", pid)
}

// hasProcessExited 把僵尸进程视为已退出：kill(pid, 0) 在父进程 waitpid 前仍返回成功。
func hasProcessExited(pid int) bool {
	return !isProcessAlive(pid) || isZombieProcess(pid)
}

// isProcessAlive 检查进程是否存活（Unix: kill -0）
func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// isQEMUProcess 检查 PID 是否为 qemu-system-* 进程（防止 PID 复用后误判/误杀）
func isQEMUProcess(pid int) bool {
	if pid <= 0 {
		return false
	}
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	name := filepath.Base(strings.TrimSpace(string(out)))
	return strings.HasPrefix(name, "qemu-system-")
}

func rngObjectArg() string {
	return "rng-random,id=rng0,filename=/dev/urandom"
}

// isKVMAvailable 检查 KVM 是否可用
func isKVMAvailable() bool {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// detectAccel 探测最佳加速器：Linux KVM > TCG，macOS HVF > TCG
func detectAccel(qemuBin string) string {
	switch runtime.GOOS {
	case "linux":
		if isKVMAvailable() {
			return "kvm"
		}
		fmt.Fprintf(os.Stderr, "KVM unavailable (/dev/kvm not accessible), using TCG (slower).\n")
		return "tcg"
	case "darwin":
		// 探测当前 macOS 宿主机是否支持 HVF（Apple Silicon 与 Intel Mac 均可用）
		if probeAccelUnix(qemuBin, "hvf") {
			return "hvf"
		}
		fmt.Fprintf(os.Stderr, "HVF unavailable, using TCG (slower).\n")
		return "tcg"
	default:
		return "tcg"
	}
}

// probeAccelUnix 快速探测加速器是否可用（启动 QEMU 1 秒内不退出则可用）
func probeAccelUnix(qemuBin, accel string) bool {
	machine := "q35"
	if runtime.GOARCH == "arm64" {
		machine = "virt"
	}
	args := []string{"-accel", accel, "-machine", machine, "-display", "none", "-S"}
	args = append(args, qemuBiosDirArgs(qemuBin)...)
	cmd := exec.Command(qemuBin, args...)
	sysprocess.SetHidden(cmd)
	return qemuAccelProbeOK(cmd)
}

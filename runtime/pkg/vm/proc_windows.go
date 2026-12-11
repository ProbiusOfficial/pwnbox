//go:build windows

package vm

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	sysprocess "pwnbox/runtime/pkg/sys/process"
)

// killProcess 停止进程（Windows: 直接 Kill）
func killProcess(pid int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := proc.Kill(); err != nil && isProcessAlive(pid) {
		cmd := exec.Command("taskkill", "/PID", fmt.Sprintf("%d", pid), "/T", "/F")
		sysprocess.SetHidden(cmd)
		if out, taskErr := cmd.CombinedOutput(); taskErr != nil && isProcessAlive(pid) {
			return fmt.Errorf("kill process %d: %w; taskkill: %s: %w", pid, err, strings.TrimSpace(string(out)), taskErr)
		}
	}
	for i := 0; i < 50; i++ {
		time.Sleep(100 * time.Millisecond)
		if !isProcessAlive(pid) {
			return nil
		}
	}
	return fmt.Errorf("process %d did not exit after kill", pid)
}

// processImageName 用 Win32 API 取进程映像路径与存活状态。
// 原先用 tasklist 子进程判断，单次 0.2-2s；而每个 exec/镜像调用都会走 2 次以上，
// 前端表现为「切目录/开镜像页卡好几秒」。OpenProcess + QueryFullProcessImageName 是微秒级。
func processImageName(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return "", false
	}
	const stillActive = 259
	if code != stillActive {
		return "", false
	}
	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return "", false
	}
	return windows.UTF16ToString(buf[:size]), true
}

// isProcessAlive 检查进程是否存活（FindProcess 在 Windows 上总是成功，不能用它判断）。
func isProcessAlive(pid int) bool {
	_, ok := processImageName(pid)
	return ok
}

// isQEMUProcess 检查 PID 是否为 qemu-system-* 进程（防止 PID 复用后误判/误杀）。
func isQEMUProcess(pid int) bool {
	name, ok := processImageName(pid)
	if !ok {
		return false
	}
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(name, "\\", "/")))
	return strings.HasPrefix(base, "qemu-system-")
}

// isKVMAvailable Windows 上不支持 KVM
func isKVMAvailable() bool {
	return false
}

// isZombieProcess Windows 由 GetExitCodeProcess 判断退出，无 Unix 僵尸态。
func isZombieProcess(pid int) bool {
	return false
}

// rngObjectArg Windows 上 QEMU 不支持 rng-random，使用内置 rng-builtin
func rngObjectArg() string {
	return "rng-builtin,id=rng0"
}

// detectAccel 探测最佳加速器：Windows WHPX > HAXM > TCG
func detectAccel(qemuBin string) string {
	if probeWHPXWorks(qemuBin) {
		return "whpx"
	}
	if probeHAXMWorks(qemuBin) {
		fmt.Fprintf(os.Stderr, "WHPX unavailable, using HAXM.\n")
		return "hax"
	}
	fmt.Fprintf(os.Stderr, "No hardware acceleration (WHPX/HAXM unavailable), using TCG (slower).\n")
	return "tcg"
}

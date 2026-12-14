package vm

import (
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const qemuAccelProbeDuration = time.Second

func qemuMachineForBinary(qemuBin string) string {
	if strings.Contains(strings.ToLower(filepath.Base(qemuBin)), "aarch64") {
		return "virt"
	}
	return "q35"
}

// qemuAccelProbeOK 启动已配置好的 QEMU 探针命令：若 1s 内进程未退出则认为加速器可用。
func qemuAccelProbeOK(cmd *exec.Cmd) bool {
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return false
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
		return false
	case <-time.After(qemuAccelProbeDuration):
		killQemuAccelProbe(cmd)
		<-done
		return true
	}
}

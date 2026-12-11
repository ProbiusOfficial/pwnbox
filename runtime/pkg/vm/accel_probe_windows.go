//go:build windows

package vm

import (
	"os/exec"
	"runtime"

	sysprocess "pwnbox/runtime/pkg/sys/process"
)

// probeAccelWorks 快速探测指定加速器是否可用（启动 QEMU 1 秒内不退出则认为可用）。
// 必须带上 -L 固件目录：便携 QEMU 找不到编译期前缀时会在加载 BIOS 阶段就退出，
// 不带 -L 会把"找不到 BIOS"误判成"加速器不可用"，从而白白退回 TCG。
func probeAccelWorks(qemuBin, accel string) bool {
	machine := "q35"
	if runtime.GOARCH == "arm64" {
		machine = "virt"
	}
	args := []string{
		"-accel", accel,
		"-machine", machine,
		"-display", "none",
		"-S",
	}
	args = append(args, qemuBiosDirArgs(qemuBin)...)
	cmd := exec.Command(qemuBin, args...)
	sysprocess.SetHidden(cmd)
	return qemuAccelProbeOK(cmd)
}

func probeWHPXWorks(qemuBin string) bool {
	return probeAccelWorks(qemuBin, "whpx")
}

func probeHAXMWorks(qemuBin string) bool {
	return probeAccelWorks(qemuBin, "hax")
}

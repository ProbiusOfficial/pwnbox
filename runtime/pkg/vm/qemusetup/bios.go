package qemusetup

import (
	"os"
	"path/filepath"
	"strings"

	"pwnbox/runtime/pkg/paths"
)

// BIOSDirArgs 返回便携 QEMU 需要的 -L 参数。
//
// QEMU 只认编译期前缀（如 C:\Program Files\qemu\share），不认相对 exe 的路径；
// 学员机器上没装 QEMU 时，不带 -L 会在加载 BIOS 阶段直接退出。
// 启动参数与加速器探针都必须走这里，否则探针会把"找不到 BIOS"误判成"加速器不可用"。
func BIOSDirArgs(qemuBin string) []string {
	if strings.TrimSpace(qemuBin) == "" {
		return nil
	}
	guestArch := paths.ArchAMD64
	if strings.Contains(strings.ToLower(filepath.Base(qemuBin)), "aarch64") {
		guestArch = paths.ArchARM64
	}
	withAbs := func(dir string) []string {
		if abs, err := filepath.Abs(dir); err == nil {
			return []string{"-L", abs}
		}
		return []string{"-L", dir}
	}
	if v := strings.TrimSpace(os.Getenv("PWNBOX_QEMU_BIOS")); paths.HasFirmwareForArch(v, guestArch) {
		return withAbs(v)
	}
	binDir := filepath.Dir(qemuBin)
	for _, cand := range []string{
		filepath.Join(binDir, "..", "share", "qemu"),
		filepath.Join(binDir, "..", "share"),
		filepath.Join(binDir, "share"),
	} {
		if paths.HasFirmwareForArch(cand, guestArch) {
			return withAbs(cand)
		}
	}
	return nil
}

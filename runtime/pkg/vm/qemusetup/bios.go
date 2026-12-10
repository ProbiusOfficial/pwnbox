package qemusetup

import (
	"os"
	"path/filepath"
	"strings"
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
	hasBios := func(dir string) bool {
		if strings.TrimSpace(dir) == "" {
			return false
		}
		st, err := os.Stat(filepath.Join(dir, "bios-256k.bin"))
		return err == nil && !st.IsDir()
	}
	if v := strings.TrimSpace(os.Getenv("PWNBOX_QEMU_BIOS")); hasBios(v) {
		return []string{"-L", v}
	}
	binDir := filepath.Dir(qemuBin)
	for _, cand := range []string{
		filepath.Join(binDir, "..", "share", "qemu"),
		filepath.Join(binDir, "..", "share"),
		filepath.Join(binDir, "share"),
	} {
		if !hasBios(cand) {
			continue
		}
		if abs, err := filepath.Abs(cand); err == nil {
			return []string{"-L", abs}
		}
		return []string{"-L", cand}
	}
	return nil
}

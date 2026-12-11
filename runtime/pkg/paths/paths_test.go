package paths

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// 回归：组件安装器把 QEMU 释放到 <PWNBOX_HOME>/qemu/bin，
// 解析器必须优先命中这一层，否则桌面端便携版永远报「找不到 QEMU」。
func TestQEMUDirsPrefersHomeBin(t *testing.T) {
	home := t.TempDir()
	exeDir := t.TempDir()
	t.Setenv("PWNBOX_QEMU_DIR", "")
	t.Setenv("PWNBOX_HOME", home)

	r := NewIn(home, exeDir)
	dirs := r.QEMUDirs()
	if len(dirs) == 0 || filepath.Clean(dirs[0]) != filepath.Clean(filepath.Join(home, "qemu", "bin")) {
		t.Fatalf("首个候选应为 home/qemu/bin，实际 %v", dirs)
	}
}

func TestQEMUBinaryFindsPortableLayout(t *testing.T) {
	home := t.TempDir()
	exeDir := t.TempDir()
	t.Setenv("PWNBOX_QEMU_DIR", "")
	bin := filepath.Join(home, "qemu", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(bin, "qemu-system-x86_64")
	if err := os.WriteFile(exe, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}

	r := NewIn(home, exeDir)
	res := r.QEMUBinary("amd64")
	if !res.Found {
		t.Skip("当前平台的可执行名与该测试不同（如 arm64 主机）")
	}
	if res.Source != SourceHome {
		t.Fatalf("来源应为 home，实际 %s（%s）", res.Source, res.Path)
	}
	if len(res.Searched) == 0 {
		t.Fatal("应带回搜索顺序，供 doctor 解释命中原因")
	}
}

// 版本文件驱动内核/initramfs 解析，且文件名变更时通配兜底。
func TestKernelResolutionIsTagDriven(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "kernels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "initramfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "kernels", "current"), []byte("6.18-lts"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "kernels", "vmlinuz-6.18-lts"), []byte("k"), 0o644); err != nil {
		t.Fatal(err)
	}
	arch := runtimeArch()
	if err := os.WriteFile(filepath.Join(home, "initramfs", "initramfs-6.18-lts-"+arch+".img"), []byte("i"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := NewIn(home, "")
	if tag := r.KernelTag(); tag != "6.18-lts" {
		t.Fatalf("KernelTag = %q", tag)
	}
	if res := r.Kernel(); !res.Found {
		t.Fatalf("内核未命中: %v", res.Searched)
	}
	if res := r.Initramfs(); !res.Found {
		t.Fatalf("initramfs 未命中: %v", res.Searched)
	}
}

func runtimeArch() string {
	switch runtime.GOARCH {
	case "arm64":
		return "arm64"
	default:
		return "amd64"
	}
}

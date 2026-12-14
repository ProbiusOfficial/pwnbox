package qemusetup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBIOSDirArgsPortableLayout(t *testing.T) {
	t.Setenv("PWNBOX_QEMU_BIOS", "")
	bundle := t.TempDir()
	binDir := filepath.Join(bundle, "qemu", "bin")
	fwDir := filepath.Join(bundle, "qemu", "share", "qemu")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fwDir, 0o755); err != nil {
		t.Fatal(err)
	}
	qemuBin := filepath.Join(binDir, "qemu-system-x86_64")

	if args := BIOSDirArgs(qemuBin); args != nil {
		t.Fatalf("空固件目录不应返回 -L: %v", args)
	}
	if err := os.WriteFile(filepath.Join(fwDir, "bios-256k.bin"), []byte("bios"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := []string{"-L", fwDir}
	got := BIOSDirArgs(qemuBin)
	if len(got) != 2 || got[0] != "-L" || got[1] != want[1] {
		t.Fatalf("BIOSDirArgs = %v, want %v", got, want)
	}
}

func TestBIOSDirArgsARM64UEFIAndEnvOverride(t *testing.T) {
	bundle := t.TempDir()
	binDir := filepath.Join(bundle, "bin")
	fwDir := filepath.Join(bundle, "share", "qemu")
	if err := os.MkdirAll(fwDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fwDir, "edk2-aarch64-code.fd"), []byte("uefi"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_QEMU_BIOS", "")
	if got := BIOSDirArgs(filepath.Join(binDir, "qemu-system-aarch64")); len(got) != 2 || got[1] != fwDir {
		t.Fatalf("arm64 UEFI 固件目录应命中: %v", got)
	}

	override := t.TempDir()
	t.Setenv("PWNBOX_QEMU_BIOS", override)
	if got := BIOSDirArgs(filepath.Join(binDir, "qemu-system-aarch64")); len(got) != 2 || got[1] != fwDir {
		t.Fatalf("无固件的覆盖目录应忽略并回落: %v", got)
	}
	if err := os.WriteFile(filepath.Join(override, "edk2-aarch64-code.fd"), []byte("uefi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := BIOSDirArgs(filepath.Join(binDir, "qemu-system-aarch64")); len(got) != 2 || got[1] != override {
		t.Fatalf("PWNBOX_QEMU_BIOS 应优先: %v", got)
	}
}

//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinuxBinaryNamesAndSystemQEMUDirs(t *testing.T) {
	if got := exeSuffix(); got != "" {
		t.Fatalf("Linux 可执行文件不应有扩展名，实际 %q", got)
	}
	if got := appExeName(); got != "pwnbox" {
		t.Fatalf("appExeName() = %q, want pwnbox", got)
	}
	if got := runtimeFileName(); !strings.HasPrefix(got, "runtime_linux_") || strings.HasSuffix(got, ".exe") {
		t.Fatalf("runtimeFileName() = %q", got)
	}
	if got := qemuBinaryName(); got != "qemu-system-x86_64" {
		t.Fatalf("桌面端固定 amd64 客户机，qemuBinaryName() = %q", got)
	}
	dirs := systemQEMUDirs()
	if len(dirs) == 0 {
		t.Fatal("Linux 系统 QEMU 搜索目录不应为空")
	}
	for _, d := range dirs {
		if !filepath.IsAbs(d) {
			t.Fatalf("系统 QEMU 目录必须是绝对路径，实际 %q", d)
		}
	}
}

func TestLinuxFindQEMUBinaryInOverrideDir(t *testing.T) {
	isolateLinuxSettings(t)
	qemuDir := t.TempDir()
	bin := filepath.Join(qemuDir, qemuBinaryName())
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_QEMU_DIR", qemuDir)

	if got := findQEMUBinary(""); got != bin {
		t.Fatalf("应从 PWNBOX_QEMU_DIR 找到 QEMU，实际 %q", got)
	}
	if dirs := qemuSearchDirs(""); len(dirs) == 0 || dirs[0] != qemuDir {
		t.Fatalf("PWNBOX_QEMU_DIR 应排在搜索顺序首位，实际 %v", dirs)
	}

	exeDir := t.TempDir()
	exe := filepath.Join(exeDir, "pwnbox")
	if err := os.WriteFile(exe, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	exeQEMUDir := filepath.Join(exeDir, "qemu", "bin")
	if err := os.MkdirAll(exeQEMUDir, 0o755); err != nil {
		t.Fatal(err)
	}
	exeQEMU := filepath.Join(exeQEMUDir, qemuBinaryName())
	if err := os.WriteFile(exeQEMU, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(bin, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := findQEMUBinary(exe); got != exeQEMU {
		t.Fatalf("高优先级 QEMU 缺少可执行位时应继续查找带 +x 的实例，实际 %q", got)
	}
	if err := os.Chmod(exeQEMU, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := findQEMUBinary(exe); got == bin || got == exeQEMU {
		t.Fatalf("缺少可执行位的 QEMU 不应被判为可用，实际命中 %q", got)
	}
}

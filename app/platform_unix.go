//go:build !windows

package main

import (
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"syscall"
)

func hideWindow(cmd *exec.Cmd) {}

func detachProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func openFile(path string) error {
	if goruntime.GOOS == "darwin" {
		return exec.Command("open", path).Start()
	}
	return exec.Command("xdg-open", path).Start()
}

func openDir(dir string) error {
	if goruntime.GOOS == "darwin" {
		return exec.Command("open", dir).Start()
	}
	return exec.Command("xdg-open", dir).Start()
}

func appBinaryName() string {
	return "pwnbox"
}

func runtimeBinaryName() string {
	return "runtime_" + goruntime.GOOS + "_" + goruntime.GOARCH
}

func qemuBinaryName() string {
	if goruntime.GOARCH == "arm64" {
		return "qemu-system-aarch64"
	}
	return "qemu-system-x86_64"
}

func qemuExecutableNames() []string {
	return []string{"qemu-system-x86_64", "qemu-system-aarch64"}
}

func qemuExecutableGlob() string {
	return "qemu-system-*"
}

func systemQEMUDirs() []string {
	if goruntime.GOOS == "darwin" {
		return []string{"/opt/homebrew/bin", "/usr/local/bin", "/opt/local/bin"}
	}
	return []string{"/usr/local/bin", "/usr/bin", "/bin"}
}

func samePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b)
}

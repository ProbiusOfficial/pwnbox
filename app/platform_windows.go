//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
)

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}

func detachProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: false, CreationFlags: 0x00000008}
}

func openFile(path string) error {
	return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", path).Start()
}

func openDir(dir string) error {
	return exec.Command("explorer.exe", dir).Start()
}

func appBinaryName() string {
	return "pwnbox.exe"
}

func runtimeBinaryName() string {
	return "runtime_windows_" + goruntime.GOARCH + ".exe"
}

func qemuBinaryName() string {
	if goruntime.GOARCH == "arm64" {
		return "qemu-system-aarch64.exe"
	}
	return "qemu-system-x86_64.exe"
}

func qemuExecutableNames() []string {
	return []string{"qemu-system-x86_64.exe", "qemu-system-aarch64.exe"}
}

func qemuExecutableGlob() string {
	return "qemu-system-*.exe"
}

func systemQEMUDirs() []string {
	var dirs []string
	if v := strings.TrimSpace(os.Getenv("ProgramFiles")); v != "" {
		dirs = append(dirs, filepath.Join(v, "qemu"))
	}
	if v := strings.TrimSpace(os.Getenv("ProgramFiles(x86)")); v != "" {
		dirs = append(dirs, filepath.Join(v, "qemu"))
	}
	if v := strings.TrimSpace(os.Getenv("LocalAppData")); v != "" {
		dirs = append(dirs, filepath.Join(v, "Programs", "qemu"))
	}
	return dirs
}

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

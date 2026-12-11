package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// appExeName 返回主程序文件名：Windows 需要 .exe，macOS/Linux 不带扩展名。
func appExeName() string { return "pwnbox" + exeSuffix() }

// runtimeFileName 返回 runtime 二进制名：runtime_<goos>_<goarch>[.exe]。
// 与 runtime 的发布命名保持一致，分发包把同名文件放在 app 同级即可。
func runtimeFileName() string {
	return "runtime_" + runtime.GOOS + "_" + runtime.GOARCH + exeSuffix()
}

// appBundlePath 返回 .app 包路径；非 macOS 或开发态直接跑二进制时返回空。
func appBundlePath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	clean := filepath.Clean(exe)
	if idx := strings.Index(clean, ".app/Contents/MacOS/"); idx > 0 {
		return clean[:idx+len(".app")]
	}
	return ""
}

// defaultInstallDir 是「安装位置」的默认值：macOS 取 .app 所在的上级目录
// （通常是 /Applications），其他平台取 exe 所在目录。
func defaultInstallDir() string {
	if bundle := appBundlePath(); bundle != "" {
		return filepath.Dir(bundle)
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Dir(exe)
	}
	return ""
}

// openInFileManager 用系统文件管理器打开目录。
func openInFileManager(dir string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("explorer.exe", dir).Start()
	case "darwin":
		return exec.Command("open", dir).Start()
	default:
		return exec.Command("xdg-open", dir).Start()
	}
}

// openPathWithDefaultApp 用系统默认程序打开文件或 URL。
func openPathWithDefaultApp(path string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", path).Start()
	case "darwin":
		return exec.Command("open", path).Start()
	default:
		return exec.Command("xdg-open", path).Start()
	}
}

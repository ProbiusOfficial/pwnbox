//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
)

func updateTargetDirForPlatform(current string) string {
	if configured := configuredInstallDir(); configured != "" {
		return configured
	}
	return current
}

func replaceExeNative(target, next, expectedSHA256 string) (bool, error) {
	return false, nil
}

// Linux 的自动更新只走「安装目录可写就原地替换」（见 update.go 的 replaceExe）。
// 只读位置（/usr/local/bin、/opt 等）不调用 pkexec/sudo 提权：精简桌面或 SSH 会话
// 常没有 polkit 认证代理，且系统目录通常归包管理器管，不该用下载的二进制覆盖。
// 与 macOS 一致，直接说明原因和可操作的替代方案；next 会随 staging 一起被清理，
// 不要把它当成保留给用户的安装包路径。
func applyUpdateElevated(next, dir string) error {
	return applyUpdateElevatedWithSHA(next, dir, "")
}

func applyUpdateElevatedWithSHA(next, dir, expectedSHA256 string) error {
	return errors.New("Linux 下不自动提权替换；请将程序移到用户可写目录（如 ~/.local/bin 或 ~/.helloctf/pwnbox）后重试，或从 Release 下载新版本手动覆盖")
}

// updateApplyArgs 只在 Windows 有「提权助手」形态，其他平台没有。
func updateApplyArgs(args []string) (from, target string, waitPID int) {
	return "", "", 0
}

func runUpdateApplier(from, target string, waitPID int) int {
	fmt.Fprintln(os.Stderr, "apply-update: Linux 不支持提权更新助手，请在用户可写目录更新或手动替换")
	return 2
}

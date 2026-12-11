//go:build darwin

package main

import (
	"fmt"
	"os"
)

// macOS 的自动更新走「安装目录可写就原地替换」这条路（见 update.go 里的 replaceExe）。
// 只有 .app 放在只读卷/受管控目录时才会走到这里：不做提权弹窗，
// 直接告诉用户手动替换，避免用 osascript 骗取管理员口令。
func applyUpdateElevated(next, dir string) error {
	return fmt.Errorf("安装位置不可写（%s），macOS 下不自动提权替换；新版本已下载到 %s，请手动替换 .app", dir, next)
}

// updateApplyArgs 只在 Windows 有「提权助手」形态，其他平台没有。
func updateApplyArgs(args []string) (from, target string, waitPID int) {
	return "", "", 0
}

func runUpdateApplier(from, target string, waitPID int) int {
	fmt.Fprintln(os.Stderr, "apply-update: 仅 Windows 支持提权更新助手")
	return 2
}

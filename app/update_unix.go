//go:build !windows

package main

import "errors"

func updateApplyArgs(args []string) (from, target string, waitPID int) { return "", "", 0 }

func runUpdateApplier(from, target string, waitPID int) int { return 0 }

// shortcut: no pkexec/sudo elevation on Unix; add helper if system-wide packages need self-update
func applyUpdateElevated(next, dir string) error {
	return errors.New("当前安装目录不可写，请将程序放在用户可写目录或手动替换")
}

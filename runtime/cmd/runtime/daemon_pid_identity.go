package main

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

const daemonPIDReuseTolerance = 10 * time.Second

// daemonPIDFileMatches 防止 PID 复用误杀：进程名需与 runtime 可执行名一致，
// 且启动时间与 pid 文件 mtime 一致（容差数秒）。pid 文件由 daemon 启动时写入，
// 复用 PID 的进程启动时间必然远离该 mtime。
func daemonPIDFileMatches(pid int, pidFile string) bool {
	if pid <= 0 || !processRunning(pid) {
		return false
	}
	name, start, ok := processIdentity(pid)
	if !ok || !daemonProcessNameMatches(name) {
		return false
	}
	info, err := os.Stat(pidFile)
	if err != nil {
		return false
	}
	mtime := info.ModTime()
	return !start.Before(mtime.Add(-daemonPIDReuseTolerance)) && !start.After(mtime.Add(daemonPIDReuseTolerance))
}

// daemonProcessNameMatches 判断某 PID 的进程是否就是本 daemon：
// 可执行名与当前 runtime 二进制一致即成立。
// 不再按固定关键字匹配——那会把同名的主程序（如 pwnbox.exe）误判成 daemon 而误杀。
func daemonProcessNameMatches(name string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(name)))
	if base == "" {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	return base == strings.ToLower(filepath.Base(exe))
}

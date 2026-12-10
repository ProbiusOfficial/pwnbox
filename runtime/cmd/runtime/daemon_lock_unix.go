//go:build !windows

package main

import (
	"os"
	"syscall"
)

// lockDaemonStartup 用 flock 串行化 daemon 的「检查-启动」序列，防止并发 fork 出多个 daemon。
func lockDaemonStartup() (func(), error) {
	if err := ensureDaemonRunDir(pwnboxRunDir()); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(daemonLockPath(), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

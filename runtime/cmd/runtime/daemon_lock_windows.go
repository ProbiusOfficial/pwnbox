//go:build windows

package main

import (
	"fmt"
	"os"
	"time"
)

// lockDaemonStartup 用 O_EXCL 锁文件串行化 daemon 的「检查-启动」序列（Windows 无 flock）。
func lockDaemonStartup() (func(), error) {
	if err := ensureDaemonRunDir(pwnboxRunDir()); err != nil {
		return nil, err
	}
	path := daemonLockPath()
	deadline := time.Now().Add(30 * time.Second)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(path) }, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		// 持有者异常退出时锁文件会残留，超时后视为 stale 打破
		if info, statErr := os.Stat(path); statErr == nil && time.Since(info.ModTime()) > 2*time.Minute {
			_ = os.Remove(path)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timeout waiting for daemon startup lock")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

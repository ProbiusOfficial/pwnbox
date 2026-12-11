package main

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// waitForPreviousInstance 处理更新后的重启：新进程拿到 --after-update=<pid>，
// 必须先等旧进程真正退出再初始化。
//
// 否则两个实例会同时占用数据目录，并争抢 127.0.0.1:19735 —— 表现就是
// 新版本一启动就报「沙箱未能启动」，用户以为更新装坏了。
func waitForPreviousInstance() {
	for _, arg := range os.Args[1:] {
		if !strings.HasPrefix(arg, "--after-update") {
			continue
		}
		pidStr := strings.TrimPrefix(arg, "--after-update=")
		pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
		if err != nil || pid <= 0 {
			return
		}
		waitPIDGone(uint32(pid), 20*time.Second)
		return
	}
}

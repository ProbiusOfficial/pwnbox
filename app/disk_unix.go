//go:build !windows

package main

import "syscall"

// diskSpace 返回 path 所在文件系统的可用空间与总容量（字节）。
func diskSpace(path string) (free, total int64) {
	target := existingDir(path)
	if target == "" {
		return 0, 0
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(target, &st); err != nil {
		return 0, 0
	}
	return int64(uint64(st.Bavail) * uint64(st.Bsize)), int64(uint64(st.Blocks) * uint64(st.Bsize))
}

//go:build darwin

package main

import "syscall"

// diskSpace 返回 path 所在卷的可用空间与总容量（字节）。
func diskSpace(path string) (free, total int64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0
	}
	bs := int64(st.Bsize)
	return int64(st.Bavail) * bs, int64(st.Blocks) * bs
}

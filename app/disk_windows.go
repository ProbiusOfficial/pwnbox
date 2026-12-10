//go:build windows

package main

import "golang.org/x/sys/windows"

// diskSpace 返回 path 所在卷的可用空间与总容量（字节）。
func diskSpace(path string) (free, total int64) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0
	}
	var freeBytes, totalBytes, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &freeBytes, &totalBytes, &totalFree); err != nil {
		return 0, 0
	}
	return int64(freeBytes), int64(totalBytes)
}

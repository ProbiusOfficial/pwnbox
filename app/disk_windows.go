//go:build windows

package main

import (
	"math"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// diskSpace 返回 path 所在卷的可用空间与总容量（字节）。
//
// 安装向导允许选一个尚不存在的目录，直接拿它去问系统会失败；
// 先上溯到最近的已存在父目录，再取那一个卷的容量（与 disk_unix 行为一致）。
func diskSpace(path string) (free, total int64) {
	target := existingDir(path)
	if target == "" {
		return 0, 0
	}
	// GetDiskFreeSpaceExW 要求 UNC 路径（\\server\share）带尾部反斜杠；
	// existingDir 返回的是 Clean 后的路径，卷根目录需要补回反斜杠。
	if vol := filepath.VolumeName(target); vol != "" && samePath(target, vol) && !strings.HasSuffix(target, `\`) {
		target += `\`
	}
	p, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return 0, 0
	}
	var freeBytes, totalBytes, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &freeBytes, &totalBytes, &totalFree); err != nil {
		return 0, 0
	}
	return clampDiskBytes(freeBytes), clampDiskBytes(totalBytes)
}

func clampDiskBytes(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

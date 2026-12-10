//go:build linux

package main

import (
	"log"
	"os"
	"os/exec"
	"syscall"
)

// mountContainerdDisk mounts the virtio disk for containerd (Linux guest only).
func mountContainerdDisk() {
	if _, err := os.Stat(containerdDisk); err != nil {
		return
	}
	os.MkdirAll(containerdRoot, 0755)

	out, _ := exec.Command("blkid", containerdDisk).Output()
	if len(out) == 0 {
		if !formatDisk() {
			return
		}
	}

	if err := syscall.Mount(containerdDisk, containerdRoot, "ext4", 0, ""); err != nil {
		// 文件系统损坏时自动重格式化自愈（代价只是丢失缓存镜像，无需用户介入）
		log.Printf("mount %s -> %s failed: %v, reformatting...", containerdDisk, containerdRoot, err)
		if !formatDisk() {
			return
		}
		if err := syscall.Mount(containerdDisk, containerdRoot, "ext4", 0, ""); err != nil {
			log.Printf("mount %s -> %s failed after reformat: %v", containerdDisk, containerdRoot, err)
			return
		}
	}
	log.Printf("disk %s mounted at %s", containerdDisk, containerdRoot)
}

func formatDisk() bool {
	log.Printf("formatting %s as ext4...", containerdDisk)
	if o, err := exec.Command("mkfs.ext4", "-q", "-F", containerdDisk).CombinedOutput(); err != nil {
		log.Printf("mkfs.ext4 failed: %s: %v", string(o), err)
		return false
	}
	return true
}

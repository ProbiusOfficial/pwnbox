//go:build !windows

package vm

import (
	"os"
	"testing"
)

func TestIsQEMUProcessRejectsSelf(t *testing.T) {
	if isQEMUProcess(os.Getpid()) {
		t.Fatal("test process must not be detected as qemu-system-*")
	}
	if isQEMUProcess(0) || isQEMUProcess(-1) {
		t.Fatal("invalid pid must not be detected as qemu")
	}
}

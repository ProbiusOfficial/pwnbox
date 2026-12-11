//go:build !windows

package vm

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestProbeAccelUnixIncludesBIOSDir(t *testing.T) {
	bundle := t.TempDir()
	binDir := filepath.Join(bundle, "bin")
	fwDir := filepath.Join(bundle, "share", "qemu")
	if err := os.MkdirAll(fwDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fwDir, "bios-256k.bin"), []byte("bios"), 0o644); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$PWNBOX_TEST_PROBE_ARGS\"\nsleep 5\n"
	fakeQEMU := filepath.Join(binDir, "qemu-system-aarch64")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeQEMU, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_QEMU_BIOS", "")
	t.Setenv("PWNBOX_TEST_PROBE_ARGS", argsFile)

	if !probeAccelUnix(fakeQEMU, "hvf") {
		t.Fatal("fake QEMU 存活超过 1s，探针应通过")
	}
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("读取探针参数: %v", err)
	}
	got := strings.Split(strings.TrimSpace(string(data)), "\n")
	joined := strings.Join(got, " ")
	wantMachine := "q35"
	if runtime.GOARCH == "arm64" {
		wantMachine = "virt"
	}
	for _, want := range []string{"-accel hvf", "-machine " + wantMachine, "-L " + fwDir} {
		if !strings.Contains(joined, want) {
			t.Fatalf("探针参数 %q 缺少 %q", joined, want)
		}
	}
}

func TestZombieChildTreatedAsExited(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if isZombieProcess(pid) {
			if !hasProcessExited(pid) {
				t.Fatal("僵尸进程必须视为已退出，否则 killProcess 会空等超时")
			}
			if d := NewDaemon(t.TempDir()); d.isAlive(pid) {
				t.Fatal("僵尸进程不应判定为运行中的 VM")
			}
			_ = cmd.Wait()
			if isZombieProcess(pid) {
				t.Fatal("Wait 回收后不应再报告为僵尸")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	t.Fatal("子进程退出后未进入僵尸态")
}

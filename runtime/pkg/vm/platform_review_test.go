package vm

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"pwnbox/runtime/pkg/paths"
)

func TestQemuAccelProbeHelperProcess(t *testing.T) {
	switch os.Getenv("PWNBOX_TEST_PROBE_HELPER") {
	case "exit":
		os.Exit(3)
	case "sleep":
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}
}

func TestQemuAccelProbeOKReapsProcess(t *testing.T) {
	exitCmd := exec.Command(os.Args[0], "-test.run=^TestQemuAccelProbeHelperProcess$")
	exitCmd.Env = append(os.Environ(), "PWNBOX_TEST_PROBE_HELPER=exit")
	if qemuAccelProbeOK(exitCmd) {
		t.Fatal("立即退出的进程不应判定为加速器可用")
	}

	sleepCmd := exec.Command(os.Args[0], "-test.run=^TestQemuAccelProbeHelperProcess$")
	sleepCmd.Env = append(os.Environ(), "PWNBOX_TEST_PROBE_HELPER=sleep")
	start := time.Now()
	if !qemuAccelProbeOK(sleepCmd) {
		t.Fatal("存活超过探针窗口的进程应判定为可用")
	}
	if time.Since(start) < qemuAccelProbeDuration {
		t.Fatalf("探针过早返回: %v", time.Since(start))
	}
	if sleepCmd.ProcessState == nil {
		t.Fatal("探针返回前必须完成 Wait 回收子进程，避免僵尸进程与并发 Wait")
	}
	if isProcessAlive(sleepCmd.Process.Pid) {
		t.Fatalf("探针进程 %d 未被终止", sleepCmd.Process.Pid)
	}
}

func TestChooseAccelArchNormalization(t *testing.T) {
	t.Setenv("PWNBOX_QEMU_ACCEL", "sentinel-accel")
	host := paths.NormalizeArch(runtime.GOARCH)
	if got := chooseAccel("unused-qemu", " "+strings.ToUpper(host)+" "); got != "sentinel-accel" {
		t.Fatalf("同架构应读取 PWNBOX_QEMU_ACCEL，got %q", got)
	}
	alias := "x86_64"
	other := "arm64"
	if host == "arm64" {
		alias, other = "aarch64", "amd64"
	}
	if got := chooseAccel("unused-qemu", alias); got != "sentinel-accel" {
		t.Fatalf("架构别名 %q 应归一化为宿主架构 %q，got %q", alias, host, got)
	}
	if got := chooseAccel("unused-qemu", other); got != "tcg" {
		t.Fatalf("跨架构客户机 %q 必须使用 tcg，got %q", other, got)
	}
}

func TestBuildQEMUBootArgsArchAndAccel(t *testing.T) {
	amdArgs := strings.Join(buildQEMUBootArgs("tcg", "x86_64", 2048, 2, 19090, 0, "/k", "/i", "/t", "/d.qcow2", "unix:/m.sock"), " ")
	for _, want := range []string{"-machine q35", "-accel tcg,thread=multi", "-cpu max", "console=ttyS0"} {
		if !strings.Contains(amdArgs, want) {
			t.Fatalf("amd64 TCG 参数缺少 %q: %s", want, amdArgs)
		}
	}
	if strings.Contains(amdArgs, "ttyAMA0") {
		t.Fatalf("amd64 客户机不应使用 ttyAMA0: %s", amdArgs)
	}

	armArgs := strings.Join(buildQEMUBootArgs("hvf", "aarch64", 2048, 2, 19090, 0, "/k", "/i", "/t", "/d.qcow2", "unix:/m.sock"), " ")
	for _, want := range []string{"-M virt", "-accel hvf", "-cpu host", "console=ttyAMA0"} {
		if !strings.Contains(armArgs, want) {
			t.Fatalf("arm64 HVF 参数缺少 %q: %s", want, armArgs)
		}
	}
}

func TestOpenPrivateLogFileTightensPermissions(t *testing.T) {
	path := fmt.Sprintf("%s%cqemu.log", t.TempDir(), os.PathSeparator)
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := openPrivateLogFile(path)
	if err != nil {
		t.Fatalf("openPrivateLogFile: %v", err)
	}
	defer f.Close()
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("日志权限 = %o, want 600", got)
		}
	}
}

func TestQEMUMachineForBinaryUsesGuestArchitecture(t *testing.T) {
	if got := qemuMachineForBinary("/payload/qemu/bin/qemu-system-x86_64"); got != "q35" {
		t.Fatalf("x86_64 guest machine = %q, want q35", got)
	}
	if got := qemuMachineForBinary("/payload/qemu/bin/qemu-system-aarch64"); got != "virt" {
		t.Fatalf("arm64 guest machine = %q, want virt", got)
	}
}

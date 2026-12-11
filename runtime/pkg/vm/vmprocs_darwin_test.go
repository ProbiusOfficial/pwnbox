//go:build darwin

package vm

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDarwinProcessPathSelf(t *testing.T) {
	got := darwinProcessPath(os.Getpid())
	if !strings.HasPrefix(got, "/") {
		t.Fatalf("darwinProcessPath(self) = %q, want absolute path", got)
	}
	if _, err := os.Stat(got); err != nil {
		t.Fatalf("darwinProcessPath(self) = %q 不存在: %v", got, err)
	}
}

func TestListQEMUProcessesFindsAndKillsFakeQEMU(t *testing.T) {
	// 不能复制 /bin/sleep：Apple Silicon 启动约束会立刻 SIGKILL 离开系统卷的平台签名二进制。
	// 复制当前测试二进制（ad-hoc 签名）并以 helper 模式休眠。
	fake := filepath.Join(t.TempDir(), "qemu-system-x86_64")
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake, data, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(fake, "-test.run=^TestQemuAccelProbeHelperProcess$")
	cmd.Env = append(os.Environ(), "PWNBOX_TEST_PROBE_HELPER=sleep")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, p := range listQEMUProcesses() {
			if p.PID != cmd.Process.Pid {
				continue
			}
			if !strings.HasPrefix(p.Name, "qemu-system-") {
				t.Fatalf("Name = %q", p.Name)
			}
			if p.Exe != fake {
				t.Fatalf("Exe = %q, want %q", p.Exe, fake)
			}
			if p.StartedAt <= 0 {
				t.Fatalf("StartedAt = %d", p.StartedAt)
			}
			if err := KillQEMUProcess(p.PID); err != nil {
				t.Fatalf("KillQEMUProcess: %v", err)
			}
			_ = cmd.Wait()
			if isProcessAlive(p.PID) {
				t.Fatal("进程未被终止")
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("listQEMUProcesses 未发现运行中的 fake qemu-system-x86_64")
}

package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 当前测试进程不是 qemu-system-*，模拟 state 中的 PID 被无关进程复用的场景：
// Stop 必须只清理 state，不得杀掉该进程。
func TestDaemonStopRefusesNonQEMUPID(t *testing.T) {
	d := NewDaemon(t.TempDir())
	name := "reused"
	state := &VMState{Name: name, PID: os.Getpid(), StartedAt: time.Now()}
	if err := d.saveState(state); err != nil {
		t.Fatalf("saveState: %v", err)
	}
	err := d.Stop(name)
	if err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("Stop = %v, want stale cleaned error", err)
	}
	if _, err := d.GetState(name); err == nil {
		t.Fatal("expected state removed")
	}
	if !isProcessAlive(os.Getpid()) {
		t.Fatal("own process was killed by Stop")
	}
}

// IsRunning 对 PID 被复用（非 qemu 进程）的 state 应判定为停止并清理状态文件（磁盘保留复用）。
func TestDaemonIsRunningCleansReusedPID(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(dir)
	name := "reused"
	state := &VMState{Name: name, PID: os.Getpid(), AgentPort: 19099, StartedAt: time.Now()}
	if err := d.saveState(state); err != nil {
		t.Fatalf("saveState: %v", err)
	}
	for _, ext := range []string{".qcow2", ".agent-token", ".log"} {
		if err := os.WriteFile(filepath.Join(dir, name+ext), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.MarkDiskReady(name); err != nil {
		t.Fatal(err)
	}
	if d.IsRunning(name) {
		t.Fatal("IsRunning = true for non-qemu reused PID")
	}
	for _, ext := range []string{".json", ".agent-token", ".log"} {
		if _, err := os.Stat(filepath.Join(dir, name+ext)); !os.IsNotExist(err) {
			t.Fatalf("%s should be removed, err=%v", name+ext, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, name+".qcow2")); err != nil {
		t.Fatalf(".qcow2 should be kept for reuse, err=%v", err)
	}
}

func TestDaemonCleanupRuntimeFilesKeepsDisk(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(dir)
	name := "gone"
	state := &VMState{Name: name, PID: 192938293, StartedAt: time.Now()}
	if err := d.saveState(state); err != nil {
		t.Fatalf("saveState: %v", err)
	}
	for _, ext := range []string{".qcow2", ".agent-token", ".log"} {
		if err := os.WriteFile(filepath.Join(dir, name+ext), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.MarkDiskReady(name); err != nil {
		t.Fatal(err)
	}
	d.cleanupRuntimeFiles(name)
	for _, ext := range []string{".agent-token", ".log"} {
		if _, err := os.Stat(filepath.Join(dir, name+ext)); !os.IsNotExist(err) {
			t.Fatalf("%s should be removed, err=%v", name+ext, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, name+".qcow2")); err != nil {
		t.Fatalf(".qcow2 should be kept for reuse, err=%v", err)
	}
}

func TestDaemonCleanupRemovesUnfinishedDisk(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(dir)
	name := "unfinished"
	state := &VMState{Name: name, PID: 192938293, StartedAt: time.Now()}
	if err := d.saveState(state); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(dir, name+".qcow2")
	if err := os.WriteFile(disk, []byte("partial image copy"), 0600); err != nil {
		t.Fatal(err)
	}
	if d.DiskReady(name) {
		t.Fatal("fresh disk must not be ready before a successful container start")
	}

	d.cleanupRuntimeFiles(name)
	if _, err := os.Stat(disk); !os.IsNotExist(err) {
		t.Fatalf("unfinished disk should be removed, err=%v", err)
	}
}

func TestDaemonMarkDiskReadyRoundTrip(t *testing.T) {
	d := NewDaemon(t.TempDir())
	name := "ready-vm"
	if d.DiskReady(name) {
		t.Fatal("DiskReady true before mark")
	}
	if err := d.MarkDiskReady(name); err != nil {
		t.Fatalf("MarkDiskReady: %v", err)
	}
	if !d.DiskReady(name) {
		t.Fatal("DiskReady false after mark")
	}
	d.ClearDiskReady(name)
	if d.DiskReady(name) {
		t.Fatal("DiskReady still true after clear")
	}
}

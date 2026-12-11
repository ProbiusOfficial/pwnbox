package vm

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDaemonRejectsUnsafeVMNames(t *testing.T) {
	d := NewDaemon(t.TempDir())

	tests := []string{
		"",
		".",
		"..",
		"../escape",
		"nested/name",
		`nested\name`,
	}

	for _, name := range tests {
		t.Run(name, func(t *testing.T) {
			if err := validateVMName(name); err == nil {
				t.Fatalf("validateVMName(%q) succeeded", name)
			}
			if _, err := d.GetState(name); err == nil {
				t.Fatalf("GetState(%q) succeeded", name)
			}
			err := d.saveState(&VMState{Name: name, PID: 123, StartedAt: time.Now()})
			if err == nil {
				t.Fatalf("saveState(%q) succeeded", name)
			}
		})
	}
}

func TestDaemonStatePathIsContained(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(dir)
	state := &VMState{Name: "safe-vm_1", PID: os.Getpid(), StartedAt: time.Now()}

	if err := d.saveState(state); err != nil {
		t.Fatalf("saveState: %v", err)
	}

	path := filepath.Join(dir, state.Name+".json")
	if err := os.WriteFile(path, []byte("{}"), 0644); err != nil {
		t.Fatalf("precreate state file: %v", err)
	}
	if err := d.saveState(state); err != nil {
		t.Fatalf("saveState existing file: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("state file was not written under state dir: %v", err)
	}
	if info, err := os.Stat(path); err != nil {
		t.Fatalf("stat state file: %v", err)
	} else if runtime.GOOS != "windows" {
		if got := info.Mode().Perm(); got != 0600 {
			t.Fatalf("state file mode = %o, want 0600", got)
		}
	}

	got, err := d.GetState(state.Name)
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if got.Name != state.Name {
		t.Fatalf("Name=%q want %q", got.Name, state.Name)
	}
}

func TestDaemonCleanupRuntimeFilesRefusesPathsOutsideStateDir(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(dir)
	outside := filepath.Join(t.TempDir(), "outside.log")
	if err := os.WriteFile(outside, []byte("keep"), 0644); err != nil {
		t.Fatalf("write outside log: %v", err)
	}

	state := &VMState{Name: "safe-vm", PID: os.Getpid(), LogFile: outside, StartedAt: time.Now()}
	if err := d.saveState(state); err != nil {
		t.Fatalf("saveState: %v", err)
	}

	d.cleanupRuntimeFiles(state.Name)
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside log should not be removed: %v", err)
	}
}

func TestValidateBootAssetRejectsArchitectureMismatch(t *testing.T) {
	kernelPath := filepath.Join(t.TempDir(), "vmlinuz-test-arm64")
	if err := os.WriteFile(kernelPath, []byte("kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateBootAsset(kernelPath, "amd64", "kernel"); err == nil || !strings.Contains(err.Error(), "another architecture") {
		t.Fatalf("architecture mismatch error = %v", err)
	}
	if err := validateBootAsset(kernelPath, "aarch64", "kernel"); err != nil {
		t.Fatalf("architecture alias should match: %v", err)
	}
}

func TestDaemonStartRejectsUnknownArchitectureBeforeQEMU(t *testing.T) {
	d := NewDaemon(t.TempDir())
	_, _, err := d.Start("test-vm", filepath.Join(t.TempDir(), "missing-kernel"), "", "mips", 512, 1, 19090, "", 0)
	if err == nil || !strings.Contains(err.Error(), "unsupported architecture") {
		t.Fatalf("Start(mips) error = %v", err)
	}
}

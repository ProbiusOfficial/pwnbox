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
		".hidden",
		"-leading",
		"_leading",
		"../escape",
		"nested/name",
		`nested\name`,
		"with space",
		"semi;colon",
		"dollar$(id)",
		"back`id`",
		"hash#comment",
		"single'quote",
		`double"quote`,
		"percent%PATH%",
		"amp&ersand",
		"管道|name",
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

func TestValidateVMNameAcceptsSafeTokens(t *testing.T) {
	for _, name := range []string{"a", "A0", "0", "safe-vm_1", "vm.example", "DEFAULT-amd64"} {
		if err := validateVMName(name); err != nil {
			t.Errorf("validateVMName(%q): %v", name, err)
		}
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

func TestOldWatcherDoesNotTeardownRestartedState(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(dir)
	name := "restart-race"
	oldState := &VMState{Name: name, PID: 4101, AgentToken: "old-token", StartedAt: time.Now()}
	if err := d.saveState(oldState); err != nil {
		t.Fatalf("save old state: %v", err)
	}

	oldCallback := OnVMTeardown
	defer func() { OnVMTeardown = oldCallback }()
	callbacks := 0
	OnVMTeardown = func(string, int) { callbacks++ }

	watcherDone := make(chan bool, 1)
	oldQEMUExited := make(chan struct{})
	unlock := d.lockVM(name) // 模拟 restart 持有该 VM 的生命周期锁。
	go func() {
		<-oldQEMUExited
		watcherDone <- d.teardownVM(oldState)
	}()
	close(oldQEMUExited)

	newState := &VMState{Name: name, PID: 4102, AgentToken: "new-token", StartedAt: time.Now()}
	if err := d.saveState(newState); err != nil {
		unlock()
		t.Fatalf("save new state: %v", err)
	}
	for _, ext := range []string{".agent-token", ".log", ".monitor.sock", ".restore.qcow2"} {
		if err := os.WriteFile(filepath.Join(dir, name+ext), []byte("new"), 0o600); err != nil {
			unlock()
			t.Fatal(err)
		}
	}
	unlock()

	select {
	case removed := <-watcherDone:
		if removed {
			t.Fatal("old watcher removed the restarted VM")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("old watcher did not finish")
	}
	got, err := d.GetState(name)
	if err != nil {
		t.Fatalf("new state was removed: %v", err)
	}
	if got.PID != newState.PID || got.AgentToken != newState.AgentToken {
		t.Fatalf("state identity = PID %d token %q, want PID %d token %q", got.PID, got.AgentToken, newState.PID, newState.AgentToken)
	}
	for _, ext := range []string{".agent-token", ".log", ".monitor.sock", ".restore.qcow2"} {
		if _, err := os.Stat(filepath.Join(dir, name+ext)); err != nil {
			t.Fatalf("new runtime file %s was removed: %v", ext, err)
		}
	}
	if callbacks != 0 {
		t.Fatalf("teardown callbacks = %d, want 0", callbacks)
	}
}

func TestTeardownVMRequiresPIDAndTokenIdentity(t *testing.T) {
	d := NewDaemon(t.TempDir())
	expected := &VMState{Name: "identity", PID: 5101, AgentToken: "token-a", StartedAt: time.Now()}
	for _, current := range []*VMState{
		{Name: expected.Name, PID: expected.PID, AgentToken: "token-b", StartedAt: time.Now()},
		{Name: expected.Name, PID: expected.PID + 1, AgentToken: expected.AgentToken, StartedAt: time.Now()},
	} {
		if err := d.saveState(current); err != nil {
			t.Fatalf("save current state: %v", err)
		}
		if d.teardownVM(expected) {
			t.Fatalf("old identity %+v removed current state %+v", expected, current)
		}
		got, err := d.GetState(current.Name)
		if err != nil || got.PID != current.PID || got.AgentToken != current.AgentToken {
			t.Fatalf("current state changed: got %+v, err %v", got, err)
		}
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

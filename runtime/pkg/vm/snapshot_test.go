package vm

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	sysprocess "pwnbox/runtime/pkg/sys/process"
	"pwnbox/runtime/pkg/vm/qemusetup"
)

func TestExecURICommandUnixQuotesShellMetacharacters(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"/bin/sh", "-c", "echo hello"}, `/bin/sh -c 'echo hello'`},
		{[]string{`/a path/runtime`, `__snapshot-pipe-out`, `/tmp/state file.zst`},
			`'/a path/runtime' __snapshot-pipe-out '/tmp/state file.zst'`},
		{[]string{`/a/b'c`, `arg`}, `'/a/b'"'"'c' arg`},
	}
	for _, c := range cases {
		if got := execURICommandForOS("linux", c.args...); got != c.want {
			t.Fatalf("execURICommandForOS(%v) = %q, want %q", c.args, got, c.want)
		}
	}
}

func TestExecURICommandUnixShellRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	marker := t.TempDir() + "/injected"
	for _, arg := range []string{
		"semicolon; touch " + marker,
		"$(touch " + marker + ")",
		"`touch " + marker + "`",
		"# comment",
		"with spaces",
		"single'quote",
		`double"quote`,
	} {
		command := execURICommandForOS("linux", "printf", "%s", arg)
		out, err := exec.Command("/bin/sh", "-c", command).CombinedOutput()
		if err != nil {
			t.Fatalf("shell command %q: %v: %s", command, err, out)
		}
		if string(out) != arg {
			t.Fatalf("shell round trip = %q, want %q (command %q)", out, arg, command)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("shell metacharacters executed command; marker exists for %q", arg)
		}
	}
}

func TestExecURICommandWindowsEscapesCmdAndArgv(t *testing.T) {
	got := execURICommandForOS("windows",
		`C:\Program Files\runtime.exe`,
		`__snapshot-pipe-out`,
		`C:\Users\a b\state.zst`,
		`a;b&whoami`,
		"%PATH%!x^",
		"`tick` #hash $(sub)",
		`a"b`,
	)
	want := "C:\\Program^ Files\\runtime.exe " +
		`^"__snapshot-pipe-out^" ` +
		`^"C:\Users\a^ b\state.zst^" ` +
		`^"a^;b^&whoami^" ` +
		`^"^%PATH^%^!x^^^" ` +
		"^\"^`tick^`^ #hash^ $^(sub^)^\" " +
		`^"a\^"b^"`
	if got != want {
		t.Fatalf("windows command:\n got: %s\nwant: %s", got, want)
	}
}

type fakeSnapshotQMP struct {
	commands      []string
	executeErrors map[string]error
	migrateErr    error
}

func (f *fakeSnapshotQMP) execute(cmd string, _ map[string]any) (map[string]any, error) {
	f.commands = append(f.commands, cmd)
	if err := f.executeErrors[cmd]; err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (f *fakeSnapshotQMP) waitForMigrate(time.Duration) error {
	return f.migrateErr
}

func TestMigrateSnapshotStateResumesAfterStopOnEveryFailure(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name      string
		qmp       *fakeSnapshotQMP
		waitErr   error
		wantError string
		wantCmds  string
	}{
		{
			name:      "migrate command",
			qmp:       &fakeSnapshotQMP{executeErrors: map[string]error{"migrate": boom}},
			wantError: "qmp migrate",
			wantCmds:  "stop,migrate-set-capabilities,migrate,cont",
		},
		{
			name:      "migration wait",
			qmp:       &fakeSnapshotQMP{migrateErr: boom},
			wantError: "migrate wait",
			wantCmds:  "stop,migrate-set-capabilities,migrate,cont",
		},
		{
			name:      "quit command",
			qmp:       &fakeSnapshotQMP{executeErrors: map[string]error{"quit": boom}},
			wantError: "qmp quit",
			wantCmds:  "stop,migrate-set-capabilities,migrate,quit,cont",
		},
		{
			name:      "process exit",
			qmp:       &fakeSnapshotQMP{},
			waitErr:   boom,
			wantError: "wait for QEMU exit",
			wantCmds:  "stop,migrate-set-capabilities,migrate,quit,cont",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := migrateSnapshotState(tt.qmp, "exec:test", func() error { return tt.waitErr })
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("error = %v, want substring %q", err, tt.wantError)
			}
			if got := strings.Join(tt.qmp.commands, ","); got != tt.wantCmds {
				t.Fatalf("commands = %q, want %q", got, tt.wantCmds)
			}
		})
	}
}

func TestMigrateSnapshotStateDoesNotResumeWhenStopFails(t *testing.T) {
	qmp := &fakeSnapshotQMP{executeErrors: map[string]error{"stop": errors.New("stop failed")}}
	err := migrateSnapshotState(qmp, "exec:test", func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "qmp stop") {
		t.Fatalf("error = %v", err)
	}
	if got := strings.Join(qmp.commands, ","); got != "stop" {
		t.Fatalf("commands = %q, want stop", got)
	}
}

func TestMigrateSnapshotStateWaitsForExitBeforeSucceeding(t *testing.T) {
	qmp := &fakeSnapshotQMP{}
	waited := false
	if err := migrateSnapshotState(qmp, "exec:test", func() error {
		waited = true
		return nil
	}); err != nil {
		t.Fatalf("migrateSnapshotState: %v", err)
	}
	if !waited {
		t.Fatal("process exit was not checked")
	}
	if got, want := strings.Join(qmp.commands, ","), "stop,migrate-set-capabilities,migrate,quit"; got != want {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestMigrateSnapshotStateReportsContinueFailure(t *testing.T) {
	qmp := &fakeSnapshotQMP{executeErrors: map[string]error{
		"migrate": errors.New("migrate failed"),
		"cont":    errors.New("cont failed"),
	}}
	err := migrateSnapshotState(qmp, "exec:test", func() error { return nil })
	for _, want := range []string{"qmp migrate", "qmp cont", "cont failed"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want substring %q", err, want)
		}
	}
}

func TestWaitForExitTimesOutWhileProcessIsAlive(t *testing.T) {
	start := time.Now()
	err := waitForExit(25*time.Millisecond, time.Millisecond, func() bool { return true })
	if err == nil {
		t.Fatal("waitForExit succeeded while process was alive")
	}
	if time.Since(start) < 20*time.Millisecond {
		t.Fatalf("waitForExit returned too early: %v", time.Since(start))
	}
}

func TestInsertIncomingArg(t *testing.T) {
	args := []string{"-nographic", "-accel", "tcg", "-m", "1024", "-kernel", "vmlinuz"}
	got := insertIncomingArg(args, "exec:/helper in")
	want := []string{"-nographic", "-accel", "tcg", "-incoming", "exec:/helper in", "-m", "1024", "-kernel", "vmlinuz"}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSnapshotManifestMatches(t *testing.T) {
	m := &SnapshotManifest{
		Kernel:           "/kernels/vmlinuz",
		Initrd:           "/initramfs.img",
		Arch:             "amd64",
		Memory:           1024,
		CPUs:             2,
		HostRegistryPort: 19091,
		QEMUAccel:        "tcg",
	}
	if !snapshotManifestMatches(m, "/kernels/vmlinuz", "/initramfs.img", "amd64", 1024, 2, 19091, "tcg") {
		t.Fatal("expected matching manifest to match")
	}
	cases := []struct {
		kernel, initrd, arch string
		memory               int64
		cpus                 int
		hostRegistryPort     int
		accel                string
	}{
		{"/kernels/other", "/initramfs.img", "amd64", 1024, 2, 19091, "tcg"},
		{"/kernels/vmlinuz", "/other.img", "amd64", 1024, 2, 19091, "tcg"},
		{"/kernels/vmlinuz", "/initramfs.img", "arm64", 1024, 2, 19091, "tcg"},
		{"/kernels/vmlinuz", "/initramfs.img", "amd64", 2048, 2, 19091, "tcg"},
		{"/kernels/vmlinuz", "/initramfs.img", "amd64", 1024, 4, 19091, "tcg"},
		{"/kernels/vmlinuz", "/initramfs.img", "amd64", 1024, 2, 19092, "tcg"},
		{"/kernels/vmlinuz", "/initramfs.img", "amd64", 1024, 2, 19091, "hvf"},
	}
	for _, c := range cases {
		if snapshotManifestMatches(m, c.kernel, c.initrd, c.arch, c.memory, c.cpus, c.hostRegistryPort, c.accel) {
			t.Fatalf("expected mismatch for %+v", c)
		}
	}
}

func TestAllocateMonitorAddr(t *testing.T) {
	d := NewDaemon(t.TempDir())
	addr, err := d.allocateMonitorAddr("test-vm")
	if err != nil {
		t.Fatalf("allocateMonitorAddr: %v", err)
	}
	if runtime.GOOS == "windows" {
		if !strings.HasPrefix(addr, "tcp:127.0.0.1:") {
			t.Fatalf("windows monitor addr = %q, want tcp:127.0.0.1:*", addr)
		}
	} else {
		if !strings.HasPrefix(addr, "unix:") {
			t.Fatalf("unix monitor addr = %q, want unix:*", addr)
		}
		p := strings.TrimPrefix(addr, "unix:")
		if !strings.HasPrefix(p, d.stateDir) {
			t.Fatalf("monitor socket %q not under state dir", p)
		}
	}
}

func TestBuildQEMUBootArgsContainsDiskAndMonitor(t *testing.T) {
	args := buildQEMUBootArgs("tcg", "amd64", 1024, 2, 19090, 0, "/kernel", "/initrd", "/token", "/disk.qcow2", "unix:/monitor.sock")
	joined := strings.Join(args, " ")
	for _, want := range []string{"-kernel /kernel", "-initrd /initrd", "-fw_cfg name=opt/gamebox/agent_token,file=/token", "file=/disk.qcow2", "-qmp unix:/monitor.sock"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args missing %q: %s", want, joined)
		}
	}
}

func TestBuildIncomingURIUsesHelper(t *testing.T) {
	uri := buildIncomingURI("/helper", "/state.zst")
	want := "exec:/helper __snapshot-pipe-in /state.zst"
	if runtime.GOOS == "windows" {
		want = `exec:/helper ^"__snapshot-pipe-in^" ^"/state.zst^"`
	}
	if uri != want {
		t.Fatalf("buildIncomingURI = %q, want %q", uri, want)
	}
}

func TestShouldRestoreSnapshotDetectsMissingState(t *testing.T) {
	d := NewDaemon(t.TempDir())
	name := "test-vm"
	m := &SnapshotManifest{
		Name:             name,
		Kernel:           "/kernel",
		Initrd:           "/initrd",
		Arch:             "amd64",
		Memory:           1024,
		CPUs:             2,
		HostRegistryPort: 19091,
		QEMUAccel:        "tcg",
	}
	if err := d.writeSnapshotManifest(name, m); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	// 状态文件缺失时应返回 false 并清理清单。
	if _, ok := d.shouldRestoreSnapshot(name, "/kernel", "/initrd", "amd64", 1024, 2, 19091, "tcg"); ok {
		t.Fatal("expected no restore without state file")
	}
	if _, err := d.loadSnapshotManifest(name); err == nil {
		t.Fatal("expected manifest to be removed after invalidation")
	}
}

func TestRestoreSnapshotDiskCreatesOverlay(t *testing.T) {
	qemuImg, err := qemusetup.ResolveQEMUImgPath()
	if err != nil {
		t.Skipf("qemu-img not available: %v", err)
	}
	d := NewDaemon(t.TempDir())
	name := "test-vm"
	snapDisk, _ := d.containedPath(name, snapshotDiskExt)
	cmd := exec.Command(qemuImg, "create", "-f", "qcow2", snapDisk, "1G")
	cmd.SysProcAttr = sysprocess.DaemonAttr()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create snap disk: %s: %v", out, err)
	}

	restoreDisk, err := d.restoreSnapshotDisk(name, "1G")
	if err != nil {
		t.Fatalf("restoreSnapshotDisk: %v", err)
	}
	if restoreDisk == "" {
		t.Fatal("restore disk path empty")
	}
	info, err := os.Stat(restoreDisk)
	if err != nil {
		t.Fatalf("restore disk not created: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("restore disk is empty")
	}
}

func TestSnapshotHelperPathOverride(t *testing.T) {
	old := snapshotHelperPath
	defer func() { snapshotHelperPath = old }()
	snapshotHelperPath = func() (string, error) { return "/fake/helper", nil }

	uri := buildIncomingURI("/fake/helper", "/state.zst")
	if !strings.Contains(uri, "/fake/helper") {
		t.Fatalf("incoming uri missing helper: %q", uri)
	}
}

func TestSnapshotGenerationManifestNeverMixesArtifacts(t *testing.T) {
	d := NewDaemon(t.TempDir())
	name := "generation-test"
	oldGeneration := strings.Repeat("a", 64)
	newGeneration := strings.Repeat("b", 64)
	oldState, oldDisk, err := d.snapshotGenerationPaths(name, oldGeneration, true)
	if err != nil {
		t.Fatal(err)
	}
	newState, newDisk, err := d.snapshotGenerationPaths(name, newGeneration, true)
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{
		oldState: "old-ram",
		oldDisk:  "old-disk",
		newState: "new-ram",
		newDisk:  "new-disk",
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldManifest := &SnapshotManifest{
		Name: name, Generation: oldGeneration, SnapshotState: oldState, SnapshotDisk: oldDisk,
	}
	if err := d.writeSnapshotManifest(name, oldManifest); err != nil {
		t.Fatal(err)
	}

	// 新一代 artifacts 已完整落盘，但 manifest 尚未提交；恢复仍必须只引用旧一代。
	loaded, err := d.loadSnapshotManifest(name)
	if err != nil {
		t.Fatal(err)
	}
	gotState, gotDisk, err := d.snapshotArtifactPaths(name, loaded)
	if err != nil {
		t.Fatal(err)
	}
	if gotState != oldState || gotDisk != oldDisk {
		t.Fatalf("artifacts before commit = (%q, %q), want old pair", gotState, gotDisk)
	}

	newManifest := &SnapshotManifest{
		Name: name, Generation: newGeneration, SnapshotState: newState, SnapshotDisk: newDisk,
	}
	if err := d.writeSnapshotManifest(name, newManifest); err != nil {
		t.Fatal(err)
	}
	loaded, err = d.loadSnapshotManifest(name)
	if err != nil {
		t.Fatal(err)
	}
	gotState, gotDisk, err = d.snapshotArtifactPaths(name, loaded)
	if err != nil {
		t.Fatal(err)
	}
	if gotState != newState || gotDisk != newDisk {
		t.Fatalf("artifacts after commit = (%q, %q), want new pair", gotState, gotDisk)
	}
}

func TestSnapshotManifestRenameFailurePreservesPreviousGeneration(t *testing.T) {
	d := NewDaemon(t.TempDir())
	name := "manifest-atomic"
	oldGeneration := strings.Repeat("c", 64)
	oldState, oldDisk, err := d.snapshotGenerationPaths(name, oldGeneration, true)
	if err != nil {
		t.Fatal(err)
	}
	oldManifest := &SnapshotManifest{
		Name: name, Generation: oldGeneration, SnapshotState: oldState, SnapshotDisk: oldDisk,
	}
	if err := d.writeSnapshotManifest(name, oldManifest); err != nil {
		t.Fatal(err)
	}

	originalRename := snapshotManifestRename
	snapshotManifestRename = func(string, string) error { return errors.New("rename failed") }
	t.Cleanup(func() { snapshotManifestRename = originalRename })
	newGeneration := strings.Repeat("d", 64)
	newState, newDisk, err := d.snapshotGenerationPaths(name, newGeneration, true)
	if err != nil {
		t.Fatal(err)
	}
	err = d.writeSnapshotManifest(name, &SnapshotManifest{
		Name: name, Generation: newGeneration, SnapshotState: newState, SnapshotDisk: newDisk,
	})
	if err == nil || !strings.Contains(err.Error(), "rename failed") {
		t.Fatalf("writeSnapshotManifest error = %v", err)
	}
	loaded, err := d.loadSnapshotManifest(name)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Generation != oldGeneration {
		t.Fatalf("manifest generation = %q, want previous %q", loaded.Generation, oldGeneration)
	}
}

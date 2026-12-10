package vm

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	sysprocess "pwnbox/runtime/pkg/sys/process"
	"pwnbox/runtime/pkg/vm/qemusetup"
)

func TestExecURICommandQuotesArgs(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"/bin/sh", "-c", "echo hello"}, `/bin/sh -c "echo hello"`},
		{[]string{`C:\Program Files\runtime.exe`, `__snapshot-pipe-out`, `C:\Users\a b\state.zst`},
			`"C:\\Program Files\\runtime.exe" __snapshot-pipe-out "C:\\Users\\a b\\state.zst"`},
		{[]string{`/a/b"c`, `arg`}, `"/a/b\"c" arg`},
	}
	for _, c := range cases {
		got := execURICommand(c.args...)
		if got != c.want {
			t.Fatalf("execURICommand(%v) = %q, want %q", c.args, got, c.want)
		}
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

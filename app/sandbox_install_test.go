package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 只有会覆盖 runtime 主程序或 qemu 目录的组件才需要先停沙箱；
// 换镜像、换内核这类不该把用户正在用的虚拟机一起停掉。
func TestComponentTouchesSandboxBinaries(t *testing.T) {
	cases := []struct {
		name string
		comp ManifestComponent
		want bool
	}{
		{
			name: "runtime 落安装目录",
			comp: ManifestComponent{ID: "runtime", Target: "install", Kind: "zip",
				Files: []ManifestFile{{Path: "runtime_windows_amd64.exe"}}},
			want: true,
		},
		{
			name: "qemu 落数据目录",
			comp: ManifestComponent{ID: "qemu", Target: "data", Kind: "zip",
				Files: []ManifestFile{{Path: "qemu/bin/SDL2.dll"}}},
			want: true,
		},
		{
			name: "qemu 反斜杠路径",
			comp: ManifestComponent{ID: "qemu", Target: "data", Kind: "zip",
				Files: []ManifestFile{{Path: `qemu\bin\SDL2.dll`}}},
			want: true,
		},
		{
			name: "qemu 大写路径",
			comp: ManifestComponent{ID: "qemu", Target: "data", Kind: "zip",
				Files: []ManifestFile{{Path: "QEMU/Bin/SDL2.dll"}}},
			want: true,
		},
		{
			name: "kernel 不该触发停机",
			comp: ManifestComponent{ID: "kernel", Target: "data", Kind: "zip",
				Files: []ManifestFile{
					{Path: "kernels/vmlinuz-6.12-lts-amd64"},
					{Path: "initramfs/initramfs-6.12-lts-amd64.img"},
				}},
			want: false,
		},
		{
			name: "image 不该触发停机",
			comp: ManifestComponent{ID: "image", Target: "data/incoming", Kind: "file",
				Files: []ManifestFile{{Path: "pwnbox-pwn-ubuntu24.oci.tar"}}},
			want: false,
		},
		{
			name: "qemu 前缀出现在文件名里不算",
			comp: ManifestComponent{ID: "kernel", Target: "data", Kind: "zip",
				Files: []ManifestFile{{Path: "kernels/qemu-tools.txt"}}},
			want: false,
		},
		{
			name: "./qemu 规范化后算",
			comp: ManifestComponent{ID: "plugin", Target: "data", Kind: "zip",
				Files: []ManifestFile{{Path: "./qemu/bin/plugin.dll"}}},
			want: true,
		},
		{
			name: "foo 上级目录后落入 qemu 根",
			comp: ManifestComponent{ID: "plugin", Target: "data", Kind: "zip",
				Files: []ManifestFile{{Path: "foo/../qemu/bin/plugin.dll"}}},
			want: true,
		},
		{
			name: "普通 install 插件不触发",
			comp: ManifestComponent{ID: "plugin", Target: "install", Kind: "zip",
				Files: []ManifestFile{{Path: "plugins/plugin.bin"}}},
			want: false,
		},
		{
			name: "runtime 实际文件才算",
			comp: ManifestComponent{ID: "plugin", Target: "install", Kind: "zip",
				Files: []ManifestFile{{Path: "runtime_windows_amd64.exe"}}},
			want: true,
		},
		{
			name: "嵌套 runtime 文件名不是根 runtime",
			comp: ManifestComponent{ID: "plugin", Target: "install", Kind: "zip",
				Files: []ManifestFile{{Path: "plugins/runtime_windows_amd64.exe"}}},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := componentTouchesSandboxBinaries(&tc.comp); got != tc.want {
				t.Fatalf("componentTouchesSandboxBinaries(%s) = %v, want %v", tc.comp.ID, got, tc.want)
			}
		})
	}
	if componentTouchesSandboxBinaries(nil) {
		t.Fatal("nil component must not trigger sandbox stop")
	}
}

func preserveSandboxInstallHooks(t *testing.T) {
	t.Helper()
	oldRunning := sandboxRunningForInstall
	oldRelease := releaseSandboxForInstall
	oldStop := stopDaemonForInstall
	oldForce := forceStopForInstall
	oldWait := waitGoneForInstall
	oldEnsure := ensureDaemonAfterInstall
	oldEnsureAt := ensureDaemonAtAfterInstall
	sandboxHeld.Store(false)
	t.Cleanup(func() {
		sandboxRunningForInstall = oldRunning
		releaseSandboxForInstall = oldRelease
		stopDaemonForInstall = oldStop
		forceStopForInstall = oldForce
		waitGoneForInstall = oldWait
		ensureDaemonAfterInstall = oldEnsure
		ensureDaemonAtAfterInstall = oldEnsureAt
		sandboxHeld.Store(false)
	})
}

func TestSuspendSandboxTrueErrorAlwaysClearsHold(t *testing.T) {
	preserveSandboxInstallHooks(t)
	sandboxRunningForInstall = func() bool { return true }
	releaseSandboxForInstall = func(*App) {}
	stopDaemonForInstall = func() error { return errors.New("stop failed") }
	waitGoneForInstall = func(time.Duration) bool { return false }
	forceStopForInstall = func() error { return errors.New("force failed") }
	resumed := 0
	ensureDaemonAfterInstall = func(*App) error {
		resumed++
		return nil
	}

	held, err := NewApp().suspendSandbox("test")
	if !held || err == nil {
		t.Fatalf("suspendSandbox = (%v, %v), want true+error", held, err)
	}
	if sandboxHeld.Load() {
		t.Fatal("true+error 后 sandboxHeld 泄漏")
	}
	if resumed != 1 {
		t.Fatalf("错误路径恢复次数 = %d, want 1", resumed)
	}
}

func TestSuspendSandboxPanicAlwaysClearsHold(t *testing.T) {
	preserveSandboxInstallHooks(t)
	sandboxRunningForInstall = func() bool { return true }
	releaseSandboxForInstall = func(*App) { panic("stop panic") }
	ensureDaemonAfterInstall = func(*App) error { return nil }

	func() {
		defer func() { _ = recover() }()
		_, _ = NewApp().suspendSandbox("test")
	}()
	if sandboxHeld.Load() {
		t.Fatal("panic 后 sandboxHeld 泄漏")
	}
}

func TestLifecycleRestoreFailureIsReturned(t *testing.T) {
	preserveSandboxInstallHooks(t)
	sandboxRunningForInstall = func() bool { return true }
	releaseSandboxForInstall = func(*App) {}
	stopDaemonForInstall = func() error { return nil }
	waitGoneForInstall = func(time.Duration) bool { return true }
	ensureDaemonAfterInstall = func(*App) error { return errors.New("resume failed") }

	err := NewApp().withSandboxLifecycle("test", true, func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "resume failed") {
		t.Fatalf("恢复失败必须返回，实际 err=%v", err)
	}
	if sandboxHeld.Load() {
		t.Fatal("恢复失败后 sandboxHeld 应清理")
	}
}

func TestLifecycleControlSeparatesTargetAndSourceHome(t *testing.T) {
	preserveSandboxInstallHooks(t)
	sourceHome := t.TempDir()
	targetHome := t.TempDir()
	sourceAddr := "127.0.0.1:19735"
	targetAddr := "127.0.0.1:19736"
	sandboxRunningForInstall = func() bool { return true }
	releaseSandboxForInstall = func(*App) {}
	stopDaemonForInstall = func() error { return nil }
	waitGoneForInstall = func(time.Duration) bool { return true }
	var recovered []string
	ensureDaemonAtAfterInstall = func(_ *App, home, _ string) error {
		recovered = append(recovered, home)
		return nil
	}

	if err := NewApp().withSandboxLifecycleControl("install", true, sourceHome, sourceAddr, func(control *sandboxLifecycleControl) error {
		control.recoveryHome = targetHome
		control.recoveryAddr = targetAddr
		control.resume = false
		return nil
	}); err != nil {
		t.Fatalf("target lifecycle success: %v", err)
	}
	if len(recovered) != 0 {
		t.Fatalf("target 已就绪成功路径不应恢复 source，实际 %v", recovered)
	}

	if err := NewApp().withSandboxLifecycleControl("install", true, sourceHome, sourceAddr, func(_ *sandboxLifecycleControl) error {
		return errors.New("target image failed")
	}); err == nil {
		t.Fatal("失败回调应返回错误")
	}
	if len(recovered) != 1 || recovered[0] != sourceHome {
		t.Fatalf("target 失败应恢复 source home，实际 %v", recovered)
	}
}

func TestLifecycleMutexReleasedAfterPanic(t *testing.T) {
	func() {
		defer func() { _ = recover() }()
		_ = NewApp().withSandboxLifecycle("test", false, func() error {
			panic("test panic")
		})
	}()
	called := false
	if err := NewApp().withSandboxLifecycle("test", false, func() error {
		called = true
		return nil
	}); err != nil || !called {
		t.Fatalf("panic 后生命周期锁未释放: called=%v err=%v", called, err)
	}
}

// 离线整包只在暂存区里确实带了 runtime / qemu 时才需要停沙箱。
func TestPathTransactionRollbackRestoresOldTree(t *testing.T) {
	root := t.TempDir()
	destination := filepath.Join(root, "qemu")
	if err := os.MkdirAll(destination, 0o755); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(destination, "bin", "qemu-system-x86_64")
	if err := os.MkdirAll(filepath.Dir(oldFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldFile, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	tx := &pathTransaction{}
	if err := tx.backupPath(destination); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(destination, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "bin", "qemu-system-x86_64"), []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := tx.rollback(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(oldFile)
	if err != nil || string(got) != "old" {
		t.Fatalf("rollback 后旧文件 = %q, err=%v", got, err)
	}
}

func TestBundleTouchesSandboxBinaries(t *testing.T) {
	if bundleTouchesSandboxBinaries("") {
		t.Fatal("空路径不该触发停机")
	}

	empty := t.TempDir()
	if bundleTouchesSandboxBinaries(empty) {
		t.Fatal("空暂存区不该触发停机")
	}

	withQEMU := t.TempDir()
	if err := os.MkdirAll(filepath.Join(withQEMU, "qemu", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !bundleTouchesSandboxBinaries(withQEMU) {
		t.Fatal("包含 qemu 的整包必须先停沙箱")
	}

	withRuntime := t.TempDir()
	if err := os.WriteFile(filepath.Join(withRuntime, runtimeFileName()), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !bundleTouchesSandboxBinaries(withRuntime) {
		t.Fatal("包含 runtime 的整包必须先停沙箱")
	}

	withKernel := t.TempDir()
	if err := os.MkdirAll(filepath.Join(withKernel, "kernels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bundleTouchesSandboxBinaries(withKernel) {
		t.Fatal("只有内核的整包不该触发停机")
	}
}

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"
)

func TestPlatformBinaryNames(t *testing.T) {
	if goruntime.GOOS == "windows" {
		if got := appBinaryName(); got != "pwnbox.exe" {
			t.Fatalf("appBinaryName() = %q, want pwnbox.exe", got)
		}
		if got := runtimeBinaryName(); !strings.HasPrefix(got, "runtime_windows_") || !strings.HasSuffix(got, ".exe") {
			t.Fatalf("unexpected runtimeBinaryName() = %q", got)
		}
		if got := qemuBinaryName(); !strings.HasSuffix(got, ".exe") {
			t.Fatalf("unexpected qemuBinaryName() = %q", got)
		}
		return
	}

	if got := appBinaryName(); got != "pwnbox" {
		t.Fatalf("appBinaryName() = %q, want pwnbox", got)
	}
	wantRT := "runtime_" + goruntime.GOOS + "_" + goruntime.GOARCH
	if got := runtimeBinaryName(); got != wantRT {
		t.Fatalf("runtimeBinaryName() = %q, want %q", got, wantRT)
	}
	wantQEMU := "qemu-system-x86_64"
	if goruntime.GOARCH == "arm64" {
		wantQEMU = "qemu-system-aarch64"
	}
	if got := qemuBinaryName(); got != wantQEMU {
		t.Fatalf("qemuBinaryName() = %q, want %q", got, wantQEMU)
	}
}

func TestQemuSearchDirsExcludesEmptyAndIncludesSystem(t *testing.T) {
	dirs := qemuSearchDirs("")
	for _, d := range dirs {
		if d == "qemu" || d == "." {
			t.Fatalf("qemuSearchDirs 不应包含裸相对路径 %q: %v", d, dirs)
		}
	}
	if goruntime.GOOS == "linux" {
		found := false
		for _, d := range dirs {
			if d == "/usr/bin" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Linux 下 qemuSearchDirs 应包含 /usr/bin，实际: %v", dirs)
		}
	}
}

func TestDiskSpaceOnTempDir(t *testing.T) {
	dir := t.TempDir()
	free, total := diskSpace(dir)
	if total <= 0 || free <= 0 || free > total {
		t.Fatalf("diskSpace(%q) = (%d, %d)，期望正值且 free <= total", dir, free, total)
	}
	// 尚不存在的子目录应上溯到已存在的父目录
	nested := filepath.Join(dir, "not", "created", "yet")
	nFree, nTotal := diskSpace(nested)
	if nTotal <= 0 || nFree <= 0 || nFree > nTotal {
		t.Fatalf("diskSpace(%q) = (%d, %d)，上溯父目录失败", nested, nFree, nTotal)
	}
}

func TestSamePathPlatformSemantics(t *testing.T) {
	base := t.TempDir()
	if !samePath(filepath.Join(base, "a", "..", "b"), filepath.Join(base, "b")) {
		t.Fatal("等价路径应当判为相同")
	}
	upper := filepath.Join(base, "FooBar")
	lower := filepath.Join(base, "foobar")
	got := samePath(upper, lower)
	if goruntime.GOOS == "windows" && !got {
		t.Fatal("Windows 下忽略大小写的路径应当相等")
	}
	if goruntime.GOOS != "windows" && got {
		t.Fatal("Unix 下大小写不同的路径不应判为相等")
	}
}

func TestWaitPIDGoneReturnsForMissingPID(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Unix pid probe test")
	}
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start true: %v", err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait true: %v", err)
	}

	start := time.Now()
	waitPIDGone(uint32(pid), 2*time.Second)
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("已退出进程等待耗时过长: %v", elapsed)
	}
}

func TestCopyFileProgressPreservesExecMode(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("POSIX permission bits test")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "bin-src")
	dst := filepath.Join(dir, "bin-dst")
	if err := os.WriteFile(src, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var done int64
	if err := copyFileProgress(src, dst, "runtime", &done, func(string, int64) {}); err != nil {
		t.Fatalf("copyFileProgress: %v", err)
	}
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm()&0o111 == 0 {
		t.Fatalf("复制后丢了可执行权限: %v", st.Mode().Perm())
	}
}

func TestLocalFilesPresentUnixComponents(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Unix component detection test")
	}
	installRoot := t.TempDir()
	dataRoot := t.TempDir()
	restore := componentRoots
	componentRoots = func() (string, string) { return installRoot, dataRoot }
	defer func() { componentRoots = restore }()

	// runtime 通过 PWNBOX_RUNTIME 指向有效文件应判为就绪
	rtFile := filepath.Join(installRoot, runtimeBinaryName())
	if err := os.WriteFile(rtFile, []byte("rt"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_RUNTIME", rtFile)
	if ok, why := localFilesPresent(&ManifestComponent{ID: "runtime", Target: "install"}); !ok {
		t.Fatalf("runtime 应就绪: %s", why)
	}

	// qemu 探测本机系统目录或临时 PWNBOX_QEMU_DIR
	qemuDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(qemuDir, qemuBinaryName()), []byte("qemu"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_QEMU_DIR", qemuDir)
	if ok, why := localFilesPresent(&ManifestComponent{ID: "qemu", Target: "data"}); !ok {
		t.Fatalf("qemu 应就绪: %s", why)
	}

	// kernel 按 assetProblem 判断，不卡死 Windows 清单的文件字节数
	kernelComp := &ManifestComponent{ID: "kernel", Target: "data"}
	if ok, _ := localFilesPresent(kernelComp); ok {
		t.Fatal("空数据目录下 kernel 不应就绪")
	}
	mustWrite(t, filepath.Join(dataRoot, "kernels", "vmlinuz-6.12-lts-amd64"), "custom-kernel")
	mustWrite(t, filepath.Join(dataRoot, "initramfs", "initramfs-6.12-lts-amd64.img"), "custom-initrd")
	if ok, why := localFilesPresent(kernelComp); !ok {
		t.Fatalf("放入任意大小的 vmlinuz 与 initramfs 后 kernel 应就绪: %s", why)
	}
}

func TestFetchComponentRejectsWindowsAssetOnUnix(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Unix download guard test")
	}
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{
			{ID: "runtime", Version: "1.0.0", Asset: "pwnbox-runtime-1.0.0-win64.zip", Kind: "zip", Target: "install"},
			{ID: "qemu", Version: "8.2.0-r1", Asset: "pwnbox-qemu-8.2.0-r1-win64.zip", Kind: "zip", Target: "data"},
		},
	}
	setupImportEnv(t, manifest)
	t.Setenv("PWNBOX_OFFLINE", "")

	a := &App{}
	for _, id := range []string{"runtime", "qemu"} {
		if err := a.FetchComponent(id); err == nil || !strings.Contains(err.Error(), "Windows") {
			t.Fatalf("Unix 下 FetchComponent(%q) 应拦截 Windows 资产，实际 err=%v", id, err)
		}
	}
}

func TestCheckUpdateIgnoresWindowsExeOnUnix(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Unix update guard test")
	}
	m := ManifestV3{
		Schema: 3,
		App: ManifestApp{
			Version: "9.9.9", Asset: "pwnbox.exe",
			Size: 123, Sha256: "abc",
		},
	}
	srv := newReleaseServer(t, m, nil)
	defer srv.Close()
	t.Setenv("PWNBOX_UPDATE_URL", srv.URL+"/manifest.json")

	st := (&App{}).checkUpdateIn(t.TempDir())
	if st.HasUpdate {
		t.Fatalf("Unix 下遇到 pwnbox.exe 不应提示 HasUpdate=true: %+v", st)
	}
	if !strings.Contains(st.Note, "Windows") {
		t.Fatalf("应提示仅提供 Windows 主程序，实际 Note=%q", st.Note)
	}
}

func TestQemuExecutableDirInCrossPlatform(t *testing.T) {
	dir := t.TempDir()
	if got := qemuExecutableDirIn(dir); got != "" {
		t.Fatalf("空目录不应命中 QEMU: %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, qemuBinaryName()), []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := qemuExecutableDirIn(dir); got != dir {
		t.Fatalf("qemuExecutableDirIn(%q) = %q, want %q", dir, got, dir)
	}
}

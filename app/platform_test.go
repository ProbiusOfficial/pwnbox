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
		if got := appExeName(); got != "pwnbox.exe" {
			t.Fatalf("appExeName() = %q, want pwnbox.exe", got)
		}
		if got := runtimeFileName(); !strings.HasPrefix(got, "runtime_windows_") || !strings.HasSuffix(got, ".exe") {
			t.Fatalf("unexpected runtimeFileName() = %q", got)
		}
		if got := qemuBinaryName(); !strings.HasSuffix(got, ".exe") {
			t.Fatalf("unexpected qemuBinaryName() = %q", got)
		}
		return
	}

	if got := appExeName(); got != "pwnbox" {
		t.Fatalf("appExeName() = %q, want pwnbox", got)
	}
	wantRT := "runtime_" + goruntime.GOOS + "_" + goruntime.GOARCH
	if got := runtimeFileName(); got != wantRT {
		t.Fatalf("runtimeFileName() = %q, want %q", got, wantRT)
	}
	wantQEMU := "qemu-system-x86_64" + exeSuffix()
	if got := qemuBinaryName(); got != wantQEMU {
		t.Fatalf("qemuBinaryName() = %q, want %q", got, wantQEMU)
	}
}

func TestAppBundlePathFor(t *testing.T) {
	exe := filepath.FromSlash("/Applications/Pwnbox.app/Contents/MacOS/pwnbox")
	want := filepath.FromSlash("/Applications/Pwnbox.app")
	if got := appBundlePathFor("darwin", exe); got != want {
		t.Fatalf("appBundlePathFor(darwin) = %q, want %q", got, want)
	}
	if got := appBundlePathFor("linux", exe); got != "" {
		t.Fatalf("non-macOS bundle path = %q, want empty", got)
	}
}

func TestAppSupportDataDirFor(t *testing.T) {
	exe := filepath.FromSlash("/Applications/Pwnbox.app/Contents/MacOS/pwnbox")
	home := filepath.FromSlash("/Users/tester")
	got, ok := appSupportDataDirFor("darwin", exe, home)
	want := filepath.Join(home, "Library", "Application Support", "pwnbox", "data")
	if !ok || got != want {
		t.Fatalf("appSupportDataDirFor() = (%q, %v), want (%q, true)", got, ok, want)
	}
	if got, ok := appSupportDataDirFor("darwin", filepath.FromSlash("/tmp/pwnbox"), home); ok || got != "" {
		t.Fatalf("bare executable should not use app support: (%q, %v)", got, ok)
	}
}

func TestRuntimePathRejectsMissingEnvironmentOverride(t *testing.T) {
	missing := filepath.Join(t.TempDir(), runtimeFileName())
	t.Setenv("PWNBOX_RUNTIME", missing)
	if got, err := runtimePath(); err == nil {
		t.Fatalf("runtimePath() = %q, want missing override error", got)
	}
	if goruntime.GOOS != "windows" {
		if err := os.WriteFile(missing, []byte("runtime"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := runtimePath(); err == nil {
			t.Fatalf("runtimePath() = %q, want non-executable override error", got)
		}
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
	// 覆盖已有文件时，OpenFile 的 mode 参数不会自动修改旧权限，必须显式 chmod。
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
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

func TestCopyTreePreservesExecutableMode(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("POSIX permission bits test")
	}
	src := filepath.Join(t.TempDir(), "src")
	dst := filepath.Join(t.TempDir(), "dst")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	sourceFile := filepath.Join(src, "runtime")
	targetFile := filepath.Join(dst, "runtime")
	if err := os.WriteFile(sourceFile, []byte("runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetFile, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(src, dst); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(targetFile)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm()&0o111 == 0 {
		t.Fatalf("copyTree lost executable mode: %v", st.Mode().Perm())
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
	rtFile := filepath.Join(installRoot, runtimeFileName())
	if err := os.WriteFile(rtFile, []byte("rt"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_RUNTIME", rtFile)
	if ok, _, why := checkComponentFiles(&ManifestComponent{ID: "runtime", Target: "install"}); !ok {
		t.Fatalf("runtime 应就绪: %s", why)
	}

	// qemu 探测本机系统目录或临时 PWNBOX_QEMU_DIR
	qemuDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(qemuDir, qemuBinaryName()), []byte("qemu"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_QEMU_DIR", qemuDir)
	if ok, _, why := checkComponentFiles(&ManifestComponent{ID: "qemu", Target: "data"}); !ok {
		t.Fatalf("qemu 应就绪: %s", why)
	}

	// kernel 按 assetProblem 判断，不卡死 Windows 清单的文件字节数
	kernelComp := &ManifestComponent{ID: "kernel", Target: "data"}
	if ok, _, _ := checkComponentFiles(kernelComp); ok {
		t.Fatal("空数据目录下 kernel 不应就绪")
	}
	mustWrite(t, filepath.Join(dataRoot, "kernels", "vmlinuz-6.12-lts-amd64"), "custom-kernel")
	mustWrite(t, filepath.Join(dataRoot, "initramfs", "initramfs-6.12-lts-amd64.img"), "custom-initrd")
	if ok, _, why := checkComponentFiles(kernelComp); !ok {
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
	qemu := filepath.Join(dir, qemuBinaryName())
	if err := os.WriteFile(qemu, []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	if goruntime.GOOS != "windows" {
		if got := qemuExecutableDirIn(dir); got != "" {
			t.Fatalf("non-executable QEMU should not match: %q", got)
		}
	}
	if err := os.Chmod(qemu, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := qemuExecutableDirIn(dir); got != dir {
		t.Fatalf("qemuExecutableDirIn(%q) = %q, want %q", dir, got, dir)
	}
}

func TestPlatformArtifactNamesMatrix(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch         string
		app, runtime         string
		qemuAMD64, qemuARM64 string
	}{
		{"windows", "amd64", "pwnbox.exe", "runtime_windows_amd64.exe", "qemu-system-x86_64.exe", "qemu-system-aarch64.exe"},
		{"windows", "arm64", "pwnbox.exe", "runtime_windows_arm64.exe", "qemu-system-x86_64.exe", "qemu-system-aarch64.exe"},
		{"linux", "amd64", "pwnbox", "runtime_linux_amd64", "qemu-system-x86_64", "qemu-system-aarch64"},
		{"linux", "arm64", "pwnbox", "runtime_linux_arm64", "qemu-system-x86_64", "qemu-system-aarch64"},
		{"darwin", "amd64", "pwnbox", "runtime_darwin_amd64", "qemu-system-x86_64", "qemu-system-aarch64"},
		{"darwin", "arm64", "pwnbox", "runtime_darwin_arm64", "qemu-system-x86_64", "qemu-system-aarch64"},
	} {
		t.Run(tc.goos+"/"+tc.goarch, func(t *testing.T) {
			if got := appExeNameFor(tc.goos); got != tc.app {
				t.Fatalf("appExeNameFor() = %q, want %q", got, tc.app)
			}
			if got := runtimeFileNameFor(tc.goos, tc.goarch); got != tc.runtime {
				t.Fatalf("runtimeFileNameFor() = %q, want %q", got, tc.runtime)
			}
			if got := qemuBinaryNameFor(tc.goos, "amd64"); got != tc.qemuAMD64 {
				t.Fatalf("qemuBinaryNameFor(amd64) = %q, want %q", got, tc.qemuAMD64)
			}
			if got := qemuBinaryNameFor(tc.goos, "arm64"); got != tc.qemuARM64 {
				t.Fatalf("qemuBinaryNameFor(arm64) = %q, want %q", got, tc.qemuARM64)
			}
		})
	}
}

func TestUnixExecutableDetectionRejectsWindowsSuffix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qemu-system-x86_64.exe")
	if err := os.WriteFile(path, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if isExecutableFileFor("linux", path) {
		t.Fatal("Unix 不应把 Windows .exe 当成本机可执行文件")
	}
	if !isExecutableFileFor("windows", path) {
		t.Fatal("Windows 仍应接受普通 .exe 文件")
	}
}

func TestBundleExecutableAndInstallDirectorySelection(t *testing.T) {
	root := t.TempDir()
	bundle := filepath.Join(root, "PWNBOX.APP")
	exe := filepath.Join(bundle, "Contents", "MacOS", "pwnbox")
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := appBundlePathFor("darwin", filepath.ToSlash(exe)); got != bundle {
		t.Fatalf("appBundlePathFor() = %q, want %q", got, bundle)
	}
	if got := installDirFor("darwin", exe); got != root {
		t.Fatalf("installDirFor() = %q, want %q", got, root)
	}
	if got := appExecutablePathFor("darwin", exe); got != exe {
		t.Fatalf("appExecutablePathFor() = %q, want %q", got, exe)
	}
	if got := updateExecutablePathFor("darwin", exe, root); got != exe {
		t.Fatalf("updateExecutablePathFor() = %q, want %q", got, exe)
	}

	customBundle := filepath.Join(root, "custom.app")
	customDir := filepath.Join(customBundle, "Contents", "MacOS")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customExe := filepath.Join(customDir, "PwnboxUI")
	if err := os.WriteFile(customExe, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	plist := "<plist><dict><key>CFBundleExecutable</key><string>PwnboxUI</string></dict></plist>"
	if err := os.WriteFile(filepath.Join(customBundle, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := appExecutablePathFor("darwin", customExe); got != customExe {
		t.Fatalf("应读取 CFBundleExecutable: got %q, want %q", got, customExe)
	}
	if got := appBundlePathFor("linux", exe); got != "" {
		t.Fatalf("Linux 不应识别 macOS bundle: %q", got)
	}
}

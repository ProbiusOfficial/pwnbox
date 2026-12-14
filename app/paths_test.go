package main

// 这些测试锁住「路径契约」本身，而不是某个函数的实现细节：
// 以后谁再想写死 6.12-lts / ubuntu24.json / C:\Program Files，这里会先红。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 安装向导写配置必须落在「目标安装目录」，不能落在当前 exe 目录（下载目录）。
func TestInstallSettingsPreserveAdvancedFields(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	installDir := t.TempDir()
	existing := appSettings{
		DataDir:     filepath.Join(installDir, "old-data"),
		InstallDir:  filepath.Join(installDir, "old-install"),
		RuntimePath: filepath.Join(installDir, "custom-runtime"),
		QemuDir:     filepath.Join(installDir, "custom-qemu"),
		QemuBios:    filepath.Join(installDir, "custom-bios"),
		ProxyBind:   "127.0.0.2:19090",
		DaemonAddr:  "127.0.0.2:19735",
		RawAddr:     "127.0.0.2:9222",
	}
	if err := writeSettingsFile(filepath.Join(installDir, "pwnbox-settings.json"), existing); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(installDir, "new-data")
	want := existing
	want.InstallDir = installDir
	want.DataDir = dataDir
	if got := settingsForInstall(installDir, dataDir); got != want {
		t.Fatalf("install settings changed advanced fields:\n got: %+v\nwant: %+v", got, want)
	}
}

func TestSaveSettingsInWritesTargetDir(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { _ = os.Remove(userSettingsPath()) })
	want := appSettings{DataDir: filepath.Join(dir, "data"), InstallDir: dir}
	if err := saveSettingsIn(dir, want); err != nil {
		t.Fatalf("saveSettingsIn: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "pwnbox-settings.json"))
	if err != nil {
		t.Fatalf("目标目录应生成配置文件: %v", err)
	}
	if !strings.Contains(string(raw), "dataDir") {
		t.Fatalf("配置内容不完整: %s", raw)
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "pwnbox-settings.json")); err == nil {
		t.Fatal("不应写到数据目录里")
	}
	if got := loadSettings(); !samePath(got.InstallDir, want.InstallDir) || !samePath(got.DataDir, want.DataDir) {
		t.Fatalf("当前进程未读到新安装配置: %+v", got)
	}
	if _, err := os.Stat(userSettingsPath()); err != nil {
		t.Fatalf("用户配置镜像未写入: %v", err)
	}
	if got := configuredInstallDir(); !samePath(got, dir) {
		t.Fatalf("configuredInstallDir() = %q, want %q", got, dir)
	}
	runtime := filepath.Join(dir, runtimeFileName())
	if err := os.WriteFile(runtime, []byte("runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := runtimePath(); err != nil || !samePath(got, runtime) {
		t.Fatalf("runtimePath() = (%q, %v), want %q", got, err, runtime)
	}
}

// 内核 tag 必须由 kernels/current 驱动，而不是代码里写死的版本号。
func TestKernelTagDrivesAssets(t *testing.T) {
	dir := t.TempDir()
	mustMkdir(t, filepath.Join(dir, "kernels"))
	mustMkdir(t, filepath.Join(dir, "initramfs"))
	mustWrite(t, filepath.Join(dir, "kernels", "current"), "6.18-lts")
	mustWrite(t, filepath.Join(dir, "kernels", "vmlinuz-6.18-lts"), "kernel")
	mustWrite(t, filepath.Join(dir, "initramfs", "initramfs-6.18-lts-amd64.img"), "initrd")

	if tag := kernelTagIn(dir); tag != "6.18-lts" {
		t.Fatalf("kernelTagIn = %q", tag)
	}
	if note := assetProblem(dir); note != "" {
		t.Fatalf("资产应就绪，却报 %q", note)
	}

	// 版本号与文件名不匹配时按通配兜底，而不是判定缺失
	mustWrite(t, filepath.Join(dir, "kernels", "current"), "9.9-lts")
	if note := assetProblem(dir); note != "" {
		t.Fatalf("通配兜底失败，报 %q", note)
	}
}

func TestKernelPathInMatchesArchSuffix(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "kernels", "current"), "6.12-lts")
	mustWrite(t, filepath.Join(dir, "kernels", "vmlinuz-6.12-lts.info"), "6.12.121-r0")
	if got := kernelPathIn(dir); got != "" {
		t.Fatalf("只有 .info 文件时不应命中内核，实际 %q", got)
	}
	want := filepath.Join(dir, "kernels", "vmlinuz-6.12-lts-amd64")
	mustWrite(t, want, "kernel")
	if got := kernelPathIn(dir); got != want {
		t.Fatalf("kernelPathIn() = %q, want %q", got, want)
	}
}

// 镜像 manifest 按通配找，换 tag 不再误判「未导入」。
func TestAssetProblemForArchDoesNotAcceptOtherArchitecture(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "kernels", "current"), "6.18-lts")
	mustWrite(t, filepath.Join(dir, "kernels", "vmlinuz-6.18-lts-arm64"), "arm64 kernel")
	mustWrite(t, filepath.Join(dir, "initramfs", "initramfs-6.18-lts-arm64.img"), "arm64 initrd")
	if note := assetProblemForArch(dir, "amd64"); note == "" {
		t.Fatal("只有 arm64 资产时，不应把固定 amd64 客户机判为就绪")
	}

	mustWrite(t, filepath.Join(dir, "kernels", "vmlinuz-6.18-lts-amd64"), "amd64 kernel")
	mustWrite(t, filepath.Join(dir, "initramfs", "initramfs-6.18-lts-amd64.img"), "amd64 initrd")
	if note := assetProblemForArch(dir, "amd64"); note != "" {
		t.Fatalf("amd64 资产齐备后仍报错: %s", note)
	}
}

func TestImageManifestGlob(t *testing.T) {
	dir := t.TempDir()
	if p := imageManifestPathIn(dir); p != "" {
		t.Fatalf("空目录不该命中: %s", p)
	}
	mustMkdir(t, filepath.Join(dir, "images", "manifests", "pwnbox", "pwn-debian"))
	mustWrite(t, filepath.Join(dir, "images", "manifests", "pwnbox", "pwn-debian", "debian13.json"), "{}")
	if p := imageManifestPathIn(dir); p == "" {
		t.Fatal("应命中非标准镜像 manifest")
	}
}

// 安装包资产清单在旧命名缺失时走通配兜底，并从中推导 kernels/current。
func TestSetupAssetFilesFallback(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "initramfs-7.0-lts-amd64.img"), "initrd")
	mustWrite(t, filepath.Join(dir, "vmlinuz-7.0-lts-amd64"), "kernel")
	mustWrite(t, filepath.Join(dir, "vmlinuz-7.0-lts.info"), "version")

	files := setupAssetFiles(dir)
	if len(files) != 3 {
		t.Fatalf("应找到 3 个去重资产，实际 %v", files)
	}
	if tag := kernelTagFromAssets(files); tag != "7.0-lts" {
		t.Fatalf("kernelTagFromAssets = %q", tag)
	}
}

// 带逗号的路径会被 QEMU 参数解析成坏值，必须在选目录时就拒绝。
func TestValidateSetupPathsRejectsComma(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "a,b")
	if err := validateSetupPaths(bad, dir); err == nil {
		t.Fatal("含逗号的路径应当被拒绝")
	}
	good := filepath.Join(dir, "ok")
	if err := validateSetupPaths(good, good); err != nil {
		t.Fatalf("正常路径不该被拒: %v", err)
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 默认安装位置是 <用户目录>\.helloctf\pwnbox，数据恒为 <安装位置>\data。
func TestSwitchDataDirMigratesRuntimeAssetsAndVMs(t *testing.T) {
	_ = os.Remove(portableSettingsPath())
	_ = os.Remove(userSettingsPath())
	t.Cleanup(func() {
		_ = os.Remove(portableSettingsPath())
		_ = os.Remove(userSettingsPath())
	})
	root := t.TempDir()
	oldDir := filepath.Join(root, "old")
	newDir := filepath.Join(root, "new")
	for path, body := range map[string]string{
		filepath.Join(oldDir, "initramfs", "initramfs-6.18-lts-amd64.img"): "initrd",
		filepath.Join(oldDir, "kernels", "vmlinuz-6.18-lts-amd64"):         "kernel",
		filepath.Join(oldDir, "vms", "helloctf-vm", "disk.qcow2"):          "disk",
		filepath.Join(oldDir, "qemu", "bin", qemuBinaryName()):             "qemu",
		filepath.Join(oldDir, "config.json"):                               "{}",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := saveSettings(appSettings{DataDir: oldDir}); err != nil {
		t.Fatal(err)
	}
	if err := (&App{}).switchDataDir(newDir); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		filepath.Join("initramfs", "initramfs-6.18-lts-amd64.img"),
		filepath.Join("kernels", "vmlinuz-6.18-lts-amd64"),
		filepath.Join("vms", "helloctf-vm", "disk.qcow2"),
		filepath.Join("qemu", "bin", qemuBinaryName()),
		"config.json",
	} {
		if _, err := os.Stat(filepath.Join(newDir, rel)); err != nil {
			t.Errorf("missing migrated %s: %v", rel, err)
		}
	}
	if got := loadSettings().DataDir; !samePath(got, newDir) {
		t.Fatalf("saved data dir = %q, want %q", got, newDir)
	}
}

func TestDataDirPathsOverlap(t *testing.T) {
	base := t.TempDir()
	child := filepath.Join(base, "images", "new")
	if !dataDirPathsOverlap(base, child) || !dataDirPathsOverlap(child, base) {
		t.Fatal("源目录与子目录应判定为重叠")
	}
	if dataDirPathsOverlap(base, filepath.Join(t.TempDir(), "data")) {
		t.Fatal("两个独立目录不应判定为重叠")
	}
}

func TestDefaultInstallAndDataDirs(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		t.Skip("取不到用户目录")
	}
	wantInstall := filepath.Join(home, ".helloctf", "pwnbox")
	if got := defaultInstallDir(); !samePath(got, wantInstall) {
		t.Fatalf("默认安装位置应为 %s，得到 %s", wantInstall, got)
	}
	if got, want := defaultDataDir(), filepath.Join(wantInstall, "data"); !samePath(got, want) {
		t.Fatalf("默认数据目录应为 %s，得到 %s", want, got)
	}
}

// 数据目录始终跟随安装位置：只选一次安装位置，数据就是 <该位置>\data。
func TestDerivedDataDirAlwaysFollows(t *testing.T) {
	for _, dir := range []string{`C:\pwnbox`, `D:	ools\pwnbox`, filepath.Join(os.TempDir(), "pwnbox")} {
		if got, want := derivedDataDir(dir), filepath.Join(dir, "data"); !samePath(got, want) {
			t.Fatalf("%s 的数据目录应为 %s，得到 %s", dir, want, got)
		}
	}
	// 结尾分隔符应使用当前平台语义；反斜杠在 Unix 上是合法文件名字符。
	base := filepath.Join(os.TempDir(), "pwnbox")
	trailing := base + string(os.PathSeparator)
	if got, want := derivedDataDir(trailing), filepath.Join(base, "data"); !samePath(got, want) {
		t.Fatalf("带结尾分隔符应归一化，得到 %s（期望 %s）", got, want)
	}
	if got := derivedDataDir(""); got != "" {
		t.Fatalf("空安装位置应返回空，得到 %q", got)
	}
}

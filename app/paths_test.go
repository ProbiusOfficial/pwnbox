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
func TestSaveSettingsInWritesTargetDir(t *testing.T) {
	dir := t.TempDir()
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

	files := setupAssetFiles(dir)
	if len(files) != 2 {
		t.Fatalf("应找到 2 个资产，实际 %v", files)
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
	// 结尾反斜杠不该变成 <dir>\data
	if got, want := derivedDataDir(`C:\pwnbox\`), filepath.Join(`C:\pwnbox`, "data"); !samePath(got, want) {
		t.Fatalf("带结尾分隔符应归一化，得到 %s（期望 %s）", got, want)
	}
	if got := derivedDataDir(""); got != "" {
		t.Fatalf("空安装位置应返回空，得到 %q", got)
	}
}

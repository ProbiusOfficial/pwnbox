package main

// 卸载链路与专业设置的校验测试。
//
// 这两块最容易「看起来对、实际删错/填错」，所以测试直接盯行为：
// 卸载脚本里不能出现写死的数据目录，数据目录必须有可验证的标记；地址校验按 runtime 的口径来。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 卸载脚本不得内嵌数据目录；必须能读 sidecar / %APPDATA% 记录，并在删除前验证标记。
func TestUninstallScriptDoesNotHardcodeDataDir(t *testing.T) {
	installDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "pwnbox-data")

	if err := writeUninstaller(installDir, dataDir); err != nil {
		t.Fatalf("writeUninstaller: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(installDir, "uninstall.cmd"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)

	if strings.Contains(script, dataDir) {
		t.Fatal("卸载脚本不应写死数据目录（迁移后就会删错目录）")
	}
	for _, want := range []string{
		"pwnbox-data-dir.txt", // 脚本旁 sidecar
		roamingDataFile,       // %APPDATA% 记录
		dataDirMarker,         // 删除前的验证标记
		"set /p PWNBOX_DATA=", // 找不到就让用户输入
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("脚本缺少关键片段 %q", want)
		}
	}
	if strings.Contains(script, "{{") {
		t.Fatal("模板占位符没替换干净")
	}

	// 安装目录旁的记录文件要写出真实数据目录（这是「有限寻找」的第一顺位）
	if got, err := os.ReadFile(filepath.Join(installDir, uninstallDataDirFile)); err != nil || strings.TrimSpace(string(got)) != dataDir {
		t.Fatalf("sidecar 内容不对：%q err=%v", got, err)
	}
}

// 标记文件 + 用户级记录都要落到正确位置（卸载时靠它们确认目标）。
func TestUninstallArtifactsWritten(t *testing.T) {
	installDir := t.TempDir()
	dataDir := t.TempDir()
	roam := t.TempDir()
	prev := userConfigDir
	userConfigDir = func() (string, error) { return roam, nil }
	t.Cleanup(func() { userConfigDir = prev })

	writeUninstallArtifacts(installDir, dataDir)

	marker := filepath.Join(dataDir, dataDirMarker)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("数据目录缺少标记文件: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(roam, "pwnbox", roamingDataFile)); strings.TrimSpace(string(got)) != dataDir {
		t.Fatalf("用户级 data 记录不对: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(roam, "pwnbox", roamingInstallFile)); strings.TrimSpace(string(got)) != installDir {
		t.Fatalf("用户级 install 记录不对: %q", got)
	}
}

func TestValidateDaemonAddr(t *testing.T) {
	ok := []string{"", "127.0.0.1:19735", "[::1]:19735", "127.0.0.2:20000"}
	for _, addr := range ok {
		if err := validateDaemonAddr(addr); err != nil {
			t.Fatalf("%q 应当合法: %v", addr, err)
		}
	}
	bad := []string{"127.0.0.1", "localhost:19735", "0.0.0.0:19735", "127.0.0.1:0", "127.0.0.1:70000"}
	for _, addr := range bad {
		if err := validateDaemonAddr(addr); err == nil {
			t.Fatalf("%q 应当被拒绝", addr)
		}
	}
}

func TestValidateProxyBind(t *testing.T) {
	for _, v := range []string{"", "127.0.0.1", "0.0.0.0", "::1"} {
		if err := validateProxyBind(v); err != nil {
			t.Fatalf("%q 应当合法: %v", v, err)
		}
	}
	for _, v := range []string{"localhost", "127.0.0.1:8080", "1.2.3"} {
		if err := validateProxyBind(v); err == nil {
			t.Fatalf("%q 应当被拒绝", v)
		}
	}
}

// QEMU 目录/固件目录必须真的可用，且不能带 QEMU 参数里敏感的逗号引号。
func TestValidateQemuPaths(t *testing.T) {
	empty := t.TempDir()
	if err := validateQemuDir(empty); err == nil {
		t.Fatal("没有 qemu-system-*.exe 的目录应当被拒绝")
	}
	if err := validateQemuBios(empty); err == nil {
		t.Fatal("没有 bios-256k.bin 的目录应当被拒绝")
	}

	bin := filepath.Join(t.TempDir(), "qemu", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "qemu-system-x86_64.exe"), []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := validateQemuDir(bin); err != nil {
		t.Fatalf("有 exe 的目录应当通过: %v", err)
	}

	bios := t.TempDir()
	if err := os.WriteFile(filepath.Join(bios, "bios-256k.bin"), []byte("fw"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateQemuBios(bios); err != nil {
		t.Fatalf("有 bios 的目录应当通过: %v", err)
	}

	comma := filepath.Join(t.TempDir(), "a,b")
	if err := os.MkdirAll(comma, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := validateQemuDir(comma); err == nil {
		t.Fatal("含逗号的路径应当被拒绝（QEMU 参数解析会坏）")
	}
}

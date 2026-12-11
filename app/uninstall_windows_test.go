package main

// 卸载链路与专业设置的校验测试。
//
// 卸载这块最容易「看起来对、实际删错」，所以测试直接盯行为：
// 数据目录只认注册表记录（不再扫 5 个候选路径）、删除前要有归属证据、
// 命令行参数在含空格/中文/结尾反斜杠时能正确还原。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// 归属标记与 initramfs 目录是两个可用的证据；空目录/随机目录一律不认。
func TestLooksLikePwnboxData(t *testing.T) {
	if looksLikePwnboxData("") {
		t.Fatal("空路径不应通过")
	}
	if looksLikePwnboxData(filepath.Join(t.TempDir(), "missing")) {
		t.Fatal("不存在的目录不应通过")
	}
	empty := t.TempDir()
	if looksLikePwnboxData(empty) {
		t.Fatal("空目录不应通过（不能凭「目录存在」就删）")
	}

	marked := t.TempDir()
	writeOwnershipMarker("C:\\install", marked)
	if !looksLikePwnboxData(marked) {
		t.Fatal("有 .pwnbox-data 标记的目录应当通过")
	}

	withInitramfs := t.TempDir()
	if err := os.MkdirAll(filepath.Join(withInitramfs, "initramfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !looksLikePwnboxData(withInitramfs) {
		t.Fatal("有 initramfs 目录的目录应当通过")
	}
}

// 旧版本遗留的 uninstall.cmd 与 sidecar 必须在同步记录时被清掉，
// 否则两套记录会互相打脸（一边说数据目录是 A，一边是 B）。
func TestCleanupLegacyArtifacts(t *testing.T) {
	install := t.TempDir()
	roam := t.TempDir()
	prev := userConfigDir
	userConfigDir = func() (string, error) { return roam, nil }
	t.Cleanup(func() { userConfigDir = prev })

	legacy := []string{
		filepath.Join(install, legacyUninstallScript),
		filepath.Join(install, legacyInstallSidecar),
		filepath.Join(roam, "pwnbox", legacyRoamingInstall),
		filepath.Join(roam, "pwnbox", legacyRoamingData),
	}
	for _, p := range legacy {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 同目录里别的文件不能被误删
	keep := filepath.Join(install, "pwnbox.exe")
	if err := os.WriteFile(keep, []byte("exe"), 0o755); err != nil {
		t.Fatal(err)
	}

	cleanupLegacyUninstallArtifacts(install)

	for _, p := range legacy {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("遗留文件应当被删除: %s", p)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("不该动无关文件: %v", err)
	}
}

// 归属标记要落在数据目录里，且带上版本与目录信息。
func TestWriteOwnershipMarker(t *testing.T) {
	data := t.TempDir()
	writeOwnershipMarker(`C:\pwnbox`, data)
	raw, err := os.ReadFile(filepath.Join(data, dataDirMarker))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Marker     string `json:"marker"`
		DataDir    string `json:"dataDir"`
		InstallDir string `json:"installDir"`
		Version    string `json:"version"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("标记不是合法 JSON: %v (%s)", err, raw)
	}
	if got.Marker != "pwnbox-data" || got.DataDir != data || got.InstallDir != `C:\pwnbox` || got.Version == "" {
		t.Fatalf("标记内容不对: %+v", got)
	}
}

// 命令行参数：路径带空格、结尾反斜杠、被 Go 加过引号，都要能还原成干净路径。
func TestParseUninstallArgs(t *testing.T) {
	args := []string{
		"pwnbox.exe",
		"--purge",
		`"--install=C:\Program Files\pwnbox"`,
		"--data=D:\\pwnbox\\data\\",
		`"--wait=4321"`,
		"--quiet",
	}
	if got := parseFlagValue(args, "install"); got != `C:\Program Files\pwnbox` {
		t.Fatalf("install 解析错误: %q", got)
	}
	if got := parseFlagValue(args, "data"); got != `D:\pwnbox\data` {
		t.Fatalf("data 解析错误（结尾反斜杠应被 Clean 掉）: %q", got)
	}
	if got := parseFlagValue(args, "wait"); got != "4321" {
		t.Fatalf("wait 解析错误: %q", got)
	}
	if !hasFlag(args, "purge") || !hasFlag(args, "quiet") {
		t.Fatal("布尔开关未识别")
	}
	if hasFlag(args, "uninstall") || hasFlag(args, "uninstall-nope") {
		t.Fatal("不该把未出现的开关判为真")
	}
	if got := parseFlagValue(args, "helper"); got != "" {
		t.Fatalf("不存在的参数应返回空: %q", got)
	}
}

// 「数据目录在安装目录里面」要能被识别：这种情况「只删程序」其实保不住数据，
// 界面上要提醒用户。
func TestIsInside(t *testing.T) {
	cases := []struct {
		parent, child string
		want          bool
	}{
		{`C:\pwnbox`, `C:\pwnbox\data`, true},
		{`C:\pwnbox`, `C:\pwnbox`, true},
		{`C:\pwnbox`, `C:\pwnbox2\data`, false},
		{`C:\pwnbox`, `D:\data`, false},
		{`C:\pwnbox\data`, `C:\pwnbox`, false},
		{"", `C:\pwnbox`, false},
	}
	for _, c := range cases {
		if got := isInside(c.parent, c.child); got != c.want {
			t.Fatalf("isInside(%q,%q)=%v want %v", c.parent, c.child, got, c.want)
		}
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

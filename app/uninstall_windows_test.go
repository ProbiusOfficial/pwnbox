//go:build windows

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

// 空参数（--data= / "--install="）必须返回空字符串，不能被 filepath.Clean 变成 "."，
// 否则当前工作目录会被当成程序/数据目录删除。
func TestParseUninstallArgsEmptyAndCase(t *testing.T) {
	args := []string{
		"pwnbox.exe",
		"--UNINSTALL",
		`"--install="`,
		"--data=",
		"--QUIET",
	}
	if got := parseFlagValue(args, "install"); got != "" {
		t.Fatalf("空 install 应返回空字符串，实际 %q", got)
	}
	if got := parseFlagValue(args, "data"); got != "" {
		t.Fatalf("空 data 应返回空字符串，实际 %q", got)
	}
	if !hasFlag(args, "uninstall") || !hasFlag(args, "quiet") {
		t.Fatal("Windows 命令行开关应大小写不敏感")
	}
}

// 同名普通文件、空标记、乱写标记都不能作为删除整个目录的依据。
func TestLooksLikePwnboxDataRejectsForgedProbes(t *testing.T) {
	asFile := t.TempDir()
	if err := os.WriteFile(filepath.Join(asFile, "initramfs"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	if looksLikePwnboxData(asFile) {
		t.Fatal("initramfs 是普通文件时不应通过")
	}

	for _, content := range [][]byte{nil, []byte("random text")} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, dataDirMarker), content, 0o644); err != nil {
			t.Fatal(err)
		}
		if looksLikePwnboxData(dir) {
			t.Fatalf("无效标记 %q 不应通过", content)
		}
	}

	dirMarker := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirMarker, dataDirMarker), 0o755); err != nil {
		t.Fatal(err)
	}
	if looksLikePwnboxData(dirMarker) {
		t.Fatal("同名目录不应被当成归属标记")
	}
}

// 递归删除前的硬安全闸：根目录、相对路径、系统目录、用户配置根一律拒绝。
func TestValidatePurgeTarget(t *testing.T) {
	prev := userConfigDir
	roam := t.TempDir()
	userConfigDir = func() (string, error) { return roam, nil }
	t.Cleanup(func() { userConfigDir = prev })

	t.Setenv("SystemRoot", `C:\Windows`)
	t.Setenv("ProgramFiles", `C:\Program Files`)
	t.Setenv("USERPROFILE", `C:\Users\Alice`)
	t.Setenv("TEMP", `C:\Users\Alice\AppData\Local\Temp`)

	for _, bad := range []string{
		"", ".", "data", `C:\`, `\\server\share`,
		`C:\Windows`, `C:\Windows\System32`,
		`C:\Program Files`, `C:\Users`, `C:\Users\Alice`,
		`C:\Users\Alice\AppData\Local\Temp`,
		filepath.Join(roam, "pwnbox"),
	} {
		if err := validatePurgeTarget(bad); err == nil {
			t.Fatalf("危险路径 %q 未被拦截", bad)
		}
		// 空路径在 removeDirWithRetry 中按空操作返回 nil，其余危险路径必须返回错误且不删任何文件。
		if bad != "" {
			if err := removeDirWithRetry(bad, 0); err == nil {
				t.Fatalf("removeDirWithRetry 未拦截危险路径 %q", bad)
			}
		}
	}

	for _, ok := range []string{
		t.TempDir(),
		`C:\Program Files\pwnbox`,
		`D:\pwnbox\data`,
	} {
		if err := validatePurgeTarget(ok); err != nil {
			t.Fatalf("合法目录 %q 被误拦: %v", ok, err)
		}
	}
}

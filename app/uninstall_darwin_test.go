//go:build darwin

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLooksLikePwnboxDataDarwin(t *testing.T) {
	if looksLikePwnboxData("") {
		t.Fatal("空路径不应判定为数据目录")
	}
	if looksLikePwnboxData(filepath.Join(t.TempDir(), "missing")) {
		t.Fatal("不存在的目录不应判定为数据目录")
	}

	empty := t.TempDir()
	if looksLikePwnboxData(empty) {
		t.Fatal("空目录不应判定为数据目录")
	}

	markedFile := t.TempDir()
	if err := os.WriteFile(filepath.Join(markedFile, dataDirMarker), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !looksLikePwnboxData(markedFile) {
		t.Fatal("含 .pwnbox-data 普通文件的目录应判定为数据目录")
	}

	markedDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(markedDir, dataDirMarker), 0o755); err != nil {
		t.Fatal(err)
	}
	if looksLikePwnboxData(markedDir) {
		t.Fatal(".pwnbox-data 是目录时不应算作归属标记")
	}

	withInitramfs := t.TempDir()
	if err := os.Mkdir(filepath.Join(withInitramfs, "initramfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !looksLikePwnboxData(withInitramfs) {
		t.Fatal("含 initramfs/ 目录应判定为数据目录")
	}

	fileInitramfs := t.TempDir()
	if err := os.WriteFile(filepath.Join(fileInitramfs, "initramfs"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	if looksLikePwnboxData(fileInitramfs) {
		t.Fatal("initramfs 是普通文件时不应算作数据目录证据")
	}
}

func TestRegisterInstallDarwinWritesJSONMarker(t *testing.T) {
	install := t.TempDir()
	data := filepath.Join(t.TempDir(), "data")
	if err := registerInstall(install, data); err != nil {
		t.Fatalf("registerInstall: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(data, dataDirMarker))
	if err != nil {
		t.Fatal(err)
	}
	var marker map[string]string
	if err := json.Unmarshal(raw, &marker); err != nil {
		t.Fatalf("归属标记应为 JSON: %v (%s)", err, raw)
	}
	if marker["marker"] != "pwnbox-data" || marker["installDir"] != install || marker["dataDir"] != data {
		t.Fatalf("归属标记字段不符: %+v", marker)
	}
	if err := registerInstall("", t.TempDir()); err != nil {
		t.Fatalf("空 installDir 应回退到默认安装目录: %v", err)
	}
}

func TestCanonicalPathAndIsInsideResolveSymlinks(t *testing.T) {
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	if err := os.MkdirAll(filepath.Join(realDir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	if !isInside(filepath.Join(link, "data"), filepath.Join(realDir, "data", "sub")) {
		t.Fatal("符号链接路径应能与真实路径互相判断包含关系")
	}
	if !samePath(canonicalPath(link), canonicalPath(realDir)) {
		t.Fatalf("canonicalPath 未解析符号链接: %s vs %s", canonicalPath(link), canonicalPath(realDir))
	}
	if !isInside("/var", "/private/var/folders") {
		t.Fatal("macOS /var → /private/var 符号链接应被识别")
	}
}

func TestValidatePurgeDataDirGuards(t *testing.T) {
	home, _ := os.UserHomeDir()
	protected := []string{
		"/", "/Applications", "/Users", "/System", "/usr", "/etc", "/tmp",
		os.TempDir(), home, filepath.Join(home, "Library"), filepath.Join(home, "Library", "Application Support"),
	}
	for _, dir := range protected {
		if dir == "" {
			continue
		}
		if err := validatePurgeDataDir(dir); err == nil {
			t.Errorf("受保护目录 %s 必须拒绝删除", dir)
		}
	}

	unmarked := t.TempDir()
	if err := validatePurgeDataDir(unmarked); err == nil {
		t.Fatal("没有归属标记的目录必须拒绝删除")
	}

	marked := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(filepath.Join(marked, "initramfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := validatePurgeDataDir(marked); err != nil {
		t.Fatalf("合法数据目录不应被拒绝: %v", err)
	}

	bundleInside := filepath.Join(marked, "pwnbox.app")
	if err := os.MkdirAll(bundleInside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := validatePurgeDataDir(marked, bundleInside); err == nil {
		t.Fatal("包含当前运行 .app 的数据目录必须拒绝删除")
	}
	if err := validatePurgeDataDir(marked, filepath.Join(marked, "sub", "pwnbox")); err == nil {
		t.Fatal("包含当前可执行文件的数据目录必须拒绝删除")
	}

	other := filepath.Join(t.TempDir(), "elsewhere", "pwnbox.app")
	if err := validatePurgeDataDir(marked, other); err != nil {
		t.Fatalf("不相关的程序路径不应阻断数据目录删除: %v", err)
	}
}

func writeFakeAppBundle(t *testing.T, bundle, pkgType, exeName string, withExe bool) {
	t.Helper()
	macOSDir := filepath.Join(bundle, "Contents", "MacOS")
	if err := os.MkdirAll(macOSDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if withExe {
		if err := os.WriteFile(filepath.Join(macOSDir, appExeName()), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<dict>
  <key>CFBundlePackageType</key>
  <string>` + pkgType + `</string>
  <key>CFBundleExecutable</key>
  <string>` + exeName + `</string>
  <key>CFBundleDocumentTypes</key>
  <array>
    <dict>
      <key>CFBundleTypeName</key>
      <string>NestedDict</string>
    </dict>
  </array>
</dict>
</plist>
`
	if err := os.WriteFile(filepath.Join(bundle, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestValidateRemovableAppBundle(t *testing.T) {
	root := t.TempDir()
	valid := filepath.Join(root, "pwnbox.app")
	writeFakeAppBundle(t, valid, "APPL", appExeName(), true)
	if err := validateRemovableAppBundle(valid); err != nil {
		t.Fatalf("合法 .app 不应被拒绝: %v", err)
	}

	notApp := filepath.Join(root, "plain-dir")
	if err := os.MkdirAll(notApp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := validateRemovableAppBundle(notApp); err == nil {
		t.Fatal("非 .app 目录必须拒绝")
	}

	wrongType := filepath.Join(root, "bundle.app")
	writeFakeAppBundle(t, wrongType, "BNDL", appExeName(), true)
	if err := validateRemovableAppBundle(wrongType); err == nil {
		t.Fatal("CFBundlePackageType 非 APPL 必须拒绝")
	}

	wrongExe := filepath.Join(root, "other.app")
	writeFakeAppBundle(t, wrongExe, "APPL", "OtherApp", true)
	if err := validateRemovableAppBundle(wrongExe); err == nil {
		t.Fatal("其它应用的 .app 必须拒绝")
	}

	missingExe := filepath.Join(root, "missing-exe.app")
	writeFakeAppBundle(t, missingExe, "APPL", appExeName(), false)
	if err := validateRemovableAppBundle(missingExe); err == nil {
		t.Fatal("缺少 Contents/MacOS/pwnbox 必须拒绝")
	}

	translocated := filepath.Join(root, "AppTranslocation", "UUID", "d", "pwnbox.app")
	writeFakeAppBundle(t, translocated, "APPL", appExeName(), true)
	if err := validateRemovableAppBundle(translocated); err == nil || !strings.Contains(err.Error(), "Translocation") {
		t.Fatalf("App Translocation 路径应给出明确提示，实际: %v", err)
	}

	if err := validateRemovableAppBundle("/System/Applications/Safari.app"); err == nil {
		t.Fatal("/System 下的应用必须拒绝")
	}

	if os.Geteuid() != 0 {
		roParent := filepath.Join(root, "readonly")
		if err := os.MkdirAll(roParent, 0o755); err != nil {
			t.Fatal(err)
		}
		roApp := filepath.Join(roParent, "pwnbox.app")
		writeFakeAppBundle(t, roApp, "APPL", appExeName(), true)
		if err := os.Chmod(roParent, 0o555); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(roParent, 0o755)
		if err := validateRemovableAppBundle(roApp); err == nil || !strings.Contains(err.Error(), "不可写") {
			t.Fatalf("父目录只读时应提前报错，实际: %v", err)
		}
	}
}

func TestUninstallPlanDarwinFallsBackToCurrentDataDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	restore := userConfigDir
	userConfigDir = func() (string, error) { return filepath.Join(home, "Library", "Application Support"), nil }
	defer func() { userConfigDir = restore }()

	plan := (&App{}).UninstallPlan()
	if plan.DataDir == "" {
		t.Fatal("未写设置时也应回退到当前数据目录，不能留空导致首启数据被遗漏")
	}
	if plan.DataDir != currentDataDir() {
		t.Fatalf("DataDir = %s, want currentDataDir() = %s", plan.DataDir, currentDataDir())
	}
	if !strings.Contains(plan.Source, "默认数据目录") {
		t.Fatalf("Source 应说明来自默认数据目录，实际 %q", plan.Source)
	}

	marked := filepath.Join(home, "custom-data")
	if err := os.MkdirAll(filepath.Join(marked, "initramfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := saveSettings(appSettings{DataDir: marked}); err != nil {
		t.Fatal(err)
	}
	plan = (&App{}).UninstallPlan()
	if plan.DataDir != marked || !plan.Verified || !plan.Trusted || plan.Source != "设置文件" {
		t.Fatalf("有设置与标记时预检应可信: %+v", plan)
	}
}

func TestCommandReferencesDirBoundaries(t *testing.T) {
	dataDir := "/Users/me/Library/Application Support/pwnbox/data"
	args := "/opt/homebrew/bin/qemu-system-x86_64 -kernel " + dataDir + "/kernels/vmlinuz -drive file=" + dataDir + "/vms/vm.qcow2,format=qcow2"
	if !commandReferencesDir(args, dataDir) {
		t.Fatal("带空格的数据目录应被命令行匹配")
	}
	if commandReferencesDir("/opt/qemu -drive file=/Users/me/pwn2/vm.qcow2", "/Users/me/pwn") {
		t.Fatal("兄弟目录 /pwn2 不应误配 /pwn")
	}
	if commandReferencesDir("/opt/qemu -drive file=/Users/me/pwn-backup/vm.qcow2", "/Users/me/pwn") {
		t.Fatal("带连字符的兄弟目录不应误配")
	}
	if commandReferencesDir("/opt/qemu -drive file=/Users/me/my-pwn/vm.qcow2", "pwn") {
		t.Fatal("相对短名不应在路径中段误配")
	}
	if !commandReferencesDir("/opt/qemu -drive file=/tmp/pwnbox-x/vm.qcow2", "/private/tmp/pwnbox-x") {
		t.Fatal("/tmp 与 /private/tmp 符号链接形式应等价匹配")
	}
}

func TestIsOwnedSandboxProcess(t *testing.T) {
	dataDir := "/Users/me/pwnbox-data"
	bundle := "/Applications/pwnbox.app"
	rtPath := bundle + "/Contents/MacOS/" + runtimeFileName()
	scope := sandboxScope{
		dataDir:     dataDir,
		bundle:      bundle,
		installDir:  "/Applications",
		runtimePath: rtPath,
		daemonPID:   108,
		selfPID:     999,
	}
	comms := map[int]string{
		101: "/usr/bin/vim",
		102: "/bin/sh",
		103: "/opt/homebrew/bin/qemu-system-x86_64",
		104: "/opt/homebrew/bin/qemu-system-x86_64",
		105: bundle + "/Contents/MacOS/qemu/qemu-system-x86_64",
		106: rtPath,
		107: "/other/install/" + runtimeFileName(),
		108: "/other/install/" + runtimeFileName(),
		109: rtPath,
		999: rtPath,
	}
	commOf := func(pid int) string { return comms[pid] }

	cases := []struct {
		pid  int
		args string
		want bool
	}{
		{101, "vim " + runtimeFileName() + ".go", false},
		{102, "/bin/sh -c grep qemu-system- /tmp/x", false},
		{103, "qemu-system-x86_64 -drive file=/Users/other/vm.qcow2", false},
		{104, "qemu-system-x86_64 -kernel " + dataDir + "/kernels/vmlinuz", true},
		{105, "qemu-system-x86_64 -nographic", true},
		{106, rtPath + " daemon --foreground", true},
		{107, "/other/install/" + runtimeFileName() + " daemon --foreground", false},
		{108, "/other/install/" + runtimeFileName() + " daemon --foreground", true},
		{109, rtPath + " daemon --foreground", true},
		{999, rtPath + " daemon --foreground", false},
	}
	for _, tc := range cases {
		got := isOwnedSandboxProcess(darwinProcess{PID: tc.pid, Args: tc.args}, scope, commOf)
		if got != tc.want {
			t.Errorf("pid=%d args=%q: got %v, want %v", tc.pid, tc.args, got, tc.want)
		}
	}
}

func TestStopSandboxProcessesScopedIntegration(t *testing.T) {
	root := canonicalPath(t.TempDir())
	dataDir := filepath.Join(root, "data")
	otherDir := filepath.Join(root, "other")
	for _, d := range []string{filepath.Join(dataDir, "run"), filepath.Join(dataDir, "vms"), otherDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	home := filepath.Join(root, "home")
	t.Setenv("HOME", home)
	restore := userConfigDir
	userConfigDir = func() (string, error) { return filepath.Join(home, "Library", "Application Support"), nil }
	defer func() { userConfigDir = restore }()
	if err := saveSettings(appSettings{DataDir: dataDir}); err != nil {
		t.Fatal(err)
	}

	srcDir := filepath.Join(root, "helper-src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module helper\n\ngo 1.25\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte("package main\nimport \"time\"\nfunc main() { time.Sleep(30 * time.Second) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	buildHelper := func(out string) {
		t.Helper()
		cmd := exec.Command("go", "build", "-o", out, ".")
		cmd.Dir = srcDir
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build helper %s: %v\n%s", out, err, b)
		}
	}

	qemuBin := filepath.Join(root, "qemu-system-x86_64")
	otherQEMUBin := filepath.Join(otherDir, "qemu-system-x86_64")
	rtBin := filepath.Join(root, runtimeFileName())
	otherRTBin := filepath.Join(otherDir, runtimeFileName())
	buildHelper(qemuBin)
	buildHelper(otherQEMUBin)
	buildHelper(rtBin)
	buildHelper(otherRTBin)
	t.Setenv("PWNBOX_RUNTIME", rtBin)

	start := func(bin string, args ...string) *exec.Cmd {
		t.Helper()
		cmd := exec.Command(bin, args...)
		if err := cmd.Start(); err != nil {
			t.Fatalf("start %s: %v", bin, err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		})
		return cmd
	}

	victimQEMU := start(qemuBin, "-drive", "file="+filepath.Join(dataDir, "vms", "vm.qcow2")+",format=qcow2")
	bystanderQEMU := start(otherQEMUBin, "-drive", "file="+filepath.Join(otherDir, "vm.qcow2")+",format=qcow2")
	victimDaemon := start(rtBin, "daemon", "--foreground")
	bystanderDaemon := start(otherRTBin, "daemon", "--foreground")
	if err := os.WriteFile(filepath.Join(dataDir, "run", "pwnbox-daemon.pid"), []byte(strconv.Itoa(victimDaemon.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}

	stopSandboxProcesses()

	for name, cmd := range map[string]*exec.Cmd{"victimQEMU": victimQEMU, "victimDaemon": victimDaemon} {
		done := make(chan error, 1)
		go func(c *exec.Cmd) { done <- c.Wait() }(cmd)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s 应已被停止", name)
		}
	}
	for name, cmd := range map[string]*exec.Cmd{"bystanderQEMU": bystanderQEMU, "bystanderDaemon": bystanderDaemon} {
		if err := syscall.Kill(cmd.Process.Pid, 0); err != nil {
			t.Fatalf("无关进程 %s 不应被误杀: %v", name, err)
		}
	}
}

func TestRunUninstallerRefusesTempBinary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	restore := userConfigDir
	userConfigDir = func() (string, error) { return filepath.Join(home, "Library", "Application Support"), nil }
	defer func() { userConfigDir = restore }()

	data := filepath.Join(home, "data")
	if err := os.MkdirAll(filepath.Join(data, "initramfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := (&App{}).RunUninstaller(data)
	if err == nil || !strings.Contains(err.Error(), "临时目录") {
		t.Fatalf("go test 临时二进制应拒绝自动卸载，实际: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(data, "initramfs")); statErr != nil {
		t.Fatalf("拒绝卸载时不得删除数据目录: %v", statErr)
	}
}

func TestRemoveDirWithRetryDanglingSymlink(t *testing.T) {
	root := canonicalPath(t.TempDir())
	link := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "nonexistent-target"), link); err != nil {
		t.Fatal(err)
	}
	if err := removeDirWithRetry(link, time.Second); err != nil {
		t.Fatalf("removeDirWithRetry 悬空符号链接: %v", err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("悬空符号链接应已移除: %v", err)
	}
}

func TestStopSandboxProcessesEscalatesToSIGKILL(t *testing.T) {
	root := canonicalPath(t.TempDir())
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "vms"), 0o755); err != nil {
		t.Fatal(err)
	}

	home := filepath.Join(root, "home")
	t.Setenv("HOME", home)
	restore := userConfigDir
	userConfigDir = func() (string, error) { return filepath.Join(home, "Library", "Application Support"), nil }
	defer func() { userConfigDir = restore }()
	if err := saveSettings(appSettings{DataDir: dataDir}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_RUNTIME", filepath.Join(root, "nonexistent-runtime"))

	srcDir := filepath.Join(root, "stubborn-src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module stubborn\n\ngo 1.25\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := "package main\nimport (\n\t\"os/signal\"\n\t\"syscall\"\n\t\"time\"\n)\nfunc main() { signal.Ignore(syscall.SIGTERM); time.Sleep(30 * time.Second) }\n"
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	qemuBin := filepath.Join(root, "qemu-system-x86_64")
	build := exec.Command("go", "build", "-o", qemuBin, ".")
	build.Dir = srcDir
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build stubborn qemu: %v\n%s", err, b)
	}

	cmd := exec.Command(qemuBin, "-kernel", filepath.Join(dataDir, "vms", "vmlinuz"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	done := make(chan error, 1)
	go func() { _ = cmd.Wait(); close(done) }()

	start := time.Now()
	stopSandboxProcesses()
	elapsed := time.Since(start)
	if elapsed < 5*time.Second {
		t.Fatalf("忽略 SIGTERM 的进程应等待约 5 秒后才升级 SIGKILL，实际耗时 %v", elapsed)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("忽略 SIGTERM 的残留 QEMU 应被 SIGKILL 终止")
	}
}

func TestDarwinCleanupScriptWaitsForProcessExit(t *testing.T) {
	root := canonicalPath(t.TempDir())
	bundle := filepath.Join(root, "pwn box's.app")
	writeFakeAppBundle(t, bundle, "APPL", appExeName(), true)
	logPath := filepath.Join(root, "cleanup.log")

	child := exec.Command("/bin/sleep", "0.5")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	go func() { _ = child.Wait() }()

	start := time.Now()
	cmd := exec.Command("/bin/sh", "-c", darwinCleanupScript(bundle, true, pid, logPath))
	if err := cmd.Run(); err != nil {
		t.Fatalf("清理脚本执行失败: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 400*time.Millisecond {
		t.Fatalf("清理脚本未等待子进程退出就返回了（耗时 %v）", elapsed)
	}
	if _, err := os.Stat(bundle); !os.IsNotExist(err) {
		t.Fatalf("子进程退出后 .app 应已删除: %v", err)
	}
	if data, err := os.ReadFile(logPath); err == nil && len(data) > 0 {
		t.Fatalf("清理脚本不应产生错误输出: %s", data)
	}
}

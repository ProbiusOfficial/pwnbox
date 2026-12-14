//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"
)

func TestUpdateTargetDirPrefersInstalledAndPreservesPortable(t *testing.T) {
	root := t.TempDir()
	current := filepath.Join(root, "downloads")
	installed := filepath.Join(root, "installed")
	registered := filepath.Join(root, "registered")
	for _, dir := range []string{current, installed, registered} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(installed, appExeName()), []byte("installed"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(registered, appExeName()), []byte("registered"), 0o755); err != nil {
		t.Fatal(err)
	}
	settings := appSettings{InstallDir: installed}
	if got := selectUpdateTargetDir(current, settings, registered, false); got != installed {
		t.Fatalf("有效设置安装目录 = %q, want %q", got, installed)
	}
	if got := selectUpdateTargetDir(current, appSettings{}, registered, false); got != registered {
		t.Fatalf("有效注册安装目录 = %q, want %q", got, registered)
	}
	if got := selectUpdateTargetDir(current, settings, registered, true); got != current {
		t.Fatalf("便携上下文 = %q, want current %q", got, current)
	}
}

func TestShellExecuteInfoLayout(t *testing.T) {
	got := unsafe.Sizeof(shellExecuteInfoW{})
	want := uintptr(112) // x64 / arm64
	if runtime.GOARCH == "386" {
		want = 60
	}
	if got != want {
		t.Fatalf("sizeof(SHELLEXECUTEINFOW) = %d, want %d (GOARCH=%s)", got, want, runtime.GOARCH)
	}
}

// TestQuoteArgRoundTrip 用 CommandLineToArgvW 规则解析器验证 quoteArg：
// 含空格、中文、结尾反斜杠、内嵌引号的参数必须原样还原，且不能吞掉相邻参数。
func TestQuoteArgRoundTrip(t *testing.T) {
	cases := []string{
		"",
		`C:\pwnbox`,
		`C:\Program Files\pwnbox`,
		`D:\`,
		`C:\pwnbox\data\`,
		`\\server\share\`,
		`C:\Users\测试 用户\AppData\Local\Temp\pwnbox-update-1\pwnbox.exe`,
		`a"b`,
		`a\\"b`,
		`trailing\`,
	}
	for _, tc := range cases {
		cmdline := quoteArg(`--apply-update-from=`+tc) + ` ` + quoteArg(`--apply-update-target=D:\`) + ` --apply-update-wait=4321`
		got := parseWindowsCommandLineForTest(cmdline)
		want := []string{`--apply-update-from=` + tc, `--apply-update-target=D:\`, `--apply-update-wait=4321`}
		if len(got) != len(want) {
			t.Fatalf("quoteArg(%q) 命令行 %s 解析出 %d 个参数 (%q)，期望 %d 个", tc, cmdline, len(got), got, len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("quoteArg(%q) 第 %d 个参数 = %q, want %q", tc, i, got[i], want[i])
			}
		}
	}
}

func TestParseUpdateApplyRequest(t *testing.T) {
	sum := strings.Repeat("AB", 32)
	req := parseUpdateApplyRequest([]string{
		"pwnbox.exe",
		`"--apply-update-from=C:\Users\a b\AppData\Local\Temp\pwnbox-update-1\pwnbox.exe"`,
		`--apply-update-target=C:\Program Files\pwnbox\`,
		"--apply-update-wait=1234",
		"--apply-update-sha256=" + sum,
	})
	if req.from != `C:\Users\a b\AppData\Local\Temp\pwnbox-update-1\pwnbox.exe` {
		t.Fatalf("from = %q", req.from)
	}
	if req.target != `C:\Program Files\pwnbox` {
		t.Fatalf("target = %q", req.target)
	}
	if req.waitPID != 1234 {
		t.Fatalf("waitPID = %d", req.waitPID)
	}
	if req.sha256 != strings.ToLower(sum) {
		t.Fatalf("sha256 = %q", req.sha256)
	}

	from, target, pid := updateApplyArgs([]string{"--apply-update-from=", `--apply-update-target="C:\pwnbox"`})
	if from != "" || target != `C:\pwnbox` || pid != 0 {
		t.Fatalf("空 from / 带引号 target 解析错误: %q %q %d", from, target, pid)
	}

	for _, bad := range []string{"-1", "4294967296", "abc"} {
		if got := parseUpdateApplyRequest([]string{"--apply-update-wait=" + bad}).waitPID; got != 0 {
			t.Fatalf("非法 waitPID %q 应归零，实际 %d", bad, got)
		}
	}
}

func TestApplyUpdateElevatedUsesInstalledHelper(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "install")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(target, appExeName())
	if err := os.WriteFile(helper, []byte("trusted-old-helper"), 0o755); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(root, "pwnbox-update-123")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(staging, appExeName())
	if err := os.WriteFile(next, []byte("staged-data"), 0o755); err != nil {
		t.Fatal(err)
	}

	old := shellExecuteRunAsHook
	var gotFile, gotParams, gotDir string
	shellExecuteRunAsHook = func(file, params, workDir string) error {
		gotFile, gotParams, gotDir = file, params, workDir
		return nil
	}
	t.Cleanup(func() { shellExecuteRunAsHook = old })

	if err := applyUpdateElevatedWithSHA(next, target, sum([]byte("staged-data"))); err != nil {
		t.Fatalf("applyUpdateElevated: %v", err)
	}
	if gotFile != helper {
		t.Fatalf("runas helper = %q, want installed helper %q", gotFile, helper)
	}
	if gotFile == next {
		t.Fatal("TEMP staged next 不能直接作为 runas helper")
	}
	if gotDir != target {
		t.Fatalf("runas 工作目录 = %q, want %q", gotDir, target)
	}
	if !strings.Contains(gotParams, "--apply-update-from=") || !strings.Contains(gotParams, quoteArg(next)) {
		t.Fatalf("runas 参数未携带 staged next: %s", gotParams)
	}
	if !strings.Contains(gotParams, "--apply-update-sha256=") {
		t.Fatalf("runas 参数缺少数据校验值: %s", gotParams)
	}

	if err := os.WriteFile(next, []byte("tampered-data"), 0o755); err != nil {
		t.Fatal(err)
	}
	gotFile = ""
	if err := applyUpdateElevatedWithSHA(next, target, sum([]byte("staged-data"))); err == nil {
		t.Fatal("staged next 被篡改后应按 manifest SHA 拒绝")
	}
	if gotFile != "" {
		t.Fatal("校验失败时不应请求 UAC")
	}
}

func TestReplaceExeFallsBackWhenReplaceFileWUnavailable(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, appExeName())
	next := filepath.Join(dir, "next.exe")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(next, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := replaceFileWHook
	called := false
	replaceFileWHook = func(string, string, string) error {
		called = true
		return errors.New("ReplaceFileW unavailable")
	}
	t.Cleanup(func() { replaceFileWHook = old })
	if err := replaceExe(target, next); err != nil {
		t.Fatalf("replaceExe fallback: %v", err)
	}
	if !called {
		t.Fatal("测试未进入 ReplaceFileW 路径")
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "new" {
		t.Fatalf("fallback 替换结果 = %q, err=%v", got, err)
	}
}

func TestCleanupUpdateStagingGuards(t *testing.T) {
	tempRoot := t.TempDir()
	t.Setenv("TEMP", tempRoot)
	t.Setenv("TMP", tempRoot)
	t.Setenv("TMPDIR", tempRoot)

	staging := filepath.Join(tempRoot, "pwnbox-update-123")
	if err := os.MkdirAll(staging, 0o755); err != nil {
		t.Fatal(err)
	}
	cleanupUpdateStaging(filepath.Join(staging, "pwnbox.exe"))
	if !dirNotExist(staging) {
		t.Fatalf("应清理 %s 下的 pwnbox-update-* 暂存目录", tempRoot)
	}

	// 非 pwnbox-update-* 目录绝不能删
	other := filepath.Join(tempRoot, "keep-me")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	cleanupUpdateStaging(filepath.Join(other, "pwnbox.exe"))
	if dirNotExist(other) {
		t.Fatal("不能删除非 pwnbox-update-* 目录")
	}

	// 不在 %TEMP% 直接子级的同名目录也不能删
	outside := filepath.Join(t.TempDir(), "pwnbox-update-456")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	cleanupUpdateStaging(filepath.Join(outside, "pwnbox.exe"))
	if dirNotExist(outside) {
		t.Fatalf("不能删除临时目录 %s 之外的同名目录", tempRoot)
	}
}

func TestRunUpdateApplierWithHash(t *testing.T) {
	tempRoot := t.TempDir()
	t.Setenv("TEMP", tempRoot)
	t.Setenv("TMP", tempRoot)
	t.Setenv("TMPDIR", tempRoot)

	prevDialog := applierErrorDialog
	applierErrorDialog = false
	var launched string
	prevLaunch := launchUpdatedApp
	launchUpdatedApp = func(exePath, target string) { launched = exePath }
	t.Cleanup(func() {
		applierErrorDialog = prevDialog
		launchUpdatedApp = prevLaunch
	})

	target := filepath.Join(tempRoot, "install")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	exePath := filepath.Join(target, appExeName())
	if err := os.WriteFile(exePath, []byte("old-version"), 0o755); err != nil {
		t.Fatal(err)
	}

	writeStaging := func(content string) string {
		staging := filepath.Join(tempRoot, "pwnbox-update-777")
		if err := os.MkdirAll(staging, 0o755); err != nil {
			t.Fatal(err)
		}
		next := filepath.Join(staging, appExeName())
		if err := os.WriteFile(next, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		return next
	}
	goodSum, err := fileSHASum(writeStaging("new-version"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. 缺少 SHA256：拒绝替换
	if code := runUpdateApplierWithHash(writeStaging("new-version"), target, 0, ""); code != 1 {
		t.Fatalf("缺少 SHA256 应返回 1，实际 %d", code)
	}
	// 2. UAC 等待期间被篡改：拒绝替换，且原程序保持旧版
	if code := runUpdateApplierWithHash(writeStaging("tampered"), target, 0, goodSum); code != 1 {
		t.Fatalf("哈希不匹配应返回 1，实际 %d", code)
	}
	if raw, _ := os.ReadFile(exePath); string(raw) != "old-version" {
		t.Fatalf("校验失败时目标程序被改动: %q", raw)
	}
	if !dirNotExist(filepath.Join(tempRoot, "pwnbox-update-777")) {
		t.Fatal("失败后暂存目录也应被清理")
	}
	// 3. 更新源与目标相同：拒绝
	if code := runUpdateApplierWithHash(exePath, target, 0, goodSum); code != 1 {
		t.Fatalf("源与目标相同时应返回 1，实际 %d", code)
	}
	// 4. 正常替换：成功、清理暂存目录、拉起新版本
	if code := runUpdateApplierWithHash(writeStaging("new-version"), target, 0, goodSum); code != 0 {
		t.Fatalf("合法更新应返回 0，实际 %d", code)
	}
	if raw, _ := os.ReadFile(exePath); string(raw) != "new-version" {
		t.Fatalf("替换后内容不对: %q", raw)
	}
	if launched != exePath {
		t.Fatalf("未拉起新版本: launched=%q want %q", launched, exePath)
	}
	if !dirNotExist(filepath.Join(tempRoot, "pwnbox-update-777")) {
		t.Fatal("成功后暂存目录未清理")
	}
}

// parseWindowsCommandLineForTest 按 MSDN CommandLineToArgvW 规则解析命令行，
// 用于在测试中验证 quoteArg 的输出能被 Windows 正确还原。
func parseWindowsCommandLineForTest(cmd string) []string {
	var args []string
	i, n := 0, len(cmd)
	for i < n {
		for i < n && (cmd[i] == ' ' || cmd[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		var b strings.Builder
		inQuotes := false
		for i < n {
			c := cmd[i]
			if (c == ' ' || c == '\t') && !inQuotes {
				break
			}
			if c == '\\' {
				start := i
				for i < n && cmd[i] == '\\' {
					i++
				}
				count := i - start
				if i < n && cmd[i] == '"' {
					b.WriteString(strings.Repeat(`\`, count/2))
					if count%2 == 1 {
						b.WriteByte('"')
						i++
					}
				} else {
					b.WriteString(strings.Repeat(`\`, count))
				}
				continue
			}
			if c == '"' {
				inQuotes = !inQuotes
				i++
				continue
			}
			b.WriteByte(c)
			i++
		}
		args = append(args, b.String())
	}
	return args
}

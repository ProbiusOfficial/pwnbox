//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDarwinInPlaceUpdateDisabled(t *testing.T) {
	if darwinSupportsInPlaceUpdate() {
		t.Fatal("macOS 不应启用原地二进制自更新（会破坏 .app 代码签名）")
	}
}

func TestUpdateApplyArgsDarwinIgnored(t *testing.T) {
	from, target, waitPID := updateApplyArgs([]string{
		"pwnbox",
		"--apply-update-from=/tmp/next",
		"--apply-update-target=/Applications",
		"--apply-update-wait=1234",
	})
	if from != "" || target != "" || waitPID != 0 {
		t.Fatalf("darwin 不应解析 Windows 提权参数，得到 (%q, %q, %d)", from, target, waitPID)
	}
}

func TestRunUpdateApplierDarwinRejects(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "next")
	if err := os.WriteFile(from, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code := runUpdateApplier(from, dir, 0); code == 0 {
		t.Fatal("darwin runUpdateApplier 不应返回成功")
	}
	if data, err := os.ReadFile(from); err != nil || string(data) != "new" {
		t.Fatalf("runUpdateApplier 不应改动源文件: %q err=%v", data, err)
	}
}

func TestIsAppTranslocatedPath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"", false},
		{"/Applications/pwnbox.app", false},
		{"/Users/me/Downloads/pwnbox.app", false},
		{"/private/var/folders/rb/abc/T/AppTranslocation/8F3A/d/pwnbox.app", true},
		{"/var/folders/rb/abc/T/apptranslocation/8F3A/d/pwnbox.app/Contents/MacOS/pwnbox", true},
		{"/Users/me/AppTranslocationNotes/pwnbox.app", false},
	}
	for _, tc := range cases {
		if got := isAppTranslocatedPath(tc.path); got != tc.want {
			t.Errorf("isAppTranslocatedPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestApplyUpdateElevatedPreservesDownload(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	restore := userConfigDir
	userConfigDir = func() (string, error) { return filepath.Join(home, "Library", "Application Support"), nil }
	defer func() { userConfigDir = restore }()

	staging := t.TempDir()
	next := filepath.Join(staging, appExeName())
	payload := []byte("verified mach-o payload")
	if err := os.WriteFile(next, payload, 0o755); err != nil {
		t.Fatal(err)
	}

	err := applyUpdateElevated(next, "/Applications/pwnbox.app/Contents/MacOS")
	if err == nil {
		t.Fatal("只读安装目录下 applyUpdateElevated 应返回手动安装提示")
	}
	if !strings.Contains(err.Error(), "代码签名") {
		t.Fatalf("错误应说明 .app 代码签名原因，实际: %v", err)
	}

	// 模拟 update.go 返回前的 defer os.RemoveAll(staging)：转存后的文件必须仍然存在。
	if rmErr := os.RemoveAll(staging); rmErr != nil {
		t.Fatal(rmErr)
	}
	matches, globErr := filepath.Glob(filepath.Join(home, "Downloads", "pwnbox-update-*"))
	if globErr != nil || len(matches) != 1 {
		t.Fatalf("应在 ~/Downloads 保留一份更新文件，实际 %v (err=%v)", matches, globErr)
	}
	if !strings.Contains(err.Error(), matches[0]) {
		t.Fatalf("错误提示应包含真实保留路径 %s，实际: %v", matches[0], err)
	}
	got, readErr := os.ReadFile(matches[0])
	if readErr != nil || string(got) != string(payload) {
		t.Fatalf("保留文件内容不一致: %q err=%v", got, readErr)
	}
	if st, statErr := os.Stat(matches[0]); statErr != nil || st.Mode().Perm()&0o111 == 0 {
		t.Fatalf("保留文件应保留可执行权限: %v", statErr)
	}
}

func TestPreserveDarwinUpdateFallsBackToUserDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// 让 ~/Downloads 不可创建（同名普通文件占位），应回退到 Application Support/pwnbox/updates。
	if err := os.WriteFile(filepath.Join(home, "Downloads"), []byte("block"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(home, "Library", "Application Support")
	restore := userConfigDir
	userConfigDir = func() (string, error) { return cfgDir, nil }
	defer func() { userConfigDir = restore }()

	src := filepath.Join(t.TempDir(), "pwnbox")
	if err := os.WriteFile(src, []byte("payload"), 0o755); err != nil {
		t.Fatal(err)
	}
	dst, err := preserveDarwinUpdate(src)
	if err != nil {
		t.Fatalf("preserveDarwinUpdate 回退失败: %v", err)
	}
	wantDir := filepath.Join(cfgDir, "pwnbox", "updates")
	if !samePath(filepath.Dir(dst), wantDir) {
		t.Fatalf("回退目录 = %s, want %s", filepath.Dir(dst), wantDir)
	}
}

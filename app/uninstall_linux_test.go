//go:build linux

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func isolateLinuxSettings(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
}

func TestLinuxLooksLikePwnboxData(t *testing.T) {
	if looksLikePwnboxData("") {
		t.Fatal("空路径不应通过")
	}
	base := t.TempDir()
	if looksLikePwnboxData(filepath.Join(base, "missing")) {
		t.Fatal("不存在的目录不应通过")
	}
	empty := filepath.Join(base, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if looksLikePwnboxData(empty) {
		t.Fatal("空目录不应通过")
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if looksLikePwnboxData(file) {
		t.Fatal("普通文件不应通过")
	}

	marked := filepath.Join(base, "marked")
	if err := registerInstall(filepath.Join(base, "bin"), marked); err != nil {
		t.Fatalf("registerInstall: %v", err)
	}
	if !looksLikePwnboxData(marked) {
		t.Fatal("registerInstall 写入归属标记后应通过校验")
	}

	withInitramfs := filepath.Join(base, "with-initramfs")
	if err := os.MkdirAll(filepath.Join(withInitramfs, "initramfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !looksLikePwnboxData(withInitramfs) {
		t.Fatal("含 initramfs/ 的目录应通过校验")
	}
}

func TestLinuxRegisterInstallMarkerFormat(t *testing.T) {
	inst := filepath.Join(t.TempDir(), "pwnbox")
	data := filepath.Join(t.TempDir(), "data")
	if err := registerInstall(inst, data); err != nil {
		t.Fatalf("registerInstall: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(data, dataDirMarker))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Marker     string `json:"marker"`
		Version    string `json:"version"`
		DataDir    string `json:"dataDir"`
		InstallDir string `json:"installDir"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("归属标记应为合法 JSON: %v (%s)", err, raw)
	}
	if got.Marker != "pwnbox-data" || got.DataDir != data || got.InstallDir != inst || got.Version == "" {
		t.Fatalf("归属标记字段不符: %+v", got)
	}

	next := filepath.Join(t.TempDir(), "migrated")
	syncInstallRegistration(inst, next)
	if !looksLikePwnboxData(next) {
		t.Fatal("迁移数据目录后 syncInstallRegistration 应写入新标记")
	}
	if err := registerInstall(inst, ""); err != nil {
		t.Fatalf("空数据目录不应报错: %v", err)
	}
}

func TestLinuxUninstallPlan(t *testing.T) {
	t.Run("portable without settings", func(t *testing.T) {
		isolateLinuxSettings(t)
		plan := (&App{}).UninstallPlan()
		if !plan.Portable {
			t.Fatalf("没有设置记录时应为便携模式: %+v", plan)
		}
		if plan.Trusted || plan.Verified {
			t.Fatalf("未验证的默认目录不应标记为可信: %+v", plan)
		}
		if plan.InstallDir == "" || plan.DataDir == "" {
			t.Fatalf("应给出当前安装目录与候选数据目录: %+v", plan)
		}
	})

	t.Run("settings with ownership marker", func(t *testing.T) {
		isolateLinuxSettings(t)
		inst := installDir()
		data := filepath.Join(inst, "test-uninstall-data-"+strconv.Itoa(os.Getpid()))
		t.Cleanup(func() { _ = os.RemoveAll(data) })
		if err := saveSettings(appSettings{InstallDir: inst, DataDir: data}); err != nil {
			t.Fatal(err)
		}
		if err := registerInstall(inst, data); err != nil {
			t.Fatal(err)
		}
		plan := (&App{}).UninstallPlan()
		if plan.Portable {
			t.Fatalf("已有设置记录时不应再报便携模式: %+v", plan)
		}
		if plan.Source != "设置文件" || plan.DataDir != data {
			t.Fatalf("应读取设置文件里的数据目录: %+v", plan)
		}
		if !plan.Verified || !plan.Trusted {
			t.Fatalf("有归属标记的数据目录应通过校验: %+v", plan)
		}
		if !plan.DataInsideInstall {
			t.Fatalf("数据目录在安装目录内时应提示 DataInsideInstall: %+v", plan)
		}
	})
}

func TestLinuxIsInside(t *testing.T) {
	sep := string(os.PathSeparator)
	base := filepath.Join(sep, "opt", "pwnbox")
	cases := []struct {
		parent, child string
		want          bool
	}{
		{base, filepath.Join(base, "data"), true},
		{base + sep, base, true},
		{base, filepath.Join(sep, "opt", "pwnbox2", "data"), false},
		{filepath.Join(base, "data"), base, false},
		{base, filepath.Join(sep, "var", "lib", "pwnbox"), false},
		{"", base, false},
		{base, "", false},
	}
	for _, c := range cases {
		if got := isInside(c.parent, c.child); got != c.want {
			t.Errorf("isInside(%q, %q) = %v, want %v", c.parent, c.child, got, c.want)
		}
	}
}

func TestLinuxRunUninstallerNeverDeletesUnverifiedOrSharedDirs(t *testing.T) {
	isolateLinuxSettings(t)

	unverified := t.TempDir()
	keep := filepath.Join(unverified, "important.txt")
	if err := os.WriteFile(keep, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := (&App{}).RunUninstaller(unverified)
	if err == nil || !strings.Contains(err.Error(), dataDirMarker) {
		t.Fatalf("无归属标记的目录应被标记校验拦截: %v", err)
	}
	if _, serr := os.Stat(keep); serr != nil {
		t.Fatalf("校验失败时不得改动目录内容: %v", serr)
	}

	verified := t.TempDir()
	if err := registerInstall(installDir(), verified); err != nil {
		t.Fatal(err)
	}
	err = (&App{}).RunUninstaller(verified)
	if err == nil || !strings.Contains(err.Error(), "不自动卸载") {
		t.Fatalf("Linux 应明确返回手动卸载指引: %v", err)
	}
	if !looksLikePwnboxData(verified) {
		t.Fatal("返回手动卸载指引时不得删除数据目录")
	}
}

func TestLinuxHandleUninstallArgs(t *testing.T) {
	isolateLinuxSettings(t)
	if handled, code := handleUninstallArgs([]string{"pwnbox"}); handled || code != 0 {
		t.Fatalf("无参数不应拦截: (%v, %d)", handled, code)
	}
	if handled, _ := handleUninstallArgs([]string{"pwnbox", "--after-update=123"}); handled {
		t.Fatal("更新重启参数不应被当作卸载")
	}
	if handled, code := handleUninstallArgs([]string{"pwnbox", "--uninstall"}); !handled || code != 0 {
		t.Fatalf("--uninstall 应打印手动卸载指引并退出: (%v, %d)", handled, code)
	}
}

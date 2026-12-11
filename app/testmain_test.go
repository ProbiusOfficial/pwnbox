package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain 把组件根目录指到临时目录。
//
// 不这么做的话，跑一次 go test 就会把测试用的假清单（version 9.9.9、components: null）
// 写进真实的 <数据目录>\run\manifest.json —— 之后启动应用读缓存当成“清单有效但空”，
// 界面上就是「没有可用清单」。这不是推测：2026-12-11 22:02 的缓存里就是这份 fixture。
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "pwnbox-test-*")
	if err != nil {
		os.Exit(m.Run())
	}
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		os.Exit(1)
	}
	for key, value := range map[string]string{
		"HOME":            home,
		"USERPROFILE":     home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"APPDATA":         filepath.Join(home, "AppData", "Roaming"),
		"LOCALAPPDATA":    filepath.Join(home, "AppData", "Local"),
	} {
		_ = os.Setenv(key, value)
	}
	for _, key := range []string{
		"PWNBOX_RUNTIME", "PWNBOX_QEMU_DIR", "PWNBOX_QEMU_BIOS", "PWNBOX_PROXY",
		"PWNBOX_OFFLINE", "PWNBOX_UPDATE_URL", "HTTPS_PROXY", "https_proxy",
		"HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
	} {
		_ = os.Unsetenv(key)
	}

	restore := componentRoots
	componentRoots = func() (string, string) { return dir, dir }
	code := m.Run()
	componentRoots = restore
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

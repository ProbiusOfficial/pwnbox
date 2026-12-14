package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func isolateSettingsFiles(t *testing.T) {
	t.Helper()
	configDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("APPDATA", filepath.Join(configDir, "appdata"))
	portable := portableSettingsPath()
	old, oldErr := os.ReadFile(portable)
	_ = os.Remove(portable)
	t.Cleanup(func() {
		if oldErr == nil {
			_ = os.WriteFile(portable, old, 0o600)
		} else {
			_ = os.Remove(portable)
		}
	})
}

func TestUpdateSettingsInPreservesNonDirectoryFields(t *testing.T) {
	isolateSettingsFiles(t)
	installDir := t.TempDir()
	dataDir := filepath.Join(installDir, "data")
	want := appSettings{
		InstallDir:    filepath.Join(installDir, "old"),
		DataDir:       filepath.Join(installDir, "old-data"),
		ProxyMode:     proxyModeManual,
		ProxyHost:     "proxy.example",
		ProxyPort:     "8080",
		ProxyPassword: "secret",
		QemuDir:       filepath.Join(installDir, "qemu"),
		DaemonAddr:    "127.0.0.1:19735",
	}
	if err := writeSettingsFile(filepath.Join(installDir, "pwnbox-settings.json"), want); err != nil {
		t.Fatal(err)
	}
	if err := updateSettingsIn(installDir, func(next *appSettings) error {
		next.InstallDir = installDir
		next.DataDir = dataDir
		return nil
	}); err != nil {
		t.Fatalf("updateSettingsIn: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(installDir, "pwnbox-settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got appSettings
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.ProxyHost != want.ProxyHost || got.ProxyPort != want.ProxyPort || got.ProxyPassword != want.ProxyPassword || got.QemuDir != want.QemuDir || got.DaemonAddr != want.DaemonAddr {
		t.Fatalf("目录更新丢失了非目录字段: got=%+v want=%+v", got, want)
	}
	if !samePath(got.InstallDir, installDir) || !samePath(got.DataDir, dataDir) {
		t.Fatalf("目录字段未更新: got=%+v", got)
	}
}

func TestUpdateSettingsConcurrentReadModifyWrite(t *testing.T) {
	isolateSettingsFiles(t)
	if err := saveSettings(appSettings{}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs <- updateSettings(func(next *appSettings) error {
			next.ProxyHost = "proxy.example"
			return nil
		})
	}()
	go func() {
		defer wg.Done()
		errs <- updateSettings(func(next *appSettings) error {
			next.QemuDir = filepath.Join(t.TempDir(), "qemu")
			return nil
		})
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("updateSettings: %v", err)
		}
	}
	got := loadSettings()
	if got.ProxyHost != "proxy.example" || got.QemuDir == "" {
		t.Fatalf("并发 RMW 丢失字段: %+v", got)
	}
}

func TestProxyAndAdvancedSavesPreserveEachOther(t *testing.T) {
	isolateSettingsFiles(t)
	qemuDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(qemuDir, qemuBinaryName()), []byte("qemu"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := saveSettings(appSettings{
		ProxyHost: "proxy.example",
		ProxyPort: "8080",
	}); err != nil {
		t.Fatal(err)
	}
	if err := (&App{}).SaveAdvancedSettings(AdvancedSettingsView{QemuDir: qemuDir}); err != nil {
		t.Fatalf("SaveAdvancedSettings: %v", err)
	}
	if got := loadSettings(); got.ProxyHost != "proxy.example" || got.QemuDir != qemuDir {
		t.Fatalf("高级设置保存丢失字段: %+v", got)
	}
	if err := (&App{}).SaveProxySettings(ProxySettingsView{Mode: proxyModeDirect}); err != nil {
		t.Fatalf("SaveProxySettings: %v", err)
	}
	if got := loadSettings(); got.QemuDir != qemuDir {
		t.Fatalf("代理设置保存丢失高级字段: %+v", got)
	}
}

func TestUpdateSettingsInBackupCanRollback(t *testing.T) {
	isolateSettingsFiles(t)
	installDir := t.TempDir()
	path := filepath.Join(installDir, "pwnbox-settings.json")
	old := appSettings{ProxyHost: "old", InstallDir: filepath.Join(installDir, "old"), DataDir: filepath.Join(installDir, "old-data")}
	if err := writeSettingsFile(path, old); err != nil {
		t.Fatal(err)
	}
	tx := &pathTransaction{}
	if err := updateSettingsInWithBackup(installDir, tx, func(next *appSettings) error {
		next.ProxyHost = "new"
		next.InstallDir = installDir
		next.DataDir = filepath.Join(installDir, "data")
		return nil
	}); err != nil {
		t.Fatalf("updateSettingsInWithBackup: %v", err)
	}
	if err := tx.rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got appSettings
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.ProxyHost != old.ProxyHost || !samePath(got.InstallDir, old.InstallDir) {
		t.Fatalf("设置回滚结果 = %+v, want %+v", got, old)
	}
}

func TestManifestLoadFreezesCachePath(t *testing.T) {
	oldRoots := componentRoots
	rootA, rootB := t.TempDir(), t.TempDir()
	componentRoots = func() (string, string) { return rootA, rootA }
	t.Cleanup(func() {
		componentRoots = oldRoots
		resetManifestMemoryCache()
	})
	resetManifestMemoryCache()
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		_, _ = w.Write([]byte(`{"schema":3,"app":{"version":"9.9.9","asset":"pwnbox","sha256":"` + sum([]byte("x")) + `"}}`))
	}))
	defer server.Close()
	t.Setenv("PWNBOX_UPDATE_URL", server.URL+"/manifest.json")
	t.Setenv("PWNBOX_OFFLINE", "")

	result := make(chan error, 1)
	go func() {
		_, err := loadManifest()
		result <- err
	}()
	<-started
	componentRoots = func() (string, string) { return rootB, rootB }
	close(release)
	if err := <-result; err != nil {
		t.Fatalf("loadManifest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rootA, "run", "manifest.json")); err != nil {
		t.Fatalf("请求开始时的数据目录未写入缓存: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rootB, "run", "manifest.json")); !os.IsNotExist(err) {
		t.Fatalf("请求期间切换的数据目录不应写入缓存，err=%v", err)
	}
}

func TestProxySaveAdvancesManifestGeneration(t *testing.T) {
	isolateSettingsFiles(t)
	if err := saveSettings(appSettings{}); err != nil {
		t.Fatal(err)
	}
	before := manifestLoadKey()
	if err := (&App{}).SaveProxySettings(ProxySettingsView{Mode: proxyModeDirect}); err != nil {
		t.Fatalf("SaveProxySettings: %v", err)
	}
	after := manifestLoadKey()
	if before == after {
		t.Fatalf("保存代理后 manifest cache key 未切换: %q", before)
	}
	if strings.Contains(after, "proxy.example") || strings.Contains(after, "secret") {
		t.Fatalf("manifest cache key 泄露代理字段: %q", after)
	}
}

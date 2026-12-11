package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
)

func TestEmbeddedSnapshotDeclaresWindowsPlatforms(t *testing.T) {
	var snapshot struct {
		Schema   int `json:"schema"`
		Channels map[string]struct {
			Components []ManifestComponent `json:"components"`
		} `json:"channels"`
	}
	if err := json.Unmarshal(embeddedManifest, &snapshot); err != nil {
		t.Fatalf("解析内置快照: %v", err)
	}
	channel, ok := snapshot.Channels["windows-amd64"]
	if snapshot.Schema != 4 || !ok || len(channel.Components) != 4 {
		t.Fatalf("内置快照缺少 Windows channel: schema=%d channel=%v", snapshot.Schema, ok)
	}
	for _, component := range channel.Components {
		windows := false
		for _, platform := range component.Platforms {
			windows = windows || platform == "windows-amd64"
		}
		if !windows {
			t.Fatalf("组件 %s 未声明 Windows 平台: %+v", component.ID, component.Platforms)
		}
	}
}

func TestSchema4UsesExactChannelsAndPreservesRawChannelFields(t *testing.T) {
	raw := []byte(`{
		"schema":4,
		"generated":"2026-12-12T00:00:00Z",
		"app":{"version":"windows","asset":"pwnbox.exe"},
		"components":[{"id":"runtime","platforms":["windows-amd64"]}],
		"channels":{
			"linux-amd64":{"app":{"version":"linux","asset":"pwnbox-linux-amd64.tar.gz"},"components":[],"future":{"keep":true}},
			"linux_amd64":{"app":{"version":"alias","asset":"alias.bin"},"components":[]}
		}
	}`)
	var manifest ManifestV3
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("unmarshal schema 4: %v", err)
	}
	cached, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal schema 4: %v", err)
	}
	if !strings.Contains(string(cached), `"future":{"keep":true}`) {
		t.Fatalf("channel 扩展字段在 round-trip 中丢失：%s", cached)
	}

	env := updateManifestEnvelope{
		Schema:     4,
		App:        ManifestApp{Version: "windows", Asset: "pwnbox.exe"},
		Components: []ManifestComponent{{ID: "runtime", Version: "windows"}},
		Channels: map[string]updateManifestChannel{
			"linux-amd64": {App: ManifestApp{Version: "linux", Asset: "linux.tar.gz"}},
			"linux_amd64": {App: ManifestApp{Version: "alias", Asset: "alias.bin"}},
		},
	}
	if got := selectUpdateManifestChannelFor(env, "linux", "amd64"); got.App.Asset != "linux.tar.gz" {
		t.Fatalf("canonical channel 未命中：%+v", got.App)
	}
	if got := selectUpdateManifestChannelFor(env, "linux", "arm64"); got.App.Asset != "" || got.component("runtime") != nil {
		t.Fatalf("缺失 channel 不应回落顶层 app 或其它平台组件：%+v", got)
	}
	if got := selectUpdateManifestChannelFor(env, "windows", "amd64"); got.App.Asset != "pwnbox.exe" {
		t.Fatalf("Windows 顶层镜像fallback失效：%+v", got.App)
	}
}

func TestSchema4MissingChannelKeepsExplicitSharedComponents(t *testing.T) {
	env := updateManifestEnvelope{
		Schema: 4,
		Components: []ManifestComponent{
			{ID: "runtime", Platforms: []string{"windows-amd64"}},
			{ID: "kernel", Platforms: []string{"windows-amd64", "linux-arm64"}},
		},
		Channels: map[string]updateManifestChannel{},
	}
	got := selectUpdateManifestChannelFor(env, "linux", "arm64")
	runtimeComponent := got.componentForPlatform("runtime", "linux", "arm64")
	kernelComponent := got.componentForPlatform("kernel", "linux", "arm64")
	if got.App.Asset != "" || runtimeComponent != nil || kernelComponent == nil {
		t.Fatalf("shared fallback mismatch: app=%+v runtime=%+v kernel=%+v", got.App, runtimeComponent, kernelComponent)
	}
}

func TestLoadManifestCachesOriginalSchema4Channels(t *testing.T) {
	key := manifestChannelKey(goruntime.GOOS, goruntime.GOARCH)
	channels := map[string]any{
		key: map[string]any{
			"app":        map[string]any{"version": "1.0.0", "asset": "pwnbox.bin", "sha256": strings.Repeat("a", 64)},
			"components": []any{},
			"future":     map[string]any{"keep": true},
		},
	}
	if key != "windows-amd64" {
		channels["windows-amd64"] = map[string]any{
			"app":        map[string]any{"version": "windows", "asset": "pwnbox.exe"},
			"components": []any{},
		}
	}
	raw, err := json.Marshal(map[string]any{
		"schema": 4, "generated": "2026-12-12T00:00:00Z",
		"app":        map[string]any{"version": "windows", "asset": "pwnbox.exe"},
		"components": []any{}, "channels": channels,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/manifest.json" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	dir := t.TempDir()
	oldRoots := componentRoots
	componentRoots = func() (string, string) { return dir, dir }
	t.Cleanup(func() { componentRoots = oldRoots })
	t.Setenv("PWNBOX_UPDATE_URL", srv.URL+"/manifest.json")
	t.Setenv("PWNBOX_OFFLINE", "")

	if _, err := loadManifest(); err != nil {
		t.Fatalf("loadManifest: %v", err)
	}
	cached, err := os.ReadFile(filepath.Join(dir, "run", "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest cache: %v", err)
	}
	if !strings.Contains(string(cached), `"future":{"keep":true}`) || !strings.Contains(string(cached), `"windows-amd64"`) {
		t.Fatalf("缓存丢失原始 channels：%s", cached)
	}
}

func TestSchema4ComponentPlatformsAreStrict(t *testing.T) {
	manifest := ManifestV3{Schema: 4, Components: []ManifestComponent{
		{ID: "plugin", Version: "linux", Asset: "plugin-win64.zip", Platforms: []string{"linux-amd64"}},
		{ID: "plugin", Version: "wild", Platforms: []string{"linux-*"}},
		{ID: "asset-only", Version: "windows", Asset: "plugin-win64.zip"},
	}}
	if got := manifest.componentForPlatform("plugin", "linux", "amd64"); got == nil || got.Version != "linux" {
		t.Fatalf("精确平台未优先：%+v", got)
	}
	if got := manifest.componentForPlatform("plugin", "linux", "arm64"); got == nil || got.Version != "wild" {
		t.Fatalf("同 OS 通配平台未命中：%+v", got)
	}
	if got := manifest.componentForPlatform("asset-only", "windows", "amd64"); got != nil {
		t.Fatalf("schema 4 不应从资产文件名猜平台：%+v", got)
	}
}

func TestComponentActionsDistinguishBundledAndSystem(t *testing.T) {
	if got := componentAction(&ManifestComponent{ID: "runtime", Bundled: true}); got != "bundled" {
		t.Fatalf("bundled action = %q", got)
	}
	if got := componentAction(&ManifestComponent{ID: "qemu", Provider: "system"}); got != "system" {
		t.Fatalf("system action = %q", got)
	}
	if got := componentAction(&ManifestComponent{ID: "kernel", Asset: "kernel.zip"}); got != "download" {
		t.Fatalf("download action = %q", got)
	}
}

func TestArchiveUpdatesAreManual(t *testing.T) {
	for _, asset := range []string{"pwnbox-1.0.0-linux-amd64.tar.gz", "pwnbox-1.0.0-darwin-arm64.dmg"} {
		manifest := &ManifestV3{
			Schema:     4,
			channelKey: "linux-amd64",
			App:        ManifestApp{Version: "1.0.0", Asset: asset, Sha256: strings.Repeat("a", 64)},
		}
		if got := updateModeForManifest(manifest, "linux", "amd64"); got != updateModeManual {
			t.Errorf("%s mode = %q, want manual", asset, got)
		}
		if updateAppCanReplaceInPlace(manifest.App) {
			t.Errorf("%s archive should not be replaceable in place", asset)
		}
	}
}

func TestApplyArchiveUpdateDoesNotReplaceBareBinary(t *testing.T) {
	asset := fmt.Sprintf("pwnbox-9.9.9-%s-%s.tar.gz", goruntime.GOOS, goruntime.GOARCH)
	payload := []byte("archive payload")
	manifest := map[string]any{
		"schema": 3,
		"app": map[string]any{
			"version": "9.9.9",
			"asset":   asset,
			"size":    len(payload),
			"sha256":  sum(payload),
		},
	}
	manifestBody, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			_, _ = w.Write(manifestBody)
		case "/" + asset:
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("PWNBOX_UPDATE_URL", srv.URL+"/manifest.json")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))

	dir := t.TempDir()
	target := filepath.Join(dir, appExeName())
	old := []byte("old binary")
	if err := os.WriteFile(target, old, 0o755); err != nil {
		t.Fatal(err)
	}
	status := (&App{}).checkUpdateIn(dir)
	if !status.HasUpdate || status.UpdateMode != updateModeManual || status.CanAutoUpdate {
		t.Fatalf("归档 UpdateStatus 不明确：%+v", status)
	}
	if err = (&App{}).applyUpdateTo(dir, false); err != nil {
		t.Fatalf("归档更新应成功保存安装包：%v", err)
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil || string(got) != string(old) {
		t.Fatalf("归档更新不应替换裸程序：%q err=%v", got, readErr)
	}
	matches, globErr := filepath.Glob(filepath.Join(home, "Downloads", "pwnbox-update-*.tar.gz"))
	if globErr != nil || len(matches) != 1 {
		t.Fatalf("应保留 tar.gz 更新包，实际 %v err=%v", matches, globErr)
	}
}

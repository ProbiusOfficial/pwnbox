package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
)

// 缓存清单损坏（空组件 / 截断 / schema 不对）时必须继续往内置快照降级，
// 而不是把空清单当成“读取成功” —— 那会让界面只剩一句「没有可用清单」。
func TestLoadManifestFallsBackWhenCacheIsUnusable(t *testing.T) {
	cases := map[string]string{
		"空组件":     `{"schema":3,"components":[]}`,
		"截断JSON":  `{"schema":3,"components":[`,
		"旧schema": `{"schema":2,"components":[{"id":"runtime"}]}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			oldRoots := componentRoots
			componentRoots = func() (string, string) { return dir, dir }
			defer func() { componentRoots = oldRoots }()

			t.Setenv("PWNBOX_OFFLINE", "1") // 跳过联网，直接走缓存 → 内置
			if err := os.MkdirAll(filepath.Join(dir, "run"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "run", "manifest.json"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}

			m, err := loadManifest()
			if err != nil {
				t.Fatalf("应降级到内置快照，却返回错误: %v", err)
			}
			if m.Schema != 4 || len(m.Channels) == 0 {
				t.Fatalf("内置快照不是 schema 4 channels：schema=%d channels=%d", m.Schema, len(m.Channels))
			}
			if goruntime.GOOS == "windows" && goruntime.GOARCH == "amd64" && len(m.Components) != 4 {
				t.Fatalf("Windows 内置快照组件数 = %d，期望 4", len(m.Components))
			}
			if goruntime.GOOS != "windows" || goruntime.GOARCH != "amd64" {
				ids := []string{}
				for _, component := range m.Components {
					ids = append(ids, component.ID)
				}
				if strings.Join(ids, ",") != "kernel,image" {
					t.Fatalf("非 Windows 只应沿用共享 kernel/image：%v", ids)
				}
			}
			if got := manifestLastErrForTest(); got != "" {
				t.Fatalf("成功降级后不该留下错误信息，得到 %q", got)
			}
		})
	}
}

// 三级都失败时要留下可读原因，界面才能说明白。
func TestLoadManifestReportsReasonWhenAllTiersFail(t *testing.T) {
	dir := t.TempDir()
	oldRoots := componentRoots
	componentRoots = func() (string, string) { return dir, dir }
	defer func() { componentRoots = oldRoots }()
	t.Setenv("PWNBOX_OFFLINE", "1")

	oldEmbedded := embeddedManifest
	embeddedManifest = []byte(`{"schema":3,"components":[]}`)
	defer func() { embeddedManifest = oldEmbedded }()

	if _, err := loadManifest(); err == nil {
		t.Fatal("三级都不可用时必须报错")
	}
	if manifestLastErrForTest() == "" {
		t.Fatal("应记录失败原因")
	}
}

func TestCachedManifestKeepsPlatformMetadata(t *testing.T) {
	dir := t.TempDir()
	oldRoots := componentRoots
	componentRoots = func() (string, string) { return dir, dir }
	defer func() { componentRoots = oldRoots }()
	t.Setenv("PWNBOX_OFFLINE", "1")

	m := ManifestV3{Schema: 3, Components: []ManifestComponent{{
		ID: "plugin", Version: "1.0.0", Platforms: []string{"linux-amd64", "darwin-*"}, Bundled: true,
		Provider: "system", InstallHint: "install it with the host package manager",
	}}}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run", "manifest.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readCachedManifest()
	if err != nil {
		t.Fatalf("带平台字段的缓存清单应可读：%v", err)
	}
	if len(got.Components) != 1 || len(got.Components[0].Platforms) != 2 ||
		!got.Components[0].Bundled || got.Components[0].Provider != "system" {
		t.Fatalf("平台元数据丢失：%+v", got.Components)
	}
	if selected := got.componentForPlatform("plugin", "linux", "amd64"); selected == nil {
		t.Fatal("linux-amd64 变体应可匹配")
	}
}

func manifestLastErrForTest() string {
	manifestErrMu.Lock()
	defer manifestErrMu.Unlock()
	return manifestErr
}

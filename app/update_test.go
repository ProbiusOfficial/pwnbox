package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
)

// 样本由 Python bsdiff4 生成，确保测试覆盖真实补丁格式而不是自造的数据。
func TestApplyBSDiff(t *testing.T) {
	old, err := os.ReadFile("testdata/old.bin")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/new.bin")
	if err != nil {
		t.Fatal(err)
	}
	patch, err := os.ReadFile("testdata/old-to-new.bsdiff")
	if err != nil {
		t.Fatal(err)
	}

	got, err := applyBSDiff(old, patch)
	if err != nil {
		t.Fatalf("applyBSDiff: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("还原结果不一致：got %d 字节，want %d 字节", len(got), len(want))
	}
}

func TestApplyBSDiffRejectsGarbage(t *testing.T) {
	if _, err := applyBSDiff([]byte("abc"), []byte("not a patch at all, definitely too short")); err == nil {
		t.Fatal("短补丁应当报错")
	}
	bad := append([]byte("BSDIFF40"), bytes.Repeat([]byte{0xff}, 32)...)
	if _, err := applyBSDiff([]byte("abc"), bad); err == nil {
		t.Fatal("损坏的补丁头应当报错")
	}
}

func TestCompareVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.1.1", "0.1.0", 1},
		{"0.1.0", "0.1.0", 0},
		{"0.1.0", "0.1.1", -1},
		{"0.2.0", "0.10.0", -1},
		{"v0.1.1", "0.1.1", 0},
		{"0.1.0-dev", "0.1.0", -1},
		{"0.1.0", "0.1.0-dev", 1},
		{"0.1.0-dev", "0.1.1", -1},
	}
	for _, c := range cases {
		if got := compareVersion(c.a, c.b); got != c.want {
			t.Errorf("compareVersion(%q,%q)=%d，期望 %d", c.a, c.b, got, c.want)
		}
	}
}

func TestUpdateAssetMatchesPlatform(t *testing.T) {
	cases := []struct {
		name         string
		goos, goarch string
		want         bool
	}{
		{"pwnbox.exe", "windows", "amd64", true},
		{"pwnbox.exe", "linux", "amd64", false},
		{"pwnbox-1.0.0-win64.zip", "darwin", "arm64", false},
		{"pwnbox-1.0.0-darwin-arm64.dmg", "darwin", "arm64", true},
		{"pwnbox-1.0.0-darwin-amd64.dmg", "darwin", "arm64", false},
		{"pwnbox-1.0.0-linux-amd64.tar.gz", "linux", "amd64", true},
		{"pwnbox-1.0.0-linux-amd64.tar.gz", "linux", "arm64", false},
		{"pwnbox-1.0.0-linux-amd64.tar.gz", "darwin", "amd64", false},
		{"pwnbox-1.0.0-darwin-arm64.dmg?download=1", "darwin", "arm64", true},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/"+tc.goos+"/"+tc.goarch, func(t *testing.T) {
			if got := updateAssetMatchesPlatform(tc.name, tc.goos, tc.goarch); got != tc.want {
				t.Fatalf("updateAssetMatchesPlatform() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUpdatePatchPlatformBoundary(t *testing.T) {
	if updatePatchMatchesPlatform("pwnbox-1.0.0-win64.bsdiff", "linux", "amd64") {
		t.Fatal("Linux 不应使用 Windows 补丁")
	}
	if !updatePatchMatchesPlatform("pwnbox-1.0.0-linux-amd64.bsdiff", "linux", "amd64") {
		t.Fatal("Linux 应接受匹配平台的补丁")
	}
	if updatePatchMatchesPlatform("pwnbox-1.0.0-darwin-arm64.bsdiff", "darwin", "arm64") {
		t.Fatal("macOS 不应使用二进制差分补丁")
	}
}

func TestUpdateMetadataPlatformBoundary(t *testing.T) {
	if _, ok := updateMetadataMatchesPlatform(updatePlatformMetadata{Platforms: []string{"windows-amd64"}}, "linux", "amd64"); ok {
		t.Fatal("显式 Windows 元数据不应匹配 Linux")
	}
	if _, ok := updateMetadataMatchesPlatform(updatePlatformMetadata{Platforms: []string{"darwin-*"}}, "darwin", "arm64"); !ok {
		t.Fatal("darwin-* 元数据应匹配 macOS arm64")
	}
	if _, ok := updateMetadataMatchesPlatform(updatePlatformMetadata{Platforms: []string{"linux-amd64"}}, "linux", "arm64"); ok {
		t.Fatal("linux-amd64 元数据不应匹配 Linux arm64")
	}
}

func TestSelectUpdateManifestChannel(t *testing.T) {
	env := updateManifestEnvelope{
		Schema: 4,
		App:    ManifestApp{Version: "1.0.0", Asset: "pwnbox.exe"},
		Channels: map[string]updateManifestChannel{
			"linux-amd64": {
				App: ManifestApp{Version: "1.0.0", Asset: "pwnbox-1.0.0-linux-amd64.tar.gz"},
			},
		},
	}
	for _, tc := range []struct {
		goos, goarch, want string
	}{
		{"linux", "amd64", "pwnbox-1.0.0-linux-amd64.tar.gz"},
		{"darwin", "arm64", ""},
		{"windows", "amd64", "pwnbox.exe"},
		{"windows", "arm64", ""},
	} {
		got := selectUpdateManifestChannelFor(env, tc.goos, tc.goarch)
		if got.App.Asset != tc.want {
			t.Errorf("%s/%s selected asset = %q, want %q", tc.goos, tc.goarch, got.App.Asset, tc.want)
		}
	}
}

func TestManifestUnmarshalSelectsCurrentChannel(t *testing.T) {
	key := updateManifestChannelKey(goruntime.GOOS, goruntime.GOARCH)
	env := updateManifestEnvelope{
		Schema: 4,
		App:    ManifestApp{Version: "1.0.0", Asset: "legacy.exe"},
		Channels: map[string]updateManifestChannel{
			key: {App: ManifestApp{Version: "1.0.0", Asset: "current-platform"}},
		},
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	var got ManifestV3
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.App.Asset != "current-platform" {
		t.Fatalf("unmarshal selected asset = %q", got.App.Asset)
	}
	cached, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(cached, &envelope); err != nil {
		t.Fatal(err)
	}
	if _, ok := envelope["channels"]; !ok {
		t.Fatal("缓存清单应保留 channels 原始字段")
	}
}

func TestPreserveUpdateArtifactKeepsArchiveExtension(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	src := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(src, []byte("archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst, err := preserveUpdateArtifact(src, "pwnbox-1.0.0-linux-amd64.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(dst) != ".gz" || !strings.HasSuffix(dst, ".tar.gz") {
		t.Fatalf("保存路径丢失归档后缀：%s", dst)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "archive" {
		t.Fatalf("保存内容错误：%q err=%v", data, err)
	}
}

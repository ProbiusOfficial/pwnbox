package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
)

// 内置快照必须能被解析，并遵守 schema 4 的 Windows 镜像规则。
func TestEmbeddedManifest(t *testing.T) {
	m, err := parseEmbeddedManifest()
	if err != nil {
		t.Fatalf("内置清单解析失败：%v", err)
	}
	if m.Schema != 4 || len(m.Channels) == 0 {
		t.Fatalf("内置快照不是 schema 4 channels：schema=%d channels=%d", m.Schema, len(m.Channels))
	}
	if goruntime.GOOS == "windows" && goruntime.GOARCH == "amd64" {
		ids := []string{}
		for _, c := range m.Components {
			ids = append(ids, c.ID)
		}
		want := []string{"runtime", "qemu", "kernel", "image"}
		if strings.Join(ids, ",") != strings.Join(want, ",") {
			t.Fatalf("Windows 镜像组件列表不对：%v", ids)
		}
	} else {
		ids := []string{}
		for _, component := range m.Components {
			ids = append(ids, component.ID)
		}
		if strings.Join(ids, ",") != "kernel,image" {
			t.Fatalf("非 Windows 只应沿用共享 kernel/image：%v", ids)
		}
	}
	// 快照刻意不含 app 段，否则 exe 会引用自己的哈希（自我引用）。
	if m.App.Sha256 != "" || m.App.Version != "" {
		t.Fatalf("快照里不该有 app 段：%+v", m.App)
	}
}

// 用临时目录模拟「网络不好，手上有现成 zip」的场景。
func setupImportEnv(t *testing.T, m *ManifestV3) (installRoot, dataRoot string) {
	t.Helper()
	t.Setenv("PWNBOX_OFFLINE", "1")
	installRoot, dataRoot = t.TempDir(), t.TempDir()
	restore := componentRoots
	componentRoots = func() (string, string) { return installRoot, dataRoot }
	t.Cleanup(func() { componentRoots = restore })

	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dataRoot, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataRoot, "run", "manifest.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return installRoot, dataRoot
}

func zipWith(t *testing.T, entries map[string][]byte) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "comp.zip")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func sumOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestImportComponentZip(t *testing.T) {
	payload := []byte("pwnbox runtime stub")
	runtimePath := runtimeFileName()
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "runtime", Version: "1.0.0", Tier: 1, Required: true,
			Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
			Asset:     "pwnbox-runtime-1.0.0-" + goruntime.GOOS + "-" + goruntime.GOARCH + ".zip",
			Kind:      "zip", Target: "install",
			Files: []ManifestFile{{Path: runtimePath, Size: int64(len(payload)), Sha256: sumOf(payload)}},
		}},
	}
	installRoot, dataRoot := setupImportEnv(t, manifest)
	zipPath := zipWith(t, map[string][]byte{runtimePath: payload})

	app := &App{}
	note, err := app.ImportComponent("runtime", zipPath)
	if err != nil {
		t.Fatalf("导入失败：%v", err)
	}
	if note != "" {
		t.Fatalf("内容与清单一致时不应有警告，实际：%s", note)
	}

	got, err := os.ReadFile(filepath.Join(installRoot, runtimePath))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("落地文件不对：%v", err)
	}
	// 登记要写进 components.json，否则状态页永远显示未安装
	rec := loadComponentState()
	if r, ok := rec.Components["runtime"]; !ok || r.Version != "1.0.0" {
		t.Fatalf("没有登记：%+v", rec.Components)
	}
	if _, err := os.Stat(filepath.Join(dataRoot, "run", "components.json")); err != nil {
		t.Fatalf("状态文件没落盘：%v", err)
	}
}

// 包里的文件与清单对不上时要给出警告，但仍然装进去（别的版本也能用）。
func TestImportBundleVerifiesRuntimeBeforeInstall(t *testing.T) {
	official := []byte("official runtime")
	local := []byte("locally rebuilt runtime with different bytes")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "runtime", Version: "1.0.0", Tier: 1, Required: true,
			Asset: "runtime.zip", Kind: "zip", Target: "install",
			Files: []ManifestFile{{Path: runtimeFileName(), Size: int64(len(official)), Sha256: sumOf(official)}},
		}},
	}
	installRoot, dataRoot := setupImportEnv(t, manifest)
	bundle := zipWith(t, map[string][]byte{runtimeFileName(): local})

	note, err := (&App{}).ImportBundle(bundle)
	if err != nil {
		t.Fatalf("ImportBundle: %v", err)
	}
	if !strings.Contains(note, "runtime") || !strings.Contains(note, "不同") {
		t.Fatalf("应明确提示 runtime 构建不同，实际 %q", note)
	}
	got, err := os.ReadFile(filepath.Join(installRoot, runtimeFileName()))
	if err != nil || !bytes.Equal(got, local) {
		t.Fatalf("runtime 未正确安装: %v", err)
	}
	if rec := loadComponentState().Components["runtime"]; rec.Sha256 != "" {
		t.Fatalf("不同构建不应登记成官方 sha256: %+v", rec)
	}
	entries, err := os.ReadDir(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".bundle-import-") {
			t.Fatalf("暂存目录未清理: %s", entry.Name())
		}
	}
}

func TestImportComponentMismatchWarns(t *testing.T) {
	real := []byte("v1 content")
	other := []byte("v2 content, different length")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "kernel", Version: "6.12-lts-r1", Tier: 2, Required: true,
			Kind: "zip", Target: "data",
			Files: []ManifestFile{{Path: "kernels/vmlinuz", Size: int64(len(real)), Sha256: sumOf(real)}},
		}},
	}
	_, dataRoot := setupImportEnv(t, manifest)
	zipPath := zipWith(t, map[string][]byte{"kernels/vmlinuz": other})

	note, err := (&App{}).ImportComponent("kernel", zipPath)
	if err != nil {
		t.Fatalf("版本不同不该直接失败：%v", err)
	}
	if !strings.Contains(note, "不一致") {
		t.Fatalf("应当有版本不一致的警告，实际：%q", note)
	}
	if _, err := os.Stat(filepath.Join(dataRoot, "kernels", "vmlinuz")); err != nil {
		t.Fatalf("文件没落地：%v", err)
	}
}

func TestImportLegacyWindowsQEMURejectedOnUnix(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("仅验证 Unix 对旧 Windows QEMU 包的保护")
	}
	payload := []byte("qemu")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "qemu", Version: "1.0.0", Asset: "pwnbox-qemu-1.0.0-win64.zip",
			Kind: "zip", Target: "data",
			Files: []ManifestFile{
				{Path: "qemu/bin/qemu-system-x86_64.exe", Size: int64(len(payload)), Sha256: sumOf(payload)},
				{Path: "qemu/share/bios.bin", Size: 3, Sha256: sumOf([]byte("bio"))},
			},
		}},
	}
	_, dataRoot := setupImportEnv(t, manifest)
	zipPath := zipWith(t, map[string][]byte{
		"qemu/bin/qemu-system-x86_64.exe": payload,
		"qemu/share/bios.bin":             []byte("bio"),
	})
	if _, err := (&App{}).ImportComponent("qemu", zipPath); err == nil ||
		!strings.Contains(err.Error(), "Windows") {
		t.Fatalf("旧 win64 QEMU 包应在 Unix 拒绝，实际：%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dataRoot, "qemu")); !os.IsNotExist(statErr) {
		t.Fatalf("旧 win64 QEMU 不应落地，stat err=%v", statErr)
	}
}

func TestImportCurrentRuntimeRejectsWindowsContentOnUnix(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Unix 内容平台校验")
	}
	payload := []byte("native runtime")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "runtime", Version: "1.0.0", Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
			Kind: "zip", Target: "install",
			Files: []ManifestFile{{Path: runtimeFileName(), Size: int64(len(payload)), Sha256: sumOf(payload)}},
		}},
	}
	installRoot, _ := setupImportEnv(t, manifest)
	zipPath := zipWith(t, map[string][]byte{
		runtimeFileName():           payload,
		"runtime_windows_amd64.exe": []byte("wrong"),
	})
	if _, err := (&App{}).ImportComponent("runtime", zipPath); err == nil ||
		!strings.Contains(err.Error(), "平台") {
		t.Fatalf("当前平台 runtime 包混入 Windows 文件应拒绝，实际：%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(installRoot, runtimeFileName())); !os.IsNotExist(statErr) {
		t.Fatalf("内容校验失败前不应落地 runtime，stat err=%v", statErr)
	}
}

func TestImportComponentRejectsPlatformMismatch(t *testing.T) {
	payload := []byte("plugin for another host")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "plugin", Version: "1.0.0", Platforms: []string{differentComponentOS() + "-" + goruntime.GOARCH},
			Kind: "zip", Target: "data",
			Files: []ManifestFile{{Path: "plugins/plugin.bin", Size: int64(len(payload)), Sha256: sumOf(payload)}},
		}},
	}
	_, dataRoot := setupImportEnv(t, manifest)
	zipPath := zipWith(t, map[string][]byte{"plugins/plugin.bin": payload})

	_, err := (&App{}).ImportComponent("plugin", zipPath)
	if err == nil || (!strings.Contains(err.Error(), "平台") && !strings.Contains(err.Error(), "架构")) {
		t.Fatalf("错误平台包应被拒绝，实际：%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dataRoot, "plugins", "plugin.bin")); !os.IsNotExist(statErr) {
		t.Fatalf("错误平台包不应落地，stat err=%v", statErr)
	}
}

func TestImportSingleFilePluginUsesTarget(t *testing.T) {
	payload := []byte("single-file plugin")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "plugin", Version: "1.0.0", Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
			Kind: "file", Target: "install", Size: int64(len(payload)), Sha256: sumOf(payload),
			Files: []ManifestFile{{Path: "plugins/plugin.bin", Size: int64(len(payload)), Sha256: sumOf(payload)}},
		}},
	}
	installRoot, _ := setupImportEnv(t, manifest)
	source := filepath.Join(t.TempDir(), "plugin.bin")
	if err := os.WriteFile(source, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	note, err := (&App{}).ImportComponent("plugin", source)
	if err != nil || note != "" {
		t.Fatalf("单文件插件导入失败：note=%q err=%v", note, err)
	}
	got, err := os.ReadFile(filepath.Join(installRoot, "plugins", "plugin.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("单文件插件未按 target 落地：%v", err)
	}
}

func TestImportComponentRejectsInvalidManifestPath(t *testing.T) {
	payload := []byte("plugin")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "plugin", Version: "1.0.0", Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
			Kind: "zip", Target: "data",
			Files: []ManifestFile{{Path: "../plugins/plugin.bin", Size: int64(len(payload)), Sha256: sumOf(payload)}},
		}},
	}
	_, dataRoot := setupImportEnv(t, manifest)
	zipPath := zipWith(t, map[string][]byte{"plugins/plugin.bin": payload})

	_, err := (&App{}).ImportComponent("plugin", zipPath)
	if err == nil || !strings.Contains(err.Error(), "路径非法") {
		t.Fatalf("非法清单路径应被拒绝，实际：%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dataRoot, "plugins", "plugin.bin")); !os.IsNotExist(statErr) {
		t.Fatalf("非法路径包不应落地，stat err=%v", statErr)
	}
}

func TestImportBundleSkipsIncompatibleRuntime(t *testing.T) {
	payload := []byte("runtime for another host")
	wrongName := "runtime_windows_amd64.exe"
	if goruntime.GOOS == "windows" {
		wrongName = "runtime_linux_amd64"
	}
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "runtime", Version: "1.0.0", Platforms: []string{differentComponentOS() + "-" + goruntime.GOARCH},
			Kind: "zip", Target: "install",
			Files: []ManifestFile{{Path: wrongName, Size: int64(len(payload)), Sha256: sumOf(payload)}},
		}},
	}
	installRoot, _ := setupImportEnv(t, manifest)
	bundle := zipWith(t, map[string][]byte{wrongName: payload})

	note, err := (&App{}).ImportBundle(bundle)
	if err != nil {
		t.Fatalf("不兼容 runtime 应跳过：%v", err)
	}
	if !strings.Contains(note, "runtime") || !strings.Contains(note, "平台") {
		t.Fatalf("应提示 runtime 平台不适用，实际：%q", note)
	}
	if _, statErr := os.Stat(filepath.Join(installRoot, wrongName)); !os.IsNotExist(statErr) {
		t.Fatalf("不兼容 runtime 不应落地，stat err=%v", statErr)
	}
}

func TestImportBundleSkipsIncompatibleQEMU(t *testing.T) {
	payload := []byte("windows qemu stub")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "qemu", Version: "1.0.0", Platforms: []string{differentComponentOS() + "-" + goruntime.GOARCH},
			Kind: "zip", Target: "data",
			Files: []ManifestFile{{Path: "qemu/bin/qemu-system-x86_64.exe", Size: int64(len(payload)), Sha256: sumOf(payload)}},
		}},
	}
	_, dataRoot := setupImportEnv(t, manifest)
	bundle := zipWith(t, map[string][]byte{"qemu/bin/qemu-system-x86_64.exe": payload})

	note, err := (&App{}).ImportBundle(bundle)
	if err != nil {
		t.Fatalf("不兼容组件应跳过而不是破坏整包导入：%v", err)
	}
	if !strings.Contains(note, "平台") || !strings.Contains(note, "qemu") {
		t.Fatalf("应提示 qemu 平台不适用，实际：%q", note)
	}
	if _, statErr := os.Stat(filepath.Join(dataRoot, "qemu")); !os.IsNotExist(statErr) {
		t.Fatalf("不兼容 qemu 不应复制到数据目录，stat err=%v", statErr)
	}
}

func TestImportBundleHonorsPluginInstallTarget(t *testing.T) {
	payload := []byte("plugin binary")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "plugin", Version: "1.0.0", Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
			Kind: "zip", Target: "install",
			Files: []ManifestFile{{Path: "plugins/plugin.bin", Size: int64(len(payload)), Sha256: sumOf(payload)}},
		}},
	}
	installRoot, dataRoot := setupImportEnv(t, manifest)
	bundle := zipWith(t, map[string][]byte{"plugins/plugin.bin": payload})

	if _, err := (&App{}).ImportBundle(bundle); err != nil {
		t.Fatalf("ImportBundle: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(installRoot, "plugins", "plugin.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("install target 插件未正确落地：%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dataRoot, "plugins")); !os.IsNotExist(statErr) {
		t.Fatalf("install target 插件不应复制进数据目录，stat err=%v", statErr)
	}
}

func TestImportBundleSingleFilePlugin(t *testing.T) {
	payload := []byte("single-file plugin")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "plugin", Version: "1.0.0", Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
			Kind: "file", Target: "install",
			Files: []ManifestFile{{Path: "plugins/plugin.bin", Size: int64(len(payload)), Sha256: sumOf(payload)}},
		}},
	}
	installRoot, _ := setupImportEnv(t, manifest)
	bundle := zipWith(t, map[string][]byte{"plugins/plugin.bin": payload})

	if _, err := (&App{}).ImportBundle(bundle); err != nil {
		t.Fatalf("ImportBundle: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(installRoot, "plugins", "plugin.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("整包单文件插件未正确落地：%v", err)
	}
	if rec := loadComponentState().Components["plugin"]; rec.Version != "1.0.0" {
		t.Fatalf("整包单文件插件未登记：%+v", rec)
	}
}

func TestImportBundleSameSizeMismatchIsNotRecordedAsOfficial(t *testing.T) {
	official := []byte("abc")
	local := []byte("xyz")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "plugin", Version: "1.0.0", Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
			Kind: "file", Target: "data", Sha256: sumOf(official),
			Files: []ManifestFile{{Path: "plugins/plugin.bin", Size: int64(len(official)), Sha256: sumOf(official)}},
		}},
	}
	_, dataRoot := setupImportEnv(t, manifest)
	bundle := zipWith(t, map[string][]byte{"plugins/plugin.bin": local})

	note, err := (&App{}).ImportBundle(bundle)
	if err != nil {
		t.Fatalf("ImportBundle: %v", err)
	}
	if !strings.Contains(note, "不同") {
		t.Fatalf("同尺寸哈希差异也应提示，实际：%q", note)
	}
	if rec := loadComponentState().Components["plugin"]; rec.Sha256 != "" {
		t.Fatalf("不同内容不应登记官方哈希：%+v", rec)
	}
	got, err := os.ReadFile(filepath.Join(dataRoot, "plugins", "plugin.bin"))
	if err != nil || !bytes.Equal(got, local) {
		t.Fatalf("本地构建插件未落地：%v", err)
	}
}

func TestImportBundleRejectsTraversal(t *testing.T) {
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "kernel", Version: "1.0.0", Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
			Kind: "zip", Target: "data",
			Files: []ManifestFile{{Path: "kernels/vmlinuz", Size: 3, Sha256: sumOf([]byte("bad"))}},
		}},
	}
	_, dataRoot := setupImportEnv(t, manifest)
	bundle := zipWith(t, map[string][]byte{"../escape.txt": []byte("bad"), "kernels/vmlinuz": []byte("bad")})

	if _, err := (&App{}).ImportBundle(bundle); err == nil || !strings.Contains(err.Error(), "路径非法") {
		t.Fatalf("整包目录穿越应被拒绝，实际：%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dataRoot, "..", "escape.txt")); statErr == nil {
		t.Fatal("整包文件越过数据目录")
	}
}

// 缺文件必须报错，而不是留下一半。
func TestImportComponentMissingFile(t *testing.T) {
	qemuPath := filepath.ToSlash(filepath.Join("qemu", "bin", qemuBinaryName()))
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "qemu", Version: "8.2.0-r1", Tier: 2, Required: true,
			Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
			Kind:      "zip", Target: "data",
			Files: []ManifestFile{{Path: qemuPath, Size: 3, Sha256: sumOf([]byte("abc"))}},
		}},
	}
	_, dataRoot := setupImportEnv(t, manifest)
	oldPath := safeJoin(dataRoot, qemuPath)
	if err := os.MkdirAll(filepath.Dir(oldPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPath, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	zipPath := zipWith(t, map[string][]byte{"qemu/readme.txt": []byte("x")})

	_, err := (&App{}).ImportComponent("qemu", zipPath)
	if err == nil || !strings.Contains(err.Error(), "缺少") {
		t.Fatalf("缺文件应当报错，实际：%v", err)
	}
	if got, readErr := os.ReadFile(oldPath); readErr != nil || string(got) != "old" {
		t.Fatalf("校验失败不应留下半套新文件，旧文件=%q err=%v", got, readErr)
	}
}

// 压缩包里带 ../ 条目时，解压必须拒绝（远端/外部文件都不可信）。
func TestImportRejectsTraversal(t *testing.T) {
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "runtime", Version: "1.0.0", Kind: "zip", Target: "install",
			Files: []ManifestFile{{Path: "runtime_windows_amd64.exe", Size: 2, Sha256: sumOf([]byte("ok"))}},
		}},
	}
	installRoot, _ := setupImportEnv(t, manifest)
	zipPath := zipWith(t, map[string][]byte{
		"../../evil.exe":            []byte("pwn"),
		"runtime_windows_amd64.exe": []byte("ok"),
	})

	_, err := (&App{}).ImportComponent("runtime", zipPath)
	if err == nil {
		t.Fatal("带目录穿越的包应当被拒绝")
	}
	if _, statErr := os.Stat(filepath.Join(filepath.Dir(installRoot), "evil.exe")); statErr == nil {
		t.Fatal("文件被写到了安装目录之外")
	}
}

var _ = io.Discard

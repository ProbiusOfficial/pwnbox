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
	"strings"
	"testing"
)

// 内置快照必须能被解析，且带齐四个组件（离线首装靠它）。
func TestEmbeddedManifest(t *testing.T) {
	m, err := parseEmbeddedManifest()
	if err != nil {
		t.Fatalf("内置清单解析失败：%v", err)
	}
	ids := []string{}
	for _, c := range m.Components {
		ids = append(ids, c.ID)
	}
	want := []string{"runtime", "qemu", "kernel", "image"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("组件列表不对：%v", ids)
	}
	// 快照刻意不含 app 段，否则 exe 会引用自己的哈希（自我引用）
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
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "runtime", Version: "1.0.0", Tier: 1, Required: true,
			Asset: "pwnbox-runtime-1.0.0-win64.zip",
			Kind:  "zip", Target: "install",
			Files: []ManifestFile{{Path: "runtime_windows_amd64.exe", Size: int64(len(payload)), Sha256: sumOf(payload)}},
		}},
	}
	installRoot, dataRoot := setupImportEnv(t, manifest)
	zipPath := zipWith(t, map[string][]byte{"runtime_windows_amd64.exe": payload})

	app := &App{}
	note, err := app.ImportComponent("runtime", zipPath)
	if err != nil {
		t.Fatalf("导入失败：%v", err)
	}
	if note != "" {
		t.Fatalf("内容与清单一致时不应有警告，实际：%s", note)
	}

	got, err := os.ReadFile(filepath.Join(installRoot, "runtime_windows_amd64.exe"))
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

// 缺文件必须报错，而不是留下一半。
func TestImportComponentMissingFile(t *testing.T) {
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "qemu", Version: "8.2.0-r1", Tier: 2, Required: true,
			Kind: "zip", Target: "data",
			Files: []ManifestFile{{Path: "qemu/bin/qemu-system-x86_64.exe", Size: 3, Sha256: sumOf([]byte("abc"))}},
		}},
	}
	setupImportEnv(t, manifest)
	zipPath := zipWith(t, map[string][]byte{"qemu/readme.txt": []byte("x")})

	_, err := (&App{}).ImportComponent("qemu", zipPath)
	if err == nil || !strings.Contains(err.Error(), "缺少") {
		t.Fatalf("缺文件应当报错，实际：%v", err)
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

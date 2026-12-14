package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func bundledTestSum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func useBundledTestManifest(t *testing.T, manifest *ManifestV3) {
	t.Helper()
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	old := embeddedManifest
	embeddedManifest = raw
	t.Cleanup(func() { embeddedManifest = old })
}

func TestBundledPayloadRootForPlatformLayouts(t *testing.T) {
	macBundle := filepath.Join(t.TempDir(), "Pwnbox.app")
	macExe := filepath.Join(macBundle, "Contents", "MacOS", "pwnbox")
	if got, want := bundledPayloadRootFor("darwin", macExe), filepath.Join(macBundle, "Contents", "Resources", "payload"); got != want {
		t.Fatalf("macOS payload root = %q, want %q", got, want)
	}
	for _, goos := range []string{"windows", "linux"} {
		exe := filepath.Join(t.TempDir(), "bin", appExeNameFor(goos))
		if got, want := bundledPayloadRootFor(goos, exe), filepath.Dir(exe); got != want {
			t.Fatalf("%s payload root = %q, want %q", goos, got, want)
		}
	}
}

func TestMacCanonicalPayloadLayoutIsRecognized(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "Pwnbox.app")
	exe := filepath.Join(bundle, "Contents", "MacOS", "pwnbox")
	payloadDir := bundledPayloadRootFor("darwin", exe)
	qemuBin := filepath.Join(payloadDir, "qemu", "bin")
	qemuShare := filepath.Join(payloadDir, "qemu", "share", "qemu")
	if err := os.MkdirAll(qemuBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(qemuShare, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(payloadDir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(payloadDir, "assets", "pwnbox.oci.tar")
	if err := os.WriteFile(image, []byte("oci"), 0o644); err != nil {
		t.Fatal(err)
	}
	system := filepath.Join(qemuBin, qemuBinaryNameFor("darwin", desktopVMArch))
	imgTool := filepath.Join(qemuBin, qemuImageBinaryNameFor("darwin"))
	for path, body := range map[string][]byte{system: []byte("qemu"), imgTool: []byte("img")} {
		if err := os.WriteFile(path, body, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(qemuShare, "bios-256k.bin"), []byte("bios"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !hasBundledPayloadAt(payloadDir) {
		t.Fatalf("canonical Resources payload 未被识别: %s", payloadDir)
	}
	if got := bundledImagePath(payloadDir); got != image {
		t.Fatalf("canonical bundled image = %q, want %q", got, image)
	}
	if !bundledQEMUAtPayloadRootFor("darwin", exe) {
		t.Fatal("canonical Resources/payload/qemu 未触发 bundled 严格模式")
	}
	if goruntime.GOOS != "windows" {
		files, ok := bundledQEMUFilesForPayload("darwin", "arm64", exe)
		if !ok || files.System != system || files.Image != imgTool || files.BIOSDir != qemuShare {
			t.Fatalf("canonical bundled QEMU = %+v, ok=%v", files, ok)
		}
	}
}

func TestBundledImageManifestFileUsesFirstFileMetadata(t *testing.T) {
	payload := []byte("verified OCI image")
	manifest := &ManifestV3{Schema: 3, Components: []ManifestComponent{{
		ID: "image", Version: "test", Kind: "file", Target: "data/incoming",
		Size: 999, Sha256: bundledTestSum([]byte("component archive metadata is not used")),
		Files: []ManifestFile{{
			Path: "images/test.oci.tar", Size: int64(len(payload)), Sha256: bundledTestSum(payload),
		}},
	}}}
	expected, err := bundledImageManifestFile(manifest)
	if err != nil {
		t.Fatalf("bundledImageManifestFile: %v", err)
	}
	path := filepath.Join(t.TempDir(), "renamed-package.oci.tar")
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyBundledImageFile(path, expected); err != nil {
		t.Fatalf("files[0] 的 size+sha256 应通过校验: %v", err)
	}

	expected.Size++
	if err := verifyBundledImageFile(path, expected); err == nil || !strings.Contains(err.Error(), "大小") {
		t.Fatalf("大小不符应明确报错，实际: %v", err)
	}
	expected.Size--
	expected.Sha256 = bundledTestSum([]byte("different payload"))
	if err := verifyBundledImageFile(path, expected); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("SHA-256 不符应明确报错，实际: %v", err)
	}
}

func TestBundledImageManifestFileRejectsUnavailableMetadata(t *testing.T) {
	for name, manifest := range map[string]*ManifestV3{
		"nil":                nil,
		"no image component": {Schema: 3},
		"no files":           {Schema: 3, Components: []ManifestComponent{{ID: "image"}}},
		"no size": {Schema: 3, Components: []ManifestComponent{{
			ID: "image", Files: []ManifestFile{{Sha256: strings.Repeat("a", 64)}},
		}}},
		"no sha256": {Schema: 3, Components: []ManifestComponent{{
			ID: "image", Files: []ManifestFile{{Size: 1}},
		}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := bundledImageManifestFile(manifest); err == nil ||
				(!strings.Contains(err.Error(), "清单") && !strings.Contains(err.Error(), "image")) {
				t.Fatalf("不可用清单应明确报错，实际: %v", err)
			}
		})
	}
}

func TestSelectBundledImageFilePrefersEmbeddedSnapshot(t *testing.T) {
	embeddedPayload := []byte("metadata locked into the installer")
	onlinePayload := []byte("metadata from a later online manifest")
	embedded := &ManifestV3{Schema: 3, Components: []ManifestComponent{{
		ID: "image", Files: []ManifestFile{{
			Path: "embedded.oci.tar", Size: int64(len(embeddedPayload)), Sha256: bundledTestSum(embeddedPayload),
		}},
	}}}
	fallbackCalled := false
	got, err := selectBundledImageFile(embedded, nil, func() (*ManifestV3, error) {
		fallbackCalled = true
		return &ManifestV3{Schema: 3, Components: []ManifestComponent{{
			ID: "image", Files: []ManifestFile{{
				Path: "online.oci.tar", Size: int64(len(onlinePayload)), Sha256: bundledTestSum(onlinePayload),
			}},
		}}}, nil
	})
	if err != nil {
		t.Fatalf("selectBundledImageFile: %v", err)
	}
	if fallbackCalled {
		t.Fatal("内嵌快照有可用 image metadata 时不应读取在线/缓存清单")
	}
	if got.Size != int64(len(embeddedPayload)) || got.Sha256 != bundledTestSum(embeddedPayload) {
		t.Fatalf("应使用内嵌快照 metadata，实际 %+v", got)
	}
}

func TestSelectBundledImageFileFallsBackWhenEmbeddedUnavailable(t *testing.T) {
	fallbackPayload := []byte("fallback metadata")
	got, err := selectBundledImageFile(nil, os.ErrNotExist, func() (*ManifestV3, error) {
		return &ManifestV3{Schema: 3, Components: []ManifestComponent{{
			ID: "image", Files: []ManifestFile{{
				Path: "fallback.oci.tar", Size: int64(len(fallbackPayload)), Sha256: bundledTestSum(fallbackPayload),
			}},
		}}}, nil
	})
	if err != nil {
		t.Fatalf("内嵌清单不可用时回退失败: %v", err)
	}
	if got.Sha256 != bundledTestSum(fallbackPayload) {
		t.Fatalf("回退清单 metadata 未生效: %+v", got)
	}
}

func TestInstallBundledImageSkipsLegacyPayloadWithoutArchive(t *testing.T) {
	called := false
	didImport, err := NewApp().ensureInstallBundledImage(t.TempDir(), "127.0.0.1:1", "unused", func() {
		called = true
	})
	if err != nil {
		t.Fatalf("旧 payload 无镜像不应报错: %v", err)
	}
	if didImport || called {
		t.Fatalf("旧 payload 无镜像应跳过导入和 image 事件: didImport=%v event=%v", didImport, called)
	}
}

func TestSetImagePreferenceInUpdatesTargetAndMemory(t *testing.T) {
	dataDir := t.TempDir()
	app := NewApp()
	app.image = "legacy/data:old"
	if err := app.setImagePreferenceIn(dataDir, containerImg); err != nil {
		t.Fatalf("setImagePreferenceIn: %v", err)
	}
	if got := app.CurrentImage(); got != containerImg {
		t.Fatalf("内存镜像 = %q，期望 %q", got, containerImg)
	}
	data, err := os.ReadFile(filepath.Join(dataDir, "pwnbox-image"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != containerImg {
		t.Fatalf("目标偏好 = %q，期望 %q", data, containerImg)
	}
}

func TestEnsureBundledImageImportedVerifiesAndReimportsEveryTime(t *testing.T) {
	payload := []byte("complete OCI archive payload")
	manifest := &ManifestV3{Schema: 3, Components: []ManifestComponent{{
		ID: "image", Version: "test", Kind: "file", Target: "data/incoming",
		Files: []ManifestFile{{
			Path: "pwnbox-test.oci.tar", Size: int64(len(payload)), Sha256: bundledTestSum(payload),
		}},
	}}}
	useBundledTestManifest(t, manifest)
	setupImportEnv(t, manifest)

	source := t.TempDir()
	imagePath := filepath.Join(source, "assets", "pwnbox-test.oci.tar")
	if err := os.MkdirAll(filepath.Dir(imagePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imagePath, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	var gets, posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q", got)
		}
		switch r.URL.Path {
		case "/v1/images":
			gets.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "legacy", "tag": "old"})
		case "/v1/images/load":
			if got := r.URL.Query().Get("tag"); got != containerImg {
				t.Errorf("tag = %q, want fixed default %q", got, containerImg)
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read upload: %v", err)
			}
			if string(body) != string(payload) {
				t.Errorf("uploaded payload = %q", body)
			}
			posts.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"images": []map[string]any{{
				"name": "pwnbox/pwn", "tag": "ubuntu24", "digest": "sha256:test", "size": len(payload),
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	addr := strings.TrimPrefix(server.URL, "http://")

	app := NewApp()
	app.image = "legacy/data:old"
	for i := 0; i < 2; i++ {
		didImport, err := app.ensureBundledImageImported(source, addr, "test-token")
		if err != nil || !didImport {
			t.Fatalf("第 %d 次导入 didImport=%v err=%v", i+1, didImport, err)
		}
	}
	if posts.Load() != 2 {
		t.Fatalf("full 安装每次都应重新上传，上传次数 = %d", posts.Load())
	}
	if gets.Load() != 0 {
		t.Fatalf("full 安装不应按 tag 查询跳过，GET 次数 = %d", gets.Load())
	}
}

func TestEnsureBundledImageImportedDoesNotUploadMismatch(t *testing.T) {
	expected := []byte("official")
	manifest := &ManifestV3{Schema: 3, Components: []ManifestComponent{{
		ID: "image", Version: "test", Kind: "file", Target: "data/incoming",
		Files: []ManifestFile{{
			Path: "pwnbox-test.oci.tar", Size: int64(len(expected)), Sha256: bundledTestSum(expected),
		}},
	}}}
	useBundledTestManifest(t, manifest)
	setupImportEnv(t, manifest)

	source := t.TempDir()
	imagePath := filepath.Join(source, "assets", "pwnbox-test.oci.tar")
	if err := os.MkdirAll(filepath.Dir(imagePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imagePath, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}

	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/images/load" {
			posts.Add(1)
		}
	}))
	defer server.Close()

	_, err := NewApp().ensureBundledImageImported(source, strings.TrimPrefix(server.URL, "http://"), "test-token")
	if err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("损坏镜像应在导入前报错，实际: %v", err)
	}
	if posts.Load() != 0 {
		t.Fatalf("校验失败不应上传，上传次数 = %d", posts.Load())
	}
}

func TestBundledQEMUSearchDirsForUsesOnlyBundledLayers(t *testing.T) {
	envDir := filepath.Join("explicit", "bin")
	configDir := filepath.Join("config", "bin")
	dataDir := filepath.Join("data")
	payloadDir := filepath.Join("app", "Contents", "Resources", "payload")
	got := bundledQEMUSearchDirsFor(envDir, configDir, dataDir, payloadDir, "linux", "arm64")
	want := []string{
		envDir,
		configDir,
		filepath.Join(dataDir, "qemu", "bin"),
		filepath.Join(dataDir, "qemu", "linux_arm64", "bin"),
		filepath.Join(dataDir, "qemu"),
		filepath.Join(payloadDir, "qemu", "bin"),
		filepath.Join(payloadDir, "qemu", "linux_arm64", "bin"),
		filepath.Join(payloadDir, "qemu"),
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("bundled 搜索层不符:\n got: %v\nwant: %v", got, want)
	}
	for _, dir := range got {
		if dir == "/usr/bin" || dir == "/usr/local/bin" {
			t.Fatalf("bundled 搜索不应混入系统目录: %v", got)
		}
	}
}

func writeCompleteBundledQEMU(t *testing.T, root string) bundledQEMUFiles {
	t.Helper()
	binDir := filepath.Join(root, "qemu", "bin")
	biosDir := filepath.Join(root, "qemu", "share", "qemu")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(biosDir, 0o755); err != nil {
		t.Fatal(err)
	}
	system := filepath.Join(binDir, qemuBinaryNameFor(goruntime.GOOS, desktopVMArch))
	image := filepath.Join(binDir, qemuImageBinaryNameFor(goruntime.GOOS))
	if err := os.WriteFile(system, []byte("new-qemu"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(image, []byte("new-img"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(biosDir, "bios-256k.bin"), []byte("bios"), 0o644); err != nil {
		t.Fatal(err)
	}
	return bundledQEMUFiles{System: system, Image: image, BIOSDir: biosDir}
}

func TestRuntimeBundledQEMUPrefersCanonicalDataRoot(t *testing.T) {
	dataRoot := t.TempDir()
	legacyRoot := t.TempDir()
	want := writeCompleteBundledQEMU(t, dataRoot)
	_ = writeCompleteBundledQEMU(t, legacyRoot)
	exe := filepath.Join(legacyRoot, appExeName())
	got, ok := runtimeBundledQEMUFiles(dataRoot, exe)
	if !ok {
		t.Fatal("canonical data/qemu 应被识别为完整 QEMU")
	}
	if got.System != want.System || got.Image != want.Image || got.BIOSDir != want.BIOSDir {
		t.Fatalf("runtime QEMU = %+v, want canonical data files %+v", got, want)
	}
	if canonicalQEMURoot(dataRoot) != filepath.Join(dataRoot, "qemu") {
		t.Fatalf("canonical QEMU 根目录推导错误: %s", canonicalQEMURoot(dataRoot))
	}
	if got := fullInstallerQEMUDestination(dataRoot, false, ""); got != canonicalQEMURoot(dataRoot) {
		t.Fatalf("full installer QEMU 目的地 = %s, want data canonical root", got)
	}
	t.Setenv("PWNBOX_QEMU_DIR", "")
	t.Setenv("PWNBOX_QEMU_BIOS", "")
	env := buildRuntimeEnvFor(dataRoot, defaultDaemonAddr, appSettings{}, exe, nil)
	values := map[string]string{}
	for _, item := range env {
		if key, value, ok := strings.Cut(item, "="); ok {
			values[key] = value
		}
	}
	if got := values["PWNBOX_QEMU_DIR"]; got != filepath.Dir(want.System) {
		t.Fatalf("runtime PWNBOX_QEMU_DIR = %s, want upgraded data dir %s", got, filepath.Dir(want.System))
	}
	if got := values["PWNBOX_QEMU_BIOS"]; got != want.BIOSDir {
		t.Fatalf("runtime PWNBOX_QEMU_BIOS = %s, want %s", got, want.BIOSDir)
	}
	if got := values["PWNBOX_GUEST_ARCH"]; got != desktopVMArch {
		t.Fatalf("runtime PWNBOX_GUEST_ARCH = %s, want %s", got, desktopVMArch)
	}
	if err := os.Remove(want.Image); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(want.BIOSDir, "bios-256k.bin")); err != nil {
		t.Fatal(err)
	}
	if gotDir, _, ok := runtimeQEMUEnv(dataRoot, exe); !ok || gotDir != filepath.Dir(want.System) {
		t.Fatalf("partial canonical QEMU 应优先于旧目录: dir=%s ok=%v", gotDir, ok)
	}
	if err := os.RemoveAll(filepath.Join(dataRoot, "qemu")); err != nil {
		t.Fatal(err)
	}
	legacy, ok := runtimeBundledQEMUFiles(dataRoot, exe)
	if !ok || legacy.System != filepath.Join(legacyRoot, "qemu", "bin", qemuBinaryNameFor(goruntime.GOOS, desktopVMArch)) {
		t.Fatalf("旧 install/qemu 回退 = %+v, ok=%v", legacy, ok)
	}
}

func TestDaemonHealthyAtHomeRequiresMatchingHome(t *testing.T) {
	home := t.TempDir()
	other := t.TempDir()
	var reported atomic.Value
	reported.Store(other)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/health" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"home": reported.Load().(string)})
	}))
	defer server.Close()
	addr := strings.TrimPrefix(server.URL, "http://")
	if daemonHealthyAtHome(addr, "token", home) {
		t.Fatal("其它 PWNBOX_HOME 的 health 不应被复用")
	}
	reported.Store(home)
	if !daemonHealthyAtHome(addr, "token", home) {
		t.Fatal("匹配 PWNBOX_HOME 的 health 应复用")
	}
}

func TestBundledQEMURequiresSystemImageAndX86BIOS(t *testing.T) {
	goos := goruntime.GOOS
	root := t.TempDir()
	binDir := filepath.Join(root, "qemu", "bin")
	biosDir := filepath.Join(root, "qemu", "share", "qemu")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(biosDir, 0o755); err != nil {
		t.Fatal(err)
	}
	system := filepath.Join(binDir, qemuBinaryNameFor(goos, desktopVMArch))
	image := filepath.Join(binDir, qemuImageBinaryNameFor(goos))
	if err := os.WriteFile(system, []byte("qemu-system"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(biosDir, "bios-256k.bin"), []byte("bios"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := bundledQEMUFilesIn([]string{binDir}, nil, goos); ok {
		t.Fatal("缺 qemu-img 时 bundled QEMU 不应就绪")
	}
	if err := os.WriteFile(image, []byte("qemu-img"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(biosDir, "bios-256k.bin")); err != nil {
		t.Fatal(err)
	}
	if _, ok := bundledQEMUFilesIn([]string{binDir}, nil, goos); ok {
		t.Fatal("缺 x86 BIOS 时 bundled QEMU 不应就绪")
	}
	if err := os.WriteFile(filepath.Join(biosDir, "bios-256k.bin"), []byte("bios"), 0o644); err != nil {
		t.Fatal(err)
	}
	files, ok := bundledQEMUFilesIn([]string{binDir}, nil, goos)
	if !ok || files.System != system || files.Image != image || files.BIOSDir != biosDir {
		t.Fatalf("完整 bundled QEMU 未命中: files=%+v ok=%v", files, ok)
	}
}

func TestBundledQEMUStatusSlimPayloadFallsBackToSystemSearch(t *testing.T) {
	if !qemuBundledCheckRequired(true, true) || qemuBundledCheckRequired(true, false) || qemuBundledCheckRequired(false, true) {
		t.Fatal("full/slim QEMU 严格校验分流不正确")
	}
	exeDir := t.TempDir()
	exe := filepath.Join(exeDir, appExeName())
	systemDir := t.TempDir()
	systemQEMU := filepath.Join(systemDir, qemuBinaryName())
	if err := os.WriteFile(systemQEMU, []byte("system qemu"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_QEMU_DIR", systemDir)
	bundledProvider := &ManifestComponent{ID: "qemu", Bundled: true}
	if bundledQEMUAtExecutable(exe) {
		t.Fatal("瘦包测试不应有 canonical payload/qemu 目录")
	}
	if !componentExternallyAvailableForEXE(bundledProvider, exe) {
		t.Fatal("瘦包没有 canonical payload/qemu 时应回退 system 宽搜索")
	}
}

func TestBundledQEMUStatusIsNotSatisfiedByIncompleteQEMU(t *testing.T) {
	exeDir := t.TempDir()
	exe := filepath.Join(exeDir, appExeName())
	binDir := filepath.Join(exeDir, "qemu", "bin")
	biosDir := filepath.Join(exeDir, "qemu", "share", "qemu")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(biosDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, qemuBinaryName()), []byte("qemu-system"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_QEMU_DIR", "")

	systemProvider := &ManifestComponent{ID: "qemu", Provider: "system"}
	bundledProvider := &ManifestComponent{ID: "qemu", Bundled: true}
	if !componentExternallyAvailableForEXE(systemProvider, exe) {
		t.Fatal("system provider 应保持只要求 qemu-system 的宽搜索")
	}
	if componentExternallyAvailableForEXE(bundledProvider, exe) {
		t.Fatal("bundled provider 不应被只有 qemu-system 的安装冒充")
	}

	if err := os.WriteFile(filepath.Join(binDir, qemuImageBinaryNameFor(goruntime.GOOS)), []byte("qemu-img"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(biosDir, "bios-256k.bin"), []byte("bios"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !componentExternallyAvailableForEXE(bundledProvider, exe) {
		t.Fatal("canonical payload 中完整的 bundled QEMU 应就绪")
	}
}

func TestInstallProgressReservesImageTail(t *testing.T) {
	if got := installProgressDone(100, 100, true, "daemon"); got != 90 {
		t.Fatalf("有镜像时 daemon 进度 = %d，期望 90", got)
	}
	if got := installProgressDone(100, 100, true, "image"); got != 90 {
		t.Fatalf("有镜像时 image 起始进度 = %d，期望 90", got)
	}
	if got := installProgressDone(100, 100, true, "done"); got != 100 {
		t.Fatalf("完成阶段进度 = %d，期望 100", got)
	}
	if got := installProgressDone(100, 100, false, "daemon"); got != 100 {
		t.Fatalf("无镜像时进度 = %d，期望保持 100", got)
	}
}

func TestStartInstalledAppWaitsForMacOpenFailure(t *testing.T) {
	previous := macOpenCombinedOutput
	t.Cleanup(func() { macOpenCombinedOutput = previous })
	called := false
	macOpenCombinedOutput = func(cmd *exec.Cmd) ([]byte, error) {
		called = true
		if cmd.Path != "/usr/bin/open" {
			t.Errorf("命令 = %q，期望 /usr/bin/open", cmd.Path)
		}
		if len(cmd.Args) < 2 || cmd.Args[1] != "-n" {
			t.Errorf("open 参数 = %v", cmd.Args)
		}
		return []byte("launch failed"), errors.New("exit status 1")
	}
	err := startInstalledApp("/tmp/Pwnbox.app", "/tmp/Pwnbox.app", "/tmp/pwnbox", "/tmp", 123)
	if !called {
		t.Fatal("macOS 启动没有等待 open 命令")
	}
	if err == nil || !strings.Contains(err.Error(), "launch failed") {
		t.Fatalf("open 失败应返回带输出的错误，实际: %v", err)
	}
}

func TestFullDistributionReconcilesOnlineSlimQEMU(t *testing.T) {
	var exe string
	if goruntime.GOOS == "darwin" {
		exe = filepath.Join(t.TempDir(), "Pwnbox.app", "Contents", "MacOS", appExeName())
	} else {
		exe = filepath.Join(t.TempDir(), appExeName())
	}
	payload := bundledPayloadRootForCurrent(exe)
	writeCompleteBundledQEMU(t, payload)

	platform := manifestChannelKey(goruntime.GOOS, goruntime.GOARCH)
	useBundledTestManifest(t, &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "qemu", Version: "full-qemu", Kind: "bundled", Target: "data",
			Bundled: true, Platforms: []string{platform},
		}},
	})
	online := &ManifestV3{
		Schema: 4,
		Components: []ManifestComponent{{
			ID: "qemu", Version: "slim-qemu", Kind: "system", Target: "data",
			Provider: "system", Platforms: []string{platform},
		}},
	}
	got := reconcileManifestForEXE(online, exe)
	if len(got.Components) != 1 || got.Components[0].Version != "full-qemu" || !componentIsBundled(&got.Components[0]) {
		t.Fatalf("full distribution QEMU contract = %+v", got.Components)
	}
	if online.Components[0].Version != "slim-qemu" {
		t.Fatal("reconcile must not mutate the caller manifest")
	}
}

func TestExternalProviderRefreshesVariantRecord(t *testing.T) {
	dataRoot := t.TempDir()
	oldRoots := componentRoots
	componentRoots = func() (string, string) { return t.TempDir(), dataRoot }
	t.Cleanup(func() { componentRoots = oldRoots })

	qemuDir := t.TempDir()
	qemu := filepath.Join(qemuDir, qemuBinaryName())
	if err := os.WriteFile(qemu, []byte("qemu"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_QEMU_DIR", qemuDir)
	if err := saveComponentRecord(componentRecord{ID: "qemu", Version: "old-variant"}); err != nil {
		t.Fatal(err)
	}
	platform := manifestChannelKey(goruntime.GOOS, goruntime.GOARCH)
	m := &ManifestV3{Schema: 4, Components: []ManifestComponent{{
		ID: "qemu", Version: "current-variant", Kind: "system", Target: "data",
		Provider: "system", Platforms: []string{platform},
	}}}
	status := (&App{}).componentsStatusFromManifest(m)
	if len(status) != 1 || status[0].State != "ok" || status[0].Installed != "current-variant" {
		t.Fatalf("external provider status = %+v", status)
	}
	record := loadComponentState().Components["qemu"]
	if record.Version != "current-variant" {
		t.Fatalf("external provider record = %+v", record)
	}
}

func TestCombinedOutputAndCancelChecksContextBeforeCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	_, runErr, contextErr := combinedOutputAndCancel(ctx, cancel, cmd)
	if runErr != nil {
		t.Fatalf("helper command failed: %v", runErr)
	}
	if contextErr != nil {
		t.Fatalf("successful command recorded context error: %v", contextErr)
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("cancel was not called after context check: %v", ctx.Err())
	}
}

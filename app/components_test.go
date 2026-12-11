package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"
	"time"
)

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func zipOf(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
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
	return buf.Bytes()
}

// ---------- 路径安全 ----------

func TestSafeJoinBlocksTraversal(t *testing.T) {
	base := t.TempDir()
	bad := []string{
		"../evil.exe", "..\\evil.exe", "/etc/passwd", "a/../../evil", "",
		`C:\Windows\evil.exe`, "https://example.invalid/evil", "file:stream", "bad\x00name",
	}
	for _, p := range bad {
		if got := safeJoin(base, p); got != "" {
			t.Errorf("safeJoin(%q) 应当被拒绝，实际 %q", p, got)
		}
	}
	good := map[string]string{
		"qemu/bin/x.exe":    filepath.Join(base, "qemu", "bin", "x.exe"),
		"initramfs/a.img":   filepath.Join(base, "initramfs", "a.img"),
		"./kernels/vmlinuz": filepath.Join(base, "kernels", "vmlinuz"),
	}
	for in, want := range good {
		if got := safeJoin(base, in); got != want {
			t.Errorf("safeJoin(%q)=%q，期望 %q", in, got, want)
		}
	}
}

func differentComponentOS() string {
	if goruntime.GOOS == "windows" {
		return "linux"
	}
	return "windows"
}

func TestManifestComponentSelectsPlatformVariant(t *testing.T) {
	m := &ManifestV3{Components: []ManifestComponent{
		{ID: "runtime", Version: "legacy"},
		{ID: "runtime", Version: "windows", Platforms: []string{"windows-amd64"}},
		{ID: "runtime", Version: "mac", Platforms: []string{"darwin-*"}},
		{ID: "runtime", Version: "linux", Platforms: []string{"linux-amd64"}},
		{ID: "runtime", Version: "fallback", Platforms: []string{"*"}},
	}}
	for _, tc := range []struct {
		goos, goarch, want string
	}{
		{"windows", "amd64", "windows"},
		{"darwin", "arm64", "mac"},
		{"linux", "amd64", "linux"},
		{"freebsd", "amd64", "fallback"},
	} {
		t.Run(tc.goos+"-"+tc.goarch, func(t *testing.T) {
			got := m.componentForPlatform("runtime", tc.goos, tc.goarch)
			if got == nil || got.Version != tc.want {
				t.Fatalf("选中的组件 = %+v，期望版本 %s", got, tc.want)
			}
		})
	}
}

func TestManifestJSONPlatformFields(t *testing.T) {
	raw := []byte(`{"schema":3,"components":[{"id":"qemu","version":"1","platforms":["darwin-*","linux-amd64"],"provider":"system","installHint":"install QEMU"}]}`)
	var m ManifestV3
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("带平台字段的 schema 3 清单应向后兼容解析：%v", err)
	}
	if len(m.Components) != 1 || len(m.Components[0].Platforms) != 2 ||
		m.Components[0].Provider != "system" || m.Components[0].InstallHint != "install QEMU" {
		t.Fatalf("平台字段解析不完整：%+v", m.Components)
	}
	if got := m.componentForPlatform("qemu", "darwin", "arm64"); got == nil {
		t.Fatal("darwin-* 平台条目应可匹配")
	}
}

func TestManifestLegacyPlatformSemantics(t *testing.T) {
	legacyRuntime := &ManifestComponent{ID: "runtime"}
	if !componentMatchesPlatform(legacyRuntime, "windows", "amd64") {
		t.Fatal("无字段 runtime 应保持 legacy Windows/amd64 语义")
	}
	if componentMatchesPlatform(legacyRuntime, "windows", "arm64") ||
		componentMatchesPlatform(legacyRuntime, "darwin", "arm64") {
		t.Fatal("无字段 runtime 不应扩张到其他平台/架构")
	}
	for _, id := range []string{"kernel", "image"} {
		shared := &ManifestComponent{ID: id}
		if !componentMatchesPlatform(shared, "linux", "arm64") {
			t.Fatalf("无字段 %s 应继续作为主机无关的共享资产", id)
		}
	}
	emptyPlatforms := &ManifestComponent{ID: "runtime", Platforms: []string{}}
	if componentMatchesPlatform(emptyPlatforms, "windows", "amd64") {
		t.Fatal("显式空 platforms 不应回退成 legacy 清单")
	}
	platform := &ManifestComponent{ID: "runtime", Platforms: []string{"darwin-arm64"}}
	if !componentMatchesPlatform(platform, "darwin", "arm64") {
		t.Fatal("canonical darwin/arm64 平台应匹配")
	}
}

func TestUnzipRejectsExistingSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(base, "qemu")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	zipPath := filepath.Join(t.TempDir(), "bundle.zip")
	if err := os.WriteFile(zipPath, zipOf(t, map[string][]byte{"qemu/bin/payload": []byte("x")}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (&App{}).unzipInto(zipPath, base, "test", 0, 100); err == nil {
		t.Fatal("已有 symlink 指向根目录外时应当拒绝解压")
	}
	if _, err := os.Stat(filepath.Join(outside, "bin", "payload")); !os.IsNotExist(err) {
		t.Fatalf("payload escaped root, stat err=%v", err)
	}
}

// ---------- 应用更新（完整 exe / 补丁）----------

func newReleaseServer(t *testing.T, m ManifestV3, assets map[string][]byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(m)
	})
	for name, body := range assets {
		name := name
		mux.HandleFunc("/"+name, func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, name, time.Unix(0, 0), bytes.NewReader(body))
		})
	}
	return httptest.NewServer(mux)
}

func TestFetchComponentSelectsCurrentPlatformAsset(t *testing.T) {
	installRoot, dataRoot := t.TempDir(), t.TempDir()
	restore := componentRoots
	componentRoots = func() (string, string) { return installRoot, dataRoot }
	defer func() { componentRoots = restore }()

	payload := []byte("current-platform-plugin")
	blob := zipOf(t, map[string][]byte{"plugins/current.bin": payload})
	wrong := zipOf(t, map[string][]byte{"plugins/wrong.bin": []byte("wrong")})
	m := ManifestV3{
		Schema: 3,
		App:    ManifestApp{Version: "9.9.9", Asset: appExeName(), Size: 1, Sha256: sum([]byte("x"))},
		Components: []ManifestComponent{
			{ID: "plugin", Version: "wrong", Platforms: []string{differentComponentOS() + "-" + goruntime.GOARCH},
				Asset: "wrong.zip", Size: int64(len(wrong)), Sha256: sum(wrong), Kind: "zip", Target: "data",
				Files: []ManifestFile{{Path: "plugins/wrong.bin", Size: 5, Sha256: sum([]byte("wrong"))}}},
			{ID: "plugin", Version: "current", Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
				Asset: "current.zip", Size: int64(len(blob)), Sha256: sum(blob), Kind: "zip", Target: "data",
				Files: []ManifestFile{{Path: "plugins/current.bin", Size: int64(len(payload)), Sha256: sum(payload)}}},
		},
	}
	srv := newReleaseServer(t, m, map[string][]byte{"wrong.zip": wrong, "current.zip": blob})
	defer srv.Close()
	t.Setenv("PWNBOX_UPDATE_URL", srv.URL+"/manifest.json")

	if err := (&App{}).FetchComponent("plugin"); err != nil {
		t.Fatalf("FetchComponent: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dataRoot, "plugins", "current.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("当前平台组件未正确安装：%v", err)
	}
	if _, err := os.Stat(filepath.Join(dataRoot, "plugins", "wrong.bin")); !os.IsNotExist(err) {
		t.Fatalf("错误平台资产也被安装，stat err=%v", err)
	}
}

// 走差分补丁：只下补丁，用本机旧 exe 还原。
func TestApplyUpdateDelta(t *testing.T) {
	if goruntime.GOOS == "darwin" {
		t.Skip("macOS 更新通道使用整包替换，update.go 不使用 bsdiff")
	}
	dir := t.TempDir()
	oldExe, err := os.ReadFile("testdata/old.bin")
	if err != nil {
		t.Fatal(err)
	}
	newExe, err := os.ReadFile("testdata/new.bin")
	if err != nil {
		t.Fatal(err)
	}
	patch, err := os.ReadFile("testdata/old-to-new.bsdiff")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, appExeName()), oldExe, 0o755); err != nil {
		t.Fatal(err)
	}

	m := ManifestV3{
		Schema: 3,
		App: ManifestApp{
			Version: "9.9.9", Asset: appExeName(),
			Size: int64(len(newExe)), Sha256: sum(newExe),
			Patches: []ManifestPatch{{From: appVersion, Asset: "delta.bsdiff",
				Size: int64(len(patch)), Sha256: sum(patch)}},
		},
	}
	srv := newReleaseServer(t, m, map[string][]byte{"delta.bsdiff": patch})
	defer srv.Close()
	t.Setenv("PWNBOX_UPDATE_URL", srv.URL+"/manifest.json")

	a := &App{}
	st := a.checkUpdateIn(dir)
	if !st.HasUpdate || st.PatchAsset != "delta.bsdiff" {
		t.Fatalf("应当选中补丁，实际 hasUpdate=%v patch=%q", st.HasUpdate, st.PatchAsset)
	}
	if st.DownloadSize != int64(len(patch)) {
		t.Fatalf("下载体积应为补丁大小 %d，实际 %d", len(patch), st.DownloadSize)
	}

	if err := a.applyUpdateTo(dir, false); err != nil {
		t.Fatalf("applyUpdateTo: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, appExeName()))
	if !bytes.Equal(got, newExe) {
		t.Fatalf("更新后不一致：%d 字节 vs %d", len(got), len(newExe))
	}
	if _, err := os.Stat(filepath.Join(dir, ".update")); err == nil {
		t.Fatal("staging 应当被清理")
	}
}

// 补丁不可用（sha 对不上）时必须退回完整 exe，而不是把更新卡死。
func TestApplyUpdateFallsBackToFullExe(t *testing.T) {
	dir := t.TempDir()
	oldExe, _ := os.ReadFile("testdata/old.bin")
	newExe, _ := os.ReadFile("testdata/new.bin")
	if err := os.WriteFile(filepath.Join(dir, appExeName()), oldExe, 0o755); err != nil {
		t.Fatal(err)
	}

	m := ManifestV3{
		Schema: 3,
		App: ManifestApp{
			Version: "9.9.9", Asset: appExeName(),
			Size: int64(len(newExe)), Sha256: sum(newExe),
			Patches: []ManifestPatch{{From: appVersion, Asset: "bad.bsdiff",
				Size: 5, Sha256: sum([]byte("bad!!"))}},
		},
	}
	srv := newReleaseServer(t, m, map[string][]byte{
		"bad.bsdiff": []byte("bad!!"),
		appExeName(): newExe,
	})
	defer srv.Close()
	t.Setenv("PWNBOX_UPDATE_URL", srv.URL+"/manifest.json")

	a := &App{}
	if err := a.applyUpdateTo(dir, false); err != nil {
		t.Fatalf("应当退回完整 exe 并成功：%v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, appExeName()))
	if !bytes.Equal(got, newExe) {
		t.Fatal("退回完整 exe 后仍未更新")
	}
}

// ---------- 组件安装 ----------

func TestInstallZipComponent(t *testing.T) {
	installRoot := t.TempDir()
	dataRoot := t.TempDir()
	restore := componentRoots
	componentRoots = func() (string, string) { return installRoot, dataRoot }
	defer func() { componentRoots = restore }()

	qemuExe := []byte("fake-qemu-binary")
	cfg := []byte(`{"memory":2048}`)
	qemuPath := filepath.ToSlash(filepath.Join("qemu", "bin", qemuBinaryName()))
	blob := zipOf(t, map[string][]byte{
		qemuPath:            qemuExe,
		"qemu/etc/cfg.json": cfg,
	})
	comp := ManifestComponent{
		ID: "qemu", Version: "8.2.0-r1", Kind: "zip", Target: "data",
		Asset: "qemu.zip", Size: int64(len(blob)), Sha256: sum(blob),
		Files: []ManifestFile{
			{Path: qemuPath, Size: int64(len(qemuExe)), Sha256: sum(qemuExe)},
			{Path: "qemu/etc/cfg.json", Size: int64(len(cfg)), Sha256: sum(cfg)},
		},
	}

	// 直接把 zip 放到位，installComponent 会先校验 sha 再解压
	assetPath := filepath.Join(installRoot, "qemu.zip")
	if err := os.WriteFile(assetPath, blob, 0o644); err != nil {
		t.Fatal(err)
	}

	legacy := filepath.Join(dataRoot, "qemu", "share", "qemu", "bios.bin")
	if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte("duplicate"), 0o644); err != nil {
		t.Fatal(err)
	}

	a := &App{}
	if err := a.installComponent(&comp, assetPath); err != nil {
		t.Fatalf("installComponent: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dataRoot, filepath.FromSlash(qemuPath))); err != nil || !bytes.Equal(got, qemuExe) {
		t.Fatalf("qemu 文件未落地：%v", err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("旧版重复固件目录未清理：%v", err)
	}
	rec := loadComponentState().Components["qemu"]
	if rec.Version != "8.2.0-r1" {
		t.Fatalf("组件登记未写入，实际 %q", rec.Version)
	}
}

// 组件 zip 里塞了 ../ 时，必须整包拒绝，不能写到数据目录外面。
func TestInstallZipRejectsTraversal(t *testing.T) {
	installRoot := t.TempDir()
	dataRoot := t.TempDir()
	restore := componentRoots
	componentRoots = func() (string, string) { return installRoot, dataRoot }
	defer func() { componentRoots = restore }()

	evil := []byte("pwned")
	blob := zipOf(t, map[string][]byte{"../../evil.txt": evil})
	comp := ManifestComponent{
		ID: "qemu", Kind: "zip", Target: "data",
		Asset: "evil.zip", Size: int64(len(blob)), Sha256: sum(blob),
		Files: []ManifestFile{{Path: "evil.txt", Size: int64(len(evil)), Sha256: sum(evil)}},
	}
	assetPath := filepath.Join(installRoot, "evil.zip")
	if err := os.WriteFile(assetPath, blob, 0o644); err != nil {
		t.Fatal(err)
	}

	a := &App{}
	if err := a.installComponent(&comp, assetPath); err == nil {
		t.Fatal("目录穿越的组件包应当报错")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dataRoot), "evil.txt")); err == nil {
		t.Fatal("文件被写到了数据目录之外")
	}
}

// 断点续传：已有 .part 时只拉剩下的部分。
func TestFetchAssetResumes(t *testing.T) {
	payload := bytes.Repeat([]byte("pwnbox-"), 150000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "blob.bin", time.Unix(0, 0), bytes.NewReader(payload))
	}))
	defer srv.Close()
	t.Setenv("PWNBOX_UPDATE_URL", srv.URL+"/manifest.json")

	dst := filepath.Join(t.TempDir(), "blob.bin")
	if err := os.WriteFile(dst+".part", payload[:400000], 0o644); err != nil {
		t.Fatal(err)
	}

	if err := fetchAsset("blob.bin", dst, sum(payload), int64(len(payload)), nil); err != nil {
		t.Fatalf("fetchAsset: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("续传结果不对：%v，长度 %d/%d", err, len(got), len(payload))
	}
	if _, err := os.Stat(dst + ".part"); err == nil {
		t.Fatal(".part 应当被改名，不该残留")
	}
}

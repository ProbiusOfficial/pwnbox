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
	bad := []string{"../evil.exe", "..\\evil.exe", "/etc/passwd", "a/../../evil", ""}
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

// 走差分补丁：只下补丁，用本机旧 exe 还原。
func TestApplyUpdateDelta(t *testing.T) {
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
	blob := zipOf(t, map[string][]byte{
		"qemu/bin/qemu-system-x86_64.exe": qemuExe,
		"qemu/etc/cfg.json":               cfg,
	})
	comp := ManifestComponent{
		ID: "qemu", Version: "8.2.0-r1", Kind: "zip", Target: "data",
		Asset: "qemu.zip", Size: int64(len(blob)), Sha256: sum(blob),
		Files: []ManifestFile{
			{Path: "qemu/bin/qemu-system-x86_64.exe", Size: int64(len(qemuExe)), Sha256: sum(qemuExe)},
			{Path: "qemu/etc/cfg.json", Size: int64(len(cfg)), Sha256: sum(cfg)},
		},
	}

	// 直接把 zip 放到位，installComponent 会先校验 sha 再解压
	assetPath := filepath.Join(installRoot, "qemu.zip")
	if err := os.WriteFile(assetPath, blob, 0o644); err != nil {
		t.Fatal(err)
	}

	a := &App{}
	if err := a.installComponent(&comp, assetPath); err != nil {
		t.Fatalf("installComponent: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dataRoot, "qemu", "bin", "qemu-system-x86_64.exe")); err != nil || !bytes.Equal(got, qemuExe) {
		t.Fatalf("qemu 文件未落地：%v", err)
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

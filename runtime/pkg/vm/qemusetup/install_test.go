package qemusetup

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestQemuBinaryName(t *testing.T) {
	t.Setenv("PWNBOX_GUEST_ARCH", "")
	tests := []struct {
		arch string
		want string
	}{
		{"arm64", "qemu-system-aarch64"},
		{"amd64", "qemu-system-x86_64"},
		{"", ""}, // 取决于 runtime.GOARCH
	}

	for _, tt := range tests {
		got := qemuBinaryName(tt.arch)
		if tt.arch == "" {
			// 默认应该返回当前架构对应的二进制
			if runtime.GOARCH == "arm64" && got != "qemu-system-aarch64" {
				t.Errorf("default on arm64: expected qemu-system-aarch64, got %s", got)
			}
		} else if got != tt.want {
			t.Errorf("arch=%s: expected %s, got %s", tt.arch, tt.want, got)
		}
	}
}

func TestPackageManagerName(t *testing.T) {
	name := packageManagerName()
	if name == "" {
		t.Error("should return a non-empty string")
	}
	// 至少应该包含 "install" 或 "package"
	if len(name) < 5 {
		t.Errorf("suspiciously short: %s", name)
	}
}

func TestBottleURL(t *testing.T) {
	url := bottleURL()
	if url == "" {
		t.Skip("no prebuilt URL for this platform")
	}
	if len(url) < 20 {
		t.Errorf("suspiciously short URL: %s", url)
	}
}

func TestLocalBinDir(t *testing.T) {
	dir := localBinDir()
	if dir == "" {
		t.Error("should return a non-empty path")
	}
}

func TestBundledQEMUHasPriorityOverPath(t *testing.T) {
	bin := qemuBinaryName("amd64")
	bundleDir := t.TempDir()
	pathDir := t.TempDir()
	bundleBin := filepath.Join(bundleDir, bin)
	pathBin := filepath.Join(pathDir, bin)
	if err := os.WriteFile(bundleBin, []byte("bundle"), 0o755); err != nil {
		t.Fatalf("write bundle qemu: %v", err)
	}
	if err := os.WriteFile(pathBin, []byte("path"), 0o755); err != nil {
		t.Fatalf("write path qemu: %v", err)
	}

	t.Setenv("PWNBOX_QEMU_DIR", bundleDir)
	t.Setenv("PWNBOX_HOME", "")
	t.Setenv("PATH", pathDir)

	got, ok := tryFindQEMUBinary(bin)
	if !ok {
		t.Fatal("expected qemu to be found")
	}
	if got != bundleBin {
		t.Fatalf("expected bundled QEMU first, got %s want %s", got, bundleBin)
	}
}

func TestBundledQEMUInHomeQemuBin(t *testing.T) {
	// 回归：组件安装器把 QEMU 释放到 <PWNBOX_HOME>/qemu/bin（manifest 路径 qemu/bin/...），
	// 解析器曾经只找 <PWNBOX_HOME>/qemu/<goos>_<goarch>/bin，导致 Windows 便携版永远报
	// "qemu-system-x86_64 not found"。
	bin := qemuBinaryName("amd64")
	name := bin
	if runtime.GOOS == "windows" {
		name = bin + ".exe"
	}
	home := t.TempDir()
	binDir := filepath.Join(home, "qemu", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir qemu/bin: %v", err)
	}
	want := filepath.Join(binDir, name)
	if err := os.WriteFile(want, []byte("qemu"), 0o755); err != nil {
		t.Fatalf("write qemu: %v", err)
	}

	t.Setenv("PWNBOX_HOME", home)
	t.Setenv("PWNBOX_QEMU_DIR", "")
	t.Setenv("PATH", t.TempDir())

	got, ok := tryFindQEMUBinary(bin)
	if !ok {
		t.Fatal("expected qemu found under <PWNBOX_HOME>/qemu/bin")
	}
	if got != want {
		t.Fatalf("expected %s, got %s", want, got)
	}
}

func TestDownloadFileChecksHTTPStatusAndWritesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.Error(w, "missing", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("qemu"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	dest := filepath.Join(dir, "qemu.bin")
	if err := downloadFile(srv.URL+"/ok", dest); err != nil {
		t.Fatalf("downloadFile ok: %v", err)
	}
	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if string(data) != "qemu" {
		t.Fatalf("body=%q want qemu", data)
	}

	err = downloadFile(srv.URL+"/missing", filepath.Join(dir, "missing.bin"))
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("expected HTTP 404 error, got %v", err)
	}
}

func TestDownloadFileRejectsBadURL(t *testing.T) {
	if err := downloadFile("://bad-url", filepath.Join(t.TempDir(), "out")); err == nil {
		t.Fatal("expected bad URL error")
	}
}

func TestEnsureQEMU_AlreadyInstalled(t *testing.T) {
	dir := t.TempDir()
	name := qemuBinaryName("amd64")
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	want := filepath.Join(dir, name)
	if err := os.WriteFile(want, []byte("qemu"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_QEMU_DIR", dir)
	path, err := EnsureQEMU("amd64")
	if err != nil {
		t.Fatal(err)
	}
	if path != want {
		t.Fatalf("EnsureQEMU() = %q, want %q", path, want)
	}
}

func TestQemuBinaryNameNormalizesAliases(t *testing.T) {
	cases := map[string]string{
		"x86_64":      "qemu-system-x86_64",
		"linux/amd64": "qemu-system-x86_64",
		" AMD64 ":     "qemu-system-x86_64",
		"aarch64":     "qemu-system-aarch64",
		"linux/arm64": "qemu-system-aarch64",
	}
	for in, want := range cases {
		if got := qemuBinaryName(in); got != want {
			t.Errorf("qemuBinaryName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLocalBinQEMUPreferredOverPathAndValidated(t *testing.T) {
	home := t.TempDir()
	pathDir := t.TempDir()
	t.Setenv("PWNBOX_HOME", home)
	t.Setenv("PWNBOX_QEMU_DIR", "")
	t.Setenv("PATH", pathDir)

	bin := qemuBinaryName("amd64")
	exeName := bin
	if runtime.GOOS == "windows" {
		exeName += ".exe"
	}
	localExe := filepath.Join(home, "bin", exeName)
	pathExe := filepath.Join(pathDir, exeName)
	for _, p := range []string{localExe, pathExe} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	got, ok := tryFindQEMUBinary(bin)
	if !ok || got != localExe {
		t.Fatalf("应优先命中 ~/.helloctf/bin 中已安装的 QEMU: got=%q ok=%v want=%q", got, ok, localExe)
	}

	// 目录同名不能误判为可执行文件
	armBin := qemuBinaryName("arm64")
	armExe := armBin
	if runtime.GOOS == "windows" {
		armExe += ".exe"
	}
	if err := os.MkdirAll(filepath.Join(home, "bin", armExe), 0o755); err != nil {
		t.Fatal(err)
	}
	if p, _ := tryFindQEMUBinary(armBin); p == filepath.Join(home, "bin", armExe) {
		t.Fatalf("不应把目录当成 QEMU 可执行文件: %q", p)
	}

	// Unix 下不可执行文件不能命中
	if runtime.GOOS != "windows" {
		if err := os.Chmod(localExe, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(pathExe); err != nil {
			t.Fatal(err)
		}
		if p, _ := tryFindQEMUBinary(bin); p == localExe {
			t.Fatalf("0644 不可执行文件不应命中: %q", p)
		}
	}
}

func TestCopyExecutable(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	if err := os.WriteFile(src, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := copyExecutable(src, dst); err != nil {
		t.Fatalf("copyExecutable: %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "#!/bin/sh\n" {
		t.Fatalf("dst content = %q err=%v", data, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("dst mode = %o, want 755", info.Mode().Perm())
		}
	}
}

func TestResolveQEMUPathRejectsUnknownArchitecture(t *testing.T) {
	if _, err := ResolveQEMUPath("mips"); err == nil || !strings.Contains(err.Error(), "unsupported architecture") {
		t.Fatalf("ResolveQEMUPath(mips) error = %v", err)
	}
}

func TestPrebuiltComponentLockDarwinARM64ProvidesAMD64Guest(t *testing.T) {
	component, err := prebuiltComponentForPlatform("darwin", "arm64", "qemu-system-x86_64")
	if err != nil {
		t.Fatal(err)
	}
	if component.ReleaseTag != "component-qemu-darwin-arm64-v11.1.4-r1" ||
		component.Archive.Asset != "pwnbox-qemu-11.1.4-r1-darwin-arm64.zip" ||
		component.Archive.SHA256 != "c1af32ab49d96977bdd88ecaf2e53cec8cfdf55eaa5f9da34e1c0c645b741ef6" {
		t.Fatalf("unexpected Darwin/arm64 component lock: %+v", component)
	}
	wantURL := "https://github.com/ProbiusOfficial/pwnbox/releases/download/component-qemu-darwin-arm64-v11.1.4-r1/pwnbox-qemu-11.1.4-r1-darwin-arm64.zip"
	if got := prebuiltComponentURL(component); got != wantURL {
		t.Fatalf("component URL = %q, want %q", got, wantURL)
	}
	if _, err := prebuiltComponentForPlatform("darwin", "arm64", "qemu-system-aarch64"); err == nil || !strings.Contains(err.Error(), "x86_64 QEMU only") {
		t.Fatalf("unsupported arm64 guest error = %v", err)
	}
	if _, err := prebuiltComponentForPlatform("windows", "amd64", "qemu-system-x86_64"); err == nil || !strings.Contains(err.Error(), "unsupported prebuilt QEMU channel windows-amd64") {
		t.Fatalf("unsupported Windows channel error = %v", err)
	}
}

func writePrebuiltTestArchive(t *testing.T, path string, files map[string]struct {
	data []byte
	mode os.FileMode
}) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer := zip.NewWriter(file)
	for name, item := range files {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(item.mode)
		entry, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write(item.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallPrebuiltArchiveInstallsBinaryLibAndShare(t *testing.T) {
	home := t.TempDir()
	archive := filepath.Join(t.TempDir(), "component.zip")
	writePrebuiltTestArchive(t, archive, map[string]struct {
		data []byte
		mode os.FileMode
	}{
		"component-metadata.json":              {data: []byte(`{}`), mode: 0o644},
		"qemu/bin/qemu-system-x86_64":          {data: []byte("qemu"), mode: 0o755},
		"qemu/bin/qemu-img":                    {data: []byte("qemu-img"), mode: 0o755},
		"qemu/lib/libqemu-test.dylib":          {data: []byte("library"), mode: 0o644},
		"qemu/share/qemu/bios-256k.bin":        {data: []byte("bios"), mode: 0o644},
		"qemu/share/qemu/edk2-aarch64-code.fd": {data: []byte("uefi"), mode: 0o644},
		"qemu/share/licenses/qemu/LICENSE":     {data: []byte("license"), mode: 0o644},
	})

	component := prebuiltComponent{ComponentVersion: "test-r1", Platform: "darwin-arm64"}
	if err := installPrebuiltArchive(archive, component, home); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		"qemu/bin/qemu-system-x86_64",
		"qemu/bin/qemu-img",
		"qemu/lib/libqemu-test.dylib",
		"qemu/share/qemu/bios-256k.bin",
		"qemu/share/licenses/qemu/LICENSE",
	} {
		path := filepath.Join(home, filepath.FromSlash(rel))
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("installed component missing %s: %v", rel, err)
		}
	}
	qemu := filepath.Join(home, "qemu", "bin", "qemu-system-x86_64")
	if got := BIOSDirArgs(qemu); len(got) != 2 || got[1] != filepath.Join(home, "qemu", "share", "qemu") {
		t.Fatalf("installed QEMU BIOS args = %v", got)
	}
}

func TestQEMUInstallChoicesFollowCapabilities(t *testing.T) {
	choices := qemuInstallChoicesFor("brew install qemu", true, false)
	if len(choices) != 2 || choices[0].method != qemuInstallPackageManager || choices[1].method != qemuInstallPrebuilt {
		t.Fatalf("online choices = %+v", choices)
	}
	choices = qemuInstallChoicesFor("", true, false)
	if len(choices) != 1 || choices[0].method != qemuInstallPrebuilt {
		t.Fatalf("prebuilt-only choices = %+v", choices)
	}
	choices = qemuInstallChoicesFor("brew install qemu", false, false)
	if len(choices) != 1 || choices[0].method != qemuInstallPackageManager {
		t.Fatalf("package-only choices = %+v", choices)
	}
	if choices := qemuInstallChoicesFor("brew install qemu", true, true); len(choices) != 0 {
		t.Fatalf("offline choices = %+v, want none", choices)
	}
}

func TestPackageManagerOfflineDoesNotStartCommand(t *testing.T) {
	t.Setenv("PWNBOX_OFFLINE", "1")
	_, err := installViaPackageManager("qemu-system-x86_64")
	if err == nil || !strings.Contains(err.Error(), "PWNBOX_OFFLINE=1") {
		t.Fatalf("offline package manager error = %v", err)
	}
}

func TestEmbeddedQEMULockMatchesRepositoryLock(t *testing.T) {
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	repositoryLock := filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", "..", "..", "..", "scripts", "qemu-components.lock.json"))
	want, err := os.ReadFile(repositoryLock)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(prebuiltLockJSON, want) {
		t.Fatalf("embedded QEMU lock differs from %s", repositoryLock)
	}
}

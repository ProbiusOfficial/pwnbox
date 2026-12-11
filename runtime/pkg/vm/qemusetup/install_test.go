package qemusetup

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestQemuBinaryName(t *testing.T) {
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

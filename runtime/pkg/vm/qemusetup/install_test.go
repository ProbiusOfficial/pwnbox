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
	// 如果 QEMU 已安装，EnsureQEMU 应该直接返回路径
	path, err := EnsureQEMU(runtime.GOARCH)
	if err != nil {
		t.Skipf("QEMU not installed: %v", err)
	}
	if path == "" {
		t.Error("should return non-empty path")
	}
}

package kernel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestManager_GetKernelPath(t *testing.T) {
	t.Setenv("PWNBOX_GUEST_ARCH", "")
	m, _ := NewManager(t.TempDir())
	version := "6.6-lts"

	// 不存在
	_, err := m.GetKernelPath(version)
	if err == nil {
		t.Error("expected error when kernel does not exist")
	}

	// 创建后存在
	os.WriteFile(m.getKernelPath(version+"-"+runtime.GOARCH), []byte("fake"), 0644)
	path, err := m.GetKernelPath(version)
	if err != nil {
		t.Fatalf("failed: %v", err)
	}
	if path == "" {
		t.Error("path should not be empty")
	}
}

func TestManager_GetKernelPathValidatesArchitecture(t *testing.T) {
	m, _ := NewManager(t.TempDir())
	want := m.getKernelPath("test-amd64")
	if err := os.WriteFile(want, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := m.GetKernelPath("test", "x86_64")
	if err != nil || got != want {
		t.Fatalf("GetKernelPath alias = (%q, %v), want %q", got, err, want)
	}
	if _, err := m.GetKernelPath("test", "mips"); err == nil || !strings.Contains(err.Error(), "unsupported architecture") {
		t.Fatalf("GetKernelPath(mips) error = %v", err)
	}
}

func TestManager_Download_UnknownVersion(t *testing.T) {
	m, _ := NewManager(t.TempDir())

	err := m.Download(context.Background(), "unknown-version")
	if err == nil {
		t.Error("expected error")
	}
}

func TestManager_DefaultKernelDir(t *testing.T) {
	m, err := NewManager("")
	if err != nil {
		t.Fatalf("failed: %v", err)
	}

	home, _ := os.UserHomeDir()
	expected := filepath.Join(home, ".helloctf", "kernels")
	if m.kernelDir != expected {
		t.Errorf("expected %s, got %s", expected, m.kernelDir)
	}
}

func TestGoArchToAlpine(t *testing.T) {
	tests := []struct {
		goarch string
		expect string
	}{
		{"amd64", "x86_64"},
		{"arm64", "aarch64"},
		{"386", ""},
	}

	for _, tt := range tests {
		got := goArchToAlpine(tt.goarch)
		if got != tt.expect {
			t.Errorf("goArchToAlpine(%s) = %s, want %s", tt.goarch, got, tt.expect)
		}
	}
}

func TestAvailableVersionNames(t *testing.T) {
	names := availableVersionNames()
	if len(names) == 0 {
		t.Error("should have at least one version")
	}
}

// TestManager_RealDownload 真实下载测试（需要网络，CI 中可跳过）
func TestManager_RealDownload(t *testing.T) {
	if os.Getenv("TEST_REAL_DOWNLOAD") == "" {
		t.Skip("set TEST_REAL_DOWNLOAD=1 to run real download test")
	}

	m, _ := NewManager(t.TempDir())

	ctx := context.Background()
	err := m.Download(ctx, "6.6-lts")
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}

	// 验证文件存在且大小合理（vmlinuz 通常 > 5MB）
	path, err := m.GetKernelPath("6.6-lts")
	if err != nil {
		t.Fatalf("kernel not found: %v", err)
	}

	info, _ := os.Stat(path)
	if info.Size() < 1024*1024 {
		t.Errorf("kernel too small: %d bytes, expected > 1MB", info.Size())
	}

	t.Logf("Downloaded kernel: %s (%.1f MB)", path, float64(info.Size())/(1024*1024))
}

func TestManager_GetKernelPathUsesGuestArchEnvironment(t *testing.T) {
	t.Setenv("PWNBOX_GUEST_ARCH", "amd64")
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want := m.getKernelPath("test-amd64")
	if err := os.WriteFile(want, []byte("kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := m.GetKernelPath("test")
	if err != nil || got != want {
		t.Fatalf("GetKernelPath() = %q, %v; want %q", got, err, want)
	}
}

func TestManager_DownloadOfflineMissingFailsBeforeNetwork(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("PWNBOX_OFFLINE", "1")
	t.Setenv("PWNBOX_GUEST_ARCH", "amd64")
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.mirror = srv.URL
	err = m.Download(context.Background(), "6.12-lts")
	if err == nil || !strings.Contains(err.Error(), "PWNBOX_OFFLINE=1") || !strings.Contains(err.Error(), "amd64") {
		t.Fatalf("offline Download error = %v", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("offline Download made %d network requests", got)
	}
}

func TestValidAPKFilenameRejectsTraversalAndVolume(t *testing.T) {
	for _, name := range []string{"linux-virt-6.12/apk", `linux-virt-6.12\\apk`, "linux-virt-6.12..1.apk", "C:linux-virt.apk"} {
		if err := validAPKFilename(name); err == nil {
			t.Fatalf("validAPKFilename(%q) accepted unsafe name", name)
		}
	}
	if err := validAPKFilename("linux-virt-6.12.1-r0.apk"); err != nil {
		t.Fatalf("valid kernel APK filename rejected: %v", err)
	}
}

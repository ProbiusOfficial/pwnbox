package rootfs

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAlpineVersion(t *testing.T) {
	tests := []struct {
		kernel                          string
		wantKernel, wantPkg, wantRootfs string
	}{
		{"6.18-lts", "v3.23", "v3.23", "v3.23"},
		{"6.12-lts", "v3.22", "v3.22", "v3.22"},
		{"6.12-lts-v3.21", "v3.21", "v3.21", "v3.21"},
		{"6.6-lts-v3.20", "v3.20", "v3.20", "v3.20"},
		{"6.6-lts", "v3.19", "v3.21", "v3.19"},
		{"6.6.117", "v3.19", "v3.21", "v3.19"},
		{"6.1-lts", "v3.18", "v3.21", "v3.18"},
		{"5.15-lts", "v3.17", "v3.21", "v3.17"},
	}

	for _, tt := range tests {
		k, p, r := alpineVersion(tt.kernel)
		if k != tt.wantKernel || p != tt.wantPkg || r != tt.wantRootfs {
			t.Errorf("alpineVersion(%s) = (%s,%s,%s), want (%s,%s,%s)",
				tt.kernel, k, p, r, tt.wantKernel, tt.wantPkg, tt.wantRootfs)
		}
	}
}

func TestAlpineArch(t *testing.T) {
	for input, want := range map[string]string{
		"arm64":   "aarch64",
		"aarch64": "aarch64",
		"amd64":   "x86_64",
		"x86_64":  "x86_64",
		"mips":    "",
	} {
		if got := alpineArch(input); got != want {
			t.Errorf("alpineArch(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestBuildRejectsUnknownArchitectureBeforeNetwork(t *testing.T) {
	err := Build(&BuildConfig{Arch: "mips", GuestAgentBin: []byte("agent"), OutputPath: filepath.Join(t.TempDir(), "initramfs.img")})
	if err == nil || !strings.Contains(err.Error(), "unsupported architecture") {
		t.Fatalf("Build(mips) error = %v", err)
	}
}

func TestBuild_NoAgent(t *testing.T) {
	cfg := &BuildConfig{
		Arch:          runtime.GOARCH,
		KernelVersion: "6.6-lts",
		GuestAgentBin: nil,
		OutputPath:    "/tmp/test.img",
	}
	err := Build(cfg)
	if err == nil {
		t.Error("should fail without guest-agent binary")
	}
}

func TestBuild_CacheHit(t *testing.T) {
	// 创建一个假的 initramfs 文件
	tmpFile := t.TempDir() + "/initramfs.img"
	if err := writeTestFile(tmpFile, "fake"); err != nil {
		t.Fatal(err)
	}
	cfg := &BuildConfig{
		Arch:          runtime.GOARCH,
		KernelVersion: "6.6-lts",
		GuestAgentBin: []byte("fake"),
		OutputPath:    tmpFile,
		ForceRebuild:  false,
	}
	stamp, err := json.Marshal(newInitramfsBuildStamp(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if err := writeTestFile(initramfsStampPath(tmpFile), string(stamp)); err != nil {
		t.Fatal(err)
	}

	// 应该跳过构建（缓存命中）
	err = Build(cfg)
	if err != nil {
		t.Errorf("cache hit should not error: %v", err)
	}
}

func TestBuild_CacheMissWhenStampMissing(t *testing.T) {
	tmpFile := t.TempDir() + "/initramfs.img"
	if err := writeTestFile(tmpFile, "fake"); err != nil {
		t.Fatal(err)
	}

	cfg := &BuildConfig{
		Arch:          runtime.GOARCH,
		KernelVersion: "6.6-lts",
		GuestAgentBin: nil,
		OutputPath:    tmpFile,
		ForceRebuild:  false,
	}
	err := Build(cfg)
	if err == nil {
		t.Fatal("expected rebuild path to validate guest-agent")
	}
	if !strings.Contains(err.Error(), "guest-agent binary not provided") {
		t.Fatalf("error=%v, want guest-agent validation", err)
	}
}

func TestNeededModulesIncludesTCPMatch(t *testing.T) {
	for _, mod := range neededModules {
		if mod == "net/netfilter/xt_tcpudp.ko.gz" {
			return
		}
	}
	t.Fatal("neededModules must include xt_tcpudp for iptables -p tcp --dport")
}

func TestNeededModulesIncludesQEMUFwCfg(t *testing.T) {
	for _, mod := range neededModules {
		if mod == "drivers/firmware/qemu_fw_cfg.ko.gz" {
			return
		}
	}
	t.Fatal("neededModules must include qemu_fw_cfg for fw_cfg sysfs agent token")
}

func TestNeededModulesUseNFTIptables(t *testing.T) {
	mods := make(map[string]bool, len(neededModules))
	for _, mod := range neededModules {
		mods[mod] = true
	}
	for _, mod := range []string{
		"net/ipv4/netfilter/ip_tables.ko.gz",
		"net/ipv4/netfilter/iptable_nat.ko.gz",
		"net/ipv4/netfilter/iptable_filter.ko.gz",
		"net/ipv6/netfilter/ip6_tables.ko.gz",
	} {
		if mods[mod] {
			t.Fatalf("legacy iptables module should not be required: %s", mod)
		}
	}
	for _, mod := range []string{
		"net/netfilter/nf_tables.ko.gz",
		"net/netfilter/nfnetlink.ko.gz",
		"net/netfilter/nft_compat.ko.gz",
		"net/netfilter/nft_ct.ko.gz",
		"net/netfilter/nft_chain_nat.ko.gz",
		"net/netfilter/nft_nat.ko.gz",
		"net/netfilter/nft_masq.ko.gz",
	} {
		if !mods[mod] {
			t.Fatalf("neededModules must include nft iptables module: %s", mod)
		}
	}
}

func TestDownloadFileChecksStatusAndWriteErrors(t *testing.T) {
	oldClient := downloadHTTPClient
	downloadHTTPClient = &http.Client{Timeout: time.Second}
	t.Cleanup(func() { downloadHTTPClient = oldClient })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.Error(w, "missing", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("rootfs"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	dest := filepath.Join(dir, "rootfs.tar.gz")
	if err := downloadFile(srv.URL+"/ok", dest, nil, ""); err != nil {
		t.Fatalf("downloadFile ok: %v", err)
	}
	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if string(data) != "rootfs" {
		t.Fatalf("body=%q want rootfs", data)
	}

	if err := downloadFile(srv.URL+"/missing", filepath.Join(dir, "missing"), nil, ""); err == nil {
		t.Fatal("expected HTTP status error")
	}
	if err := downloadFile(srv.URL+"/ok", dir, nil, ""); err == nil {
		t.Fatal("expected create/write error for directory destination")
	}
}

func writeTestFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0644)
}

func TestBuildOfflineMissingCacheFailsBeforeNetwork(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", home)
	t.Setenv("PWNBOX_OFFLINE", "1")
	t.Setenv("PWNBOX_GUEST_ARCH", "amd64")
	err := Build(&BuildConfig{
		Arch:          "amd64",
		KernelVersion: "6.12-lts",
		GuestAgentBin: []byte("agent"),
		OutputPath:    filepath.Join(home, "initramfs", "missing.img"),
		Mirror:        srv.URL,
	})
	if err == nil || !strings.Contains(err.Error(), "PWNBOX_OFFLINE=1") || !strings.Contains(err.Error(), "minirootfs") {
		t.Fatalf("offline Build error = %v", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("offline Build made %d network requests", got)
	}
}

func TestValidateAPKFilenameRejectsPathSyntax(t *testing.T) {
	for _, name := range []string{
		"containerd-1/apk",
		`containerd-1\\apk`,
		"containerd-1..2-r0.apk",
		"C:containerd-1-r0.apk",
		"/containerd-1-r0.apk",
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateAPKFilename(name); err == nil {
				t.Fatalf("validateAPKFilename(%q) accepted unsafe name", name)
			}
		})
	}
	if err := validateAPKFilename("containerd-1.2.3-r0.apk"); err != nil {
		t.Fatalf("valid APK filename rejected: %v", err)
	}
}

func TestFindAPKRejectsUnsafeIndexFilename(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<a href="containerd-1../../outside.apk">package</a>`))
	}))
	defer srv.Close()
	_, err := findAPK(srv.URL, "v3.22", "x86_64", "containerd", "community")
	if err == nil || !strings.Contains(err.Error(), "invalid APK filename") {
		t.Fatalf("findAPK unsafe index error = %v", err)
	}
}

func TestCachePathSafeJoin(t *testing.T) {
	t.Setenv("PWNBOX_HOME", t.TempDir())
	for _, name := range []string{"../outside", `..\\outside`, "C:outside", "nested/file"} {
		if _, err := cachePath(name); err == nil {
			t.Fatalf("cachePath(%q) accepted unsafe name", name)
		}
	}
	got, err := cachePath("x86_64-containerd-1.2.3-r0.apk")
	if err != nil {
		t.Fatal(err)
	}
	wantRoot := filepath.Join(os.Getenv("PWNBOX_HOME"), "cache")
	if !strings.HasPrefix(got, wantRoot+string(os.PathSeparator)) {
		t.Fatalf("cachePath() = %q, want under %q", got, wantRoot)
	}
}

func TestFindCachedMinirootfsMatchesRequestedAlpineVersion(t *testing.T) {
	t.Setenv("PWNBOX_HOME", t.TempDir())
	for _, name := range []string{
		"x86_64-alpine-minirootfs-3.21.9-x86_64.tar.gz",
		"x86_64-alpine-minirootfs-3.22.4-x86_64.tar.gz",
	} {
		path, err := cachePath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("cache"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := findCachedMinirootfs("x86_64", "v3.22")
	if err != nil {
		t.Fatal(err)
	}
	if got != "alpine-minirootfs-3.22.4-x86_64.tar.gz" {
		t.Fatalf("findCachedMinirootfs() = %q", got)
	}
}

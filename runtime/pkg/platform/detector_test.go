package platform

import (
	"context"
	"runtime"
	"testing"

	"pwnbox/runtime/pkg/paths"
)

func TestDetector_CheckAll(t *testing.T) {
	d := NewDetector()
	ctx := context.Background()

	results := d.CheckAll(ctx)

	// 应该有 3 个检测项
	if len(results) != 3 {
		t.Errorf("expected 3 checks, got %d", len(results))
	}

	names := map[string]bool{}
	for _, r := range results {
		names[r.Name] = true
		if r.Status == "" {
			t.Errorf("check %s has empty status", r.Name)
		}
		t.Logf("[%s] %s: %s", r.Status, r.Name, r.Detail)
		if r.InstallHint != "" {
			t.Logf("  hint: %s", r.InstallHint)
		}
	}

	for _, expected := range []string{"QEMU", "Accelerator", "Kernel"} {
		if !names[expected] {
			t.Errorf("missing check: %s", expected)
		}
	}
}

func TestDetector_GetPlatformInfo(t *testing.T) {
	d := NewDetector()
	info := d.GetPlatformInfo()

	if info.OS != runtime.GOOS {
		t.Errorf("expected OS %s, got %s", runtime.GOOS, info.OS)
	}
	if info.Arch != runtime.GOARCH {
		t.Errorf("expected Arch %s, got %s", runtime.GOARCH, info.Arch)
	}
	wantGuest, err := paths.ResolveGuestArch()
	if err != nil {
		t.Fatal(err)
	}
	if info.GuestArch != wantGuest {
		t.Errorf("expected GuestArch %s, got %s", wantGuest, info.GuestArch)
	}
}

func TestDetector_GetQEMUBinary(t *testing.T) {
	t.Setenv(paths.GuestArchEnv, "")
	d := NewDetector()
	binary := d.GetQEMUBinary()

	switch runtime.GOARCH {
	case "amd64":
		if binary != "qemu-system-x86_64" {
			t.Errorf("expected qemu-system-x86_64, got %s", binary)
		}
	case "arm64":
		if binary != "qemu-system-aarch64" {
			t.Errorf("expected qemu-system-aarch64, got %s", binary)
		}
	}
}

func TestDetector_QEMUUsesConfiguredGuestArch(t *testing.T) {
	t.Setenv(paths.GuestArchEnv, paths.ArchAMD64)
	d := NewDetector()
	if got := d.GetQEMUBinary(); got != "qemu-system-x86_64" {
		t.Fatalf("GetQEMUBinary() = %q, want qemu-system-x86_64", got)
	}
}

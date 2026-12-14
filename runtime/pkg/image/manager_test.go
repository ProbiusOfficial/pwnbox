package image

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestManager_Pull(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := NewManagerForTest(tmpDir)
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}

	ctx := context.Background()

	// 拉取镜像
	err = mgr.Pull(ctx, "alpine:latest")
	if err != nil {
		t.Fatalf("failed to pull image: %v", err)
	}

	// 验证镜像已保存
	info, err := mgr.Get(ctx, "alpine:latest")
	if err != nil {
		t.Fatalf("failed to get image: %v", err)
	}

	if info.Name != "alpine" {
		t.Errorf("expected name alpine, got %s", info.Name)
	}

	if info.Tag != "latest" {
		t.Errorf("expected tag latest, got %s", info.Tag)
	}
}

func TestManager_PullDuplicate(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := NewManagerForTest(tmpDir)
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}

	ctx := context.Background()

	// 第一次拉取
	err = mgr.Pull(ctx, "alpine:latest")
	if err != nil {
		t.Fatalf("failed to pull image: %v", err)
	}

	// 第二次拉取（digest 未变，幂等成功）
	err = mgr.Pull(ctx, "alpine:latest")
	if err != nil {
		t.Errorf("expected idempotent pull, got: %v", err)
	}
}

func TestManager_List(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := NewManagerForTest(tmpDir)
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}

	ctx := context.Background()

	// 拉取多个镜像
	images := []string{"alpine:latest", "ubuntu:22.04", "nginx:latest"}
	for _, img := range images {
		if err := mgr.Pull(ctx, img); err != nil {
			t.Fatalf("failed to pull image %s: %v", img, err)
		}
	}

	// 列出镜像
	list, err := mgr.List(ctx)
	if err != nil {
		t.Fatalf("failed to list images: %v", err)
	}

	if len(list) != len(images) {
		t.Errorf("expected %d images, got %d", len(images), len(list))
	}
}

func TestManager_Get(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := NewManagerForTest(tmpDir)
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}

	ctx := context.Background()

	// 拉取镜像
	mgr.Pull(ctx, "alpine:latest")

	// 获取镜像
	info, err := mgr.Get(ctx, "alpine:latest")
	if err != nil {
		t.Fatalf("failed to get image: %v", err)
	}

	if info.Name != "alpine" {
		t.Errorf("expected name alpine, got %s", info.Name)
	}
}

func TestManager_GetNonExistent(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := NewManagerForTest(tmpDir)
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}

	ctx := context.Background()

	_, err = mgr.Get(ctx, "non-existent:latest")
	if err == nil {
		t.Error("expected error when getting non-existent image")
	}
}

func TestManager_Delete(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := NewManagerForTest(tmpDir)
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}

	ctx := context.Background()

	// 拉取镜像
	mgr.Pull(ctx, "alpine:latest")

	// 删除镜像
	err = mgr.Delete(ctx, "alpine:latest")
	if err != nil {
		t.Fatalf("failed to delete image: %v", err)
	}

	// 验证已删除
	_, err = mgr.Get(ctx, "alpine:latest")
	if err == nil {
		t.Error("image should be deleted")
	}
}

func TestManager_GetManifest(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := NewManagerForTest(tmpDir)
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}

	ctx := context.Background()

	// 拉取镜像
	mgr.Pull(ctx, "alpine:latest")

	// 获取 manifest
	manifest, err := mgr.GetManifest(ctx, "alpine:latest")
	if err != nil {
		t.Fatalf("failed to get manifest: %v", err)
	}

	if len(manifest.Layers) == 0 {
		t.Error("manifest should have layers")
	}
}

func TestParseImageRef(t *testing.T) {
	tests := []struct {
		ref         string
		expectName  string
		expectTag   string
		expectError bool
	}{
		{"alpine:latest", "alpine", "latest", false},
		{"ubuntu:22.04", "ubuntu", "22.04", false},
		{"nginx", "nginx", "latest", false},
		{"library/alpine:3.18", "library/alpine", "3.18", false},
		{"example.com/lab/pwn-challenge:latest", "example.com/lab/pwn-challenge", "latest", false},
		{"localhost:5000/ns/img:tag", "localhost:5000/ns/img", "tag", false},
		{"../evil:latest", "", "", true},
		{"good/name:bad/tag", "", "", true},
		{"", "", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			name, tag, err := parseImageRef(tt.ref)

			if tt.expectError {
				if err == nil {
					t.Error("expected error")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if name != tt.expectName {
				t.Errorf("expected name %s, got %s", tt.expectName, name)
			}

			if tag != tt.expectTag {
				t.Errorf("expected tag %s, got %s", tt.expectTag, tag)
			}
		})
	}
}

func TestParseImageReference(t *testing.T) {
	tests := []struct {
		ref      string
		host     string
		repo     string
		tag      string
		store    string
		explicit bool
	}{
		{"busybox", "docker.io", "library/busybox", "latest", "busybox", false},
		{"example.com/lab/pwn-challenge:latest", "example.com", "lab/pwn-challenge", "latest", "example.com/lab/pwn-challenge", true},
		{"localhost:5000/ns/img:tag", "localhost:5000", "ns/img", "tag", "localhost:5000/ns/img", true},
	}
	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			got, err := ParseImageReference(tt.ref)
			if err != nil {
				t.Fatal(err)
			}
			if got.RegistryHost != tt.host || got.Repository != tt.repo || got.Tag != tt.tag || got.StoreName != tt.store || got.ExplicitRegistry != tt.explicit {
				t.Fatalf("ParseImageReference(%q) = %#v", tt.ref, got)
			}
		})
	}
}

func TestManager_PullHonorsExplicitGuestArchEnvironment(t *testing.T) {
	t.Setenv("PWNBOX_GUEST_ARCH", "arm64")
	mgr, err := NewManagerForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	err = mgr.Pull(context.Background(), "alpine:latest")
	if err == nil || !strings.Contains(err.Error(), "want linux/arm64") {
		t.Fatalf("Pull with arm64 guest error = %v", err)
	}
}

func TestManager_PullOfflineUsesCompleteLocalImage(t *testing.T) {
	t.Setenv("PWNBOX_GUEST_ARCH", "amd64")
	mgr, err := NewManagerForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Pull(context.Background(), "alpine:latest"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_OFFLINE", "1")
	if err := mgr.Pull(context.Background(), "alpine:latest"); err != nil {
		t.Fatalf("complete local image rejected offline: %v", err)
	}

	manifest, err := mgr.GetManifest(context.Background(), "alpine:latest")
	if err != nil || len(manifest.Layers) == 0 {
		t.Fatalf("GetManifest() = %+v, %v", manifest, err)
	}
	if err := os.Remove(mgr.store.getBlobPath(manifest.Layers[0].Digest)); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Get(context.Background(), "alpine:latest"); err == nil || !strings.Contains(err.Error(), "layer 1 blob") {
		t.Fatalf("offline Get incomplete image error = %v", err)
	}
	err = mgr.Pull(context.Background(), "alpine:latest")
	if err == nil || !strings.Contains(err.Error(), "PWNBOX_OFFLINE=1") || !strings.Contains(err.Error(), "layer 1 blob") {
		t.Fatalf("incomplete local image offline error = %v", err)
	}
}

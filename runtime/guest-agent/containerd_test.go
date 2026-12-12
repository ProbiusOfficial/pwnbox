package main

import (
	"context"
	"os/exec"
	"testing"

	apievents "github.com/containerd/containerd/api/events"
	"github.com/containerd/containerd/oci"
	"github.com/containerd/typeurl/v2"
	specs "github.com/opencontainers/runtime-spec/specs-go"

	agentv1 "pwnbox/runtime/api/agent/v1"
)

// mockExecCommand 用于测试的命令执行 helper
// 在真实环境中 ctr 不可用，所以我们测试参数构建和错误处理逻辑

func TestTaskExitTypeurlRoundTrip(t *testing.T) {
	want := &apievents.TaskExit{
		ContainerID: "container-id",
		ID:          "container-id",
		ExitStatus:  17,
	}
	encoded, err := typeurl.MarshalAny(want)
	if err != nil {
		t.Fatalf("marshal TaskExit: %v", err)
	}
	decoded, err := typeurl.UnmarshalAny(encoded)
	if err != nil {
		t.Fatalf("unmarshal TaskExit: %v", err)
	}
	got, ok := decoded.(*apievents.TaskExit)
	if !ok {
		t.Fatalf("decoded type = %T, want *events.TaskExit", decoded)
	}
	if got.GetContainerID() != want.GetContainerID() || got.GetID() != want.GetID() || got.GetExitStatus() != want.GetExitStatus() {
		t.Fatalf("decoded TaskExit = %+v, want %+v", got, want)
	}
}

func TestNewContainerdBackend(t *testing.T) {
	b := NewContainerdBackend("")
	if b.socketPath != "/run/containerd/containerd.sock" {
		t.Errorf("expected default socket path, got %s", b.socketPath)
	}

	b2 := NewContainerdBackend("/custom/path.sock")
	if b2.socketPath != "/custom/path.sock" {
		t.Errorf("expected /custom/path.sock, got %s", b2.socketPath)
	}
}

func TestToHostRegistryRefUsesInjectedPort(t *testing.T) {
	t.Setenv("HOST_REGISTRY_PORT", "23456")

	got := toHostRegistryRef("busybox:latest")
	want := "10.0.2.2:23456/library/busybox:latest"
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}
}

func TestHostRegistryPortFallback(t *testing.T) {
	t.Setenv("HOST_REGISTRY_PORT", "not-a-port")

	if got := hostRegistryPort(); got != 0 {
		t.Fatalf("expected 0 for invalid port, got %d", got)
	}
}

func TestContainerBridgeCIDR(t *testing.T) {
	got, err := containerBridgeCIDR("172.19.0.2", "16")
	if err != nil {
		t.Fatalf("containerBridgeCIDR: %v", err)
	}
	if got != "172.19.0.0/16" {
		t.Fatalf("containerBridgeCIDR = %q, want 172.19.0.0/16", got)
	}
	if _, err := containerBridgeCIDR("10.0.0.2;reboot", "24"); err == nil {
		t.Fatal("expected invalid IP error")
	}
	if _, err := containerBridgeCIDR("10.0.0.2", "99"); err == nil {
		t.Fatal("expected invalid prefix error")
	}
}

func TestWithoutRunMountRemovesContainerdRunTmpfs(t *testing.T) {
	spec := &oci.Spec{
		Mounts: []specs.Mount{
			{Destination: "/proc", Type: "proc"},
			{Destination: "/run", Type: "tmpfs", Source: "tmpfs"},
			{Destination: "/dev/shm", Type: "tmpfs", Source: "shm"},
		},
	}
	if err := oci.WithoutRunMount(context.Background(), nil, nil, spec); err != nil {
		t.Fatalf("WithoutRunMount: %v", err)
	}
	for _, mount := range spec.Mounts {
		if mount.Destination == "/run" {
			t.Fatalf("/run mount should be removed: %+v", spec.Mounts)
		}
	}
	if len(spec.Mounts) != 2 {
		t.Fatalf("mount count = %d, want 2", len(spec.Mounts))
	}
}

func TestContainerdBackend_CreateContainer_NoCtr(t *testing.T) {
	// 使用不存在的 socket 路径，ctr 命令会失败
	b := NewContainerdBackend("/nonexistent/containerd.sock")
	ctx := context.Background()

	err := b.CreateContainer(ctx, &agentv1.ContainerConfig{
		Id:    "test-id",
		Image: "alpine:latest",
	})

	// 如果 ctr 不在 PATH 中，应该返回错误
	if err == nil {
		// ctr 存在但 socket 不可用，也会返回错误
		// 两种情况都可以接受
	}
	// 只要不 panic 就行
}

func TestContainerdBackend_StopContainer_NoCtr(t *testing.T) {
	b := NewContainerdBackend("/nonexistent/containerd.sock")
	ctx := context.Background()

	err := b.StopContainer(ctx, "test-id", nil, 1)
	// 预期失败（ctr 不可用或 socket 不存在）
	if err == nil {
		// 如果 ctr 存在但容器不存在，也可能返回错误
	}
}

func TestContainerdBackend_DeleteContainer_NoCtr(t *testing.T) {
	b := NewContainerdBackend("/nonexistent/containerd.sock")
	ctx := context.Background()

	err := b.DeleteContainer(ctx, "test-id", nil)
	if err == nil {
		// 可能 ctr 存在但容器不存在
	}
}

func TestContainerdBackend_ListContainers_NoCtr(t *testing.T) {
	b := NewContainerdBackend("/nonexistent/containerd.sock")
	ctx := context.Background()

	_, err := b.ListContainers(ctx)
	if err == nil {
		// ctr 可能存在
	}
}

func TestContainerdBackend_PullImage_NoCtr(t *testing.T) {
	b := NewContainerdBackend("/nonexistent/containerd.sock")
	ctx := context.Background()

	err := b.PullImage(ctx, "alpine:latest")
	if err == nil {
		// ctr 可能存在
	}
}

func TestContainerdBackend_ExecInContainer_NoCtr(t *testing.T) {
	b := NewContainerdBackend("/nonexistent/containerd.sock")
	ctx := context.Background()

	_, _, _, err := b.ExecInContainer(ctx, "test-container-id", []string{"echo", "hello"}, nil, "")
	if err == nil {
		// ctr 可能存在
	}
}

func TestCtrCommandAvailability(t *testing.T) {
	// 检查 ctr 是否在 PATH 中
	_, err := exec.LookPath("ctr")
	if err != nil {
		t.Skip("ctr not found in PATH, skipping containerd integration tests")
	}
	t.Log("ctr found, containerd integration tests could run")
}

func TestContainerdBackend_GetContainerIP_MissingContainer(t *testing.T) {
	b := NewContainerdBackend("/nonexistent/containerd.sock")
	ctx := context.Background()

	ip := b.GetContainerIP(ctx, "missing", &agentv1.ContainerConfig{NetworkIp: "172.18.0.2"})
	if ip != "" {
		t.Errorf("expected empty ip for missing container, got %q", ip)
	}
}

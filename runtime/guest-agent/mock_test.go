package main

import (
	"context"

	agentv1 "pwnbox/runtime/api/agent/v1"
)

// mockBackend 测试用 mock containerd 后端
type mockBackend struct {
	containers map[string]bool
	hydrate    []*ContainerInfo
}

func newMockBackend() *mockBackend {
	return &mockBackend{containers: make(map[string]bool)}
}

func (b *mockBackend) CreateContainer(ctx context.Context, config *agentv1.ContainerConfig) error {
	b.containers[config.Id] = true
	return nil
}

func (b *mockBackend) StartTask(ctx context.Context, id string, _ *agentv1.ContainerConfig) error {
	return nil
}

func (b *mockBackend) StopContainer(ctx context.Context, id string, _ *agentv1.ContainerConfig, _ int32) error {
	return nil
}

func (b *mockBackend) DeleteContainer(ctx context.Context, id string, _ *agentv1.ContainerConfig) error {
	delete(b.containers, id)
	return nil
}

func (b *mockBackend) ListContainers(ctx context.Context) ([]string, error) {
	var ids []string
	for id := range b.containers {
		ids = append(ids, id)
	}
	return ids, nil
}

func (b *mockBackend) ExecInContainer(ctx context.Context, containerID string, command []string, env map[string]string, workingDir string) (string, string, int, error) {
	return "mock output\n", "", 0, nil
}

func (b *mockBackend) HydrateContainers(ctx context.Context) ([]*ContainerInfo, error) {
	return b.hydrate, nil
}

func (b *mockBackend) GetContainerIP(ctx context.Context, id string, config *agentv1.ContainerConfig) string {
	return ""
}

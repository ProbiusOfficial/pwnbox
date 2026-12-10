package main

import (
	"context"
	"testing"
	"time"

	agentv1 "pwnbox/runtime/api/agent/v1"
)

func TestContainerManager_Create(t *testing.T) {
	m := NewContainerManagerWithBackend(newMockBackend())
	ctx := context.Background()

	config := &agentv1.ContainerConfig{
		Id:    "test-container",
		Name:  "test",
		Image: "alpine:latest",
	}

	id, err := m.Create(ctx, config)
	if err != nil {
		t.Fatalf("failed to create container: %v", err)
	}

	if id != config.Id {
		t.Errorf("expected id %s, got %s", config.Id, id)
	}

	// 验证容器已创建
	container, err := m.Get(ctx, id)
	if err != nil {
		t.Fatalf("failed to get container: %v", err)
	}

	if container.Status != "created" {
		t.Errorf("expected status created, got %s", container.Status)
	}
}

func TestContainerManager_CreateDuplicate(t *testing.T) {
	m := NewContainerManagerWithBackend(newMockBackend())
	ctx := context.Background()

	config := &agentv1.ContainerConfig{
		Id:    "test-container",
		Name:  "test",
		Image: "alpine:latest",
	}

	_, err := m.Create(ctx, config)
	if err != nil {
		t.Fatalf("failed to create container: %v", err)
	}

	// 尝试创建重复容器
	_, err = m.Create(ctx, config)
	if err == nil {
		t.Error("expected error when creating duplicate container")
	}
}

func TestContainerManager_Start(t *testing.T) {
	m := NewContainerManagerWithBackend(newMockBackend())
	ctx := context.Background()

	config := &agentv1.ContainerConfig{
		Id:    "test-container",
		Name:  "test",
		Image: "alpine:latest",
	}

	id, _ := m.Create(ctx, config)

	err := m.Start(ctx, id)
	if err != nil {
		t.Fatalf("failed to start container: %v", err)
	}

	container, _ := m.Get(ctx, id)
	if container.Status != "running" {
		t.Errorf("expected status running, got %s", container.Status)
	}

	if container.StartedAt == 0 {
		t.Error("started_at should be set")
	}
}

func TestContainerManager_Stop(t *testing.T) {
	m := NewContainerManagerWithBackend(newMockBackend())
	ctx := context.Background()

	config := &agentv1.ContainerConfig{
		Id:    "test-container",
		Name:  "test",
		Image: "alpine:latest",
	}

	id, _ := m.Create(ctx, config)
	m.Start(ctx, id)

	err := m.Stop(ctx, id, 10)
	if err != nil {
		t.Fatalf("failed to stop container: %v", err)
	}

	container, _ := m.Get(ctx, id)
	if container.Status != "stopped" {
		t.Errorf("expected status stopped, got %s", container.Status)
	}
}

func TestContainerManager_Delete(t *testing.T) {
	m := NewContainerManagerWithBackend(newMockBackend())
	ctx := context.Background()

	config := &agentv1.ContainerConfig{
		Id:    "test-container",
		Name:  "test",
		Image: "alpine:latest",
	}

	id, _ := m.Create(ctx, config)
	// Create 后是 running，先 Stop 再 Delete
	m.Stop(ctx, id, 10)

	err := m.Delete(ctx, id)
	if err != nil {
		t.Fatalf("failed to delete container: %v", err)
	}

	// 验证容器已删除
	_, err = m.Get(ctx, id)
	if err == nil {
		t.Error("expected error when getting deleted container")
	}
}

func TestContainerManager_DeleteRunning(t *testing.T) {
	m := NewContainerManagerWithBackend(newMockBackend())
	ctx := context.Background()

	config := &agentv1.ContainerConfig{
		Id:    "test-container",
		Name:  "test",
		Image: "alpine:latest",
	}

	id, _ := m.Create(ctx, config)
	m.Start(ctx, id)

	// 尝试删除运行中的容器
	err := m.Delete(ctx, id)
	if err == nil {
		t.Error("expected error when deleting running container")
	}
}

func TestContainerManager_List(t *testing.T) {
	m := NewContainerManagerWithBackend(newMockBackend())
	ctx := context.Background()

	// 创建多个容器
	for i := 0; i < 3; i++ {
		config := &agentv1.ContainerConfig{
			Id:    string(rune('a' + i)),
			Name:  string(rune('a' + i)),
			Image: "alpine:latest",
		}
		m.Create(ctx, config)
	}

	containers, err := m.List(ctx)
	if err != nil {
		t.Fatalf("failed to list containers: %v", err)
	}

	if len(containers) != 3 {
		t.Errorf("expected 3 containers, got %d", len(containers))
	}
}

func TestContainerManager_Exec(t *testing.T) {
	m := NewContainerManagerWithBackend(newMockBackend())
	ctx := context.Background()

	config := &agentv1.ContainerConfig{
		Id:    "test-container",
		Name:  "test",
		Image: "alpine:latest",
	}

	id, _ := m.Create(ctx, config)
	m.Start(ctx, id)

	result, err := m.Exec(ctx, id, []string{"echo", "hello"}, nil, "")
	if err != nil {
		t.Fatalf("failed to exec command: %v", err)
	}

	if result.ExitCode != 0 {
		t.Errorf("expected exit code 0, got %d", result.ExitCode)
	}
}

func TestContainerManager_Count(t *testing.T) {
	m := NewContainerManagerWithBackend(newMockBackend())
	ctx := context.Background()

	if m.Count() != 0 {
		t.Errorf("expected count 0, got %d", m.Count())
	}

	config := &agentv1.ContainerConfig{
		Id:    "test-container",
		Name:  "test",
		Image: "alpine:latest",
	}

	m.Create(ctx, config)

	if m.Count() != 1 {
		t.Errorf("expected count 1, got %d", m.Count())
	}
}

func TestContainerManager_Hydrate(t *testing.T) {
	ctx := context.Background()
	backend := newMockBackend()
	backend.hydrate = []*ContainerInfo{
		{ID: "always-ctr", Name: "always", Image: "alpine", Status: "exited", Config: &agentv1.ContainerConfig{Id: "always-ctr", Name: "always", Image: "alpine", RestartPolicy: "always"}, exitStatus: 1},
		{ID: "onfail-zero-ctr", Name: "onfail-zero", Image: "alpine", Status: "exited", Config: &agentv1.ContainerConfig{Id: "onfail-zero-ctr", Name: "onfail-zero", Image: "alpine", RestartPolicy: "on-failure"}, exitStatus: 0},
		{ID: "onfail-nonzero-ctr", Name: "onfail-nonzero", Image: "alpine", Status: "exited", Config: &agentv1.ContainerConfig{Id: "onfail-nonzero-ctr", Name: "onfail-nonzero", Image: "alpine", RestartPolicy: "on-failure"}, exitStatus: 2},
		{ID: "norestart-ctr", Name: "norestart", Image: "alpine", Status: "exited", Config: &agentv1.ContainerConfig{Id: "norestart-ctr", Name: "norestart", Image: "alpine", RestartPolicy: "no"}, exitStatus: 1},
		{ID: "running-ctr", Name: "running", Image: "alpine", Status: "running", Config: &agentv1.ContainerConfig{Id: "running-ctr", Name: "running", Image: "alpine", RestartPolicy: "always"}},
	}

	m := NewContainerManagerWithBackend(backend)
	if err := m.Hydrate(ctx); err != nil {
		t.Fatalf("hydrate failed: %v", err)
	}

	if got := m.Count(); got != 5 {
		t.Errorf("expected 5 containers after hydrate, got %d", got)
	}

	always, err := m.Get(ctx, "always-ctr")
	if err != nil {
		t.Fatalf("get always-ctr: %v", err)
	}
	if always.Status != "running" {
		t.Errorf("always container should be restarted to running, got %s", always.Status)
	}

	onfailZero, err := m.Get(ctx, "onfail-zero-ctr")
	if err != nil {
		t.Fatalf("get onfail-zero-ctr: %v", err)
	}
	if onfailZero.Status != "exited" {
		t.Errorf("on-failure with zero exit should stay exited, got %s", onfailZero.Status)
	}

	onfailNonZero, err := m.Get(ctx, "onfail-nonzero-ctr")
	if err != nil {
		t.Fatalf("get onfail-nonzero-ctr: %v", err)
	}
	if onfailNonZero.Status != "running" {
		t.Errorf("on-failure with nonzero exit should be restarted to running, got %s", onfailNonZero.Status)
	}

	norestart, err := m.Get(ctx, "norestart-ctr")
	if err != nil {
		t.Fatalf("get norestart-ctr: %v", err)
	}
	if norestart.Status != "exited" {
		t.Errorf("no-restart container should stay exited, got %s", norestart.Status)
	}

	running, err := m.Get(ctx, "running-ctr")
	if err != nil {
		t.Fatalf("get running-ctr: %v", err)
	}
	if running.Status != "running" {
		t.Errorf("running container should keep running, got %s", running.Status)
	}
}

func TestContainerManager_HydrateKeepsExisting(t *testing.T) {
	ctx := context.Background()
	backend := newMockBackend()
	backend.hydrate = []*ContainerInfo{
		{ID: "existing", Name: "existing", Image: "alpine", Status: "exited", Config: &agentv1.ContainerConfig{Id: "existing", Name: "existing", Image: "alpine", RestartPolicy: "always"}, exitStatus: 1},
	}

	m := NewContainerManagerWithBackend(backend)
	m.Create(ctx, &agentv1.ContainerConfig{Id: "existing", Name: "existing", Image: "alpine"})
	if err := m.Hydrate(ctx); err != nil {
		t.Fatalf("hydrate failed: %v", err)
	}

	c, err := m.Get(ctx, "existing")
	if err != nil {
		t.Fatalf("get existing: %v", err)
	}
	// 内存中已存在的条目不应被 hydration 覆盖
	if c.Status != "created" {
		t.Errorf("existing in-memory entry should not be overwritten, got %s", c.Status)
	}
}

func TestAgentService_Ping(t *testing.T) {
	service := NewAgentServiceWithBackend(newMockBackend())
	ctx := context.Background()

	resp, err := service.Ping(ctx, &agentv1.PingRequest{})
	if err != nil {
		t.Fatalf("ping failed: %v", err)
	}

	if resp.Message != "pong" {
		t.Errorf("expected message 'pong', got '%s'", resp.Message)
	}
}

func TestAgentService_GetStatus(t *testing.T) {
	service := NewAgentServiceWithBackend(newMockBackend())
	ctx := context.Background()

	resp, err := service.GetStatus(ctx, &agentv1.GetStatusRequest{})
	if err != nil {
		t.Fatalf("get status failed: %v", err)
	}

	if !resp.Ready {
		t.Error("expected ready to be true")
	}

	if resp.Version == "" {
		t.Error("version should not be empty")
	}
}

func TestContainerManager_Get_IPFromConfig(t *testing.T) {
	m := NewContainerManagerWithBackend(newMockBackend())
	ctx := context.Background()

	config := &agentv1.ContainerConfig{
		Id:        "ip-ctr",
		Name:      "ip",
		Image:     "alpine:latest",
		NetworkIp: "172.18.0.5",
	}
	if _, err := m.Create(ctx, config); err != nil {
		t.Fatalf("create failed: %v", err)
	}

	container, err := m.Get(ctx, config.Id)
	if err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if container.Ip != "172.18.0.5" {
		t.Errorf("expected ip 172.18.0.5, got %q", container.Ip)
	}
}

func TestContainerManager_List_IPFromConfig(t *testing.T) {
	m := NewContainerManagerWithBackend(newMockBackend())
	ctx := context.Background()

	config := &agentv1.ContainerConfig{
		Id:        "ip-ctr",
		Name:      "ip",
		Image:     "alpine:latest",
		NetworkIp: "172.18.0.7",
	}
	if _, err := m.Create(ctx, config); err != nil {
		t.Fatalf("create failed: %v", err)
	}

	containers, err := m.List(ctx)
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if len(containers) != 1 {
		t.Fatalf("expected 1 container, got %d", len(containers))
	}
	if containers[0].Ip != "172.18.0.7" {
		t.Errorf("expected ip 172.18.0.7, got %q", containers[0].Ip)
	}
}

func TestAgentService_ContainerLifecycle(t *testing.T) {
	service := NewAgentServiceWithBackend(newMockBackend())
	ctx := context.Background()

	// 创建容器
	createResp, err := service.CreateContainer(ctx, &agentv1.CreateContainerRequest{
		Config: &agentv1.ContainerConfig{
			Id:    "test-container",
			Name:  "test",
			Image: "alpine:latest",
		},
	})
	if err != nil {
		t.Fatalf("create container failed: %v", err)
	}

	containerID := createResp.ContainerId

	// 启动容器
	startResp, err := service.StartContainer(ctx, &agentv1.StartContainerRequest{
		ContainerId: containerID,
	})
	if err != nil {
		t.Fatalf("start container failed: %v", err)
	}
	_ = startResp

	// 等待一下
	time.Sleep(100 * time.Millisecond)

	// 停止容器
	stopResp, err := service.StopContainer(ctx, &agentv1.StopContainerRequest{
		ContainerId: containerID,
		Timeout:     10,
	})
	if err != nil {
		t.Fatalf("stop container failed: %v", err)
	}
	_ = stopResp

	// 删除容器
	deleteResp, err := service.DeleteContainer(ctx, &agentv1.DeleteContainerRequest{
		ContainerId: containerID,
	})
	if err != nil {
		t.Fatalf("delete container failed: %v", err)
	}
	_ = deleteResp
}
